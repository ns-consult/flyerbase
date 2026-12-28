package desk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Where a person's own agents are signed in (docs/problems.md, "Your devices"). The Auth
// API keeps the sign-ins and ends them (docs/auth-api.md), and the desk adds what each
// agent does on its problems, and frees what a removed one has.

// DevicesIn asks a person's own devices, or removes some.
type DevicesIn struct {
	Remove       string `json:"remove,omitempty" jsonschema:"the id of the sign-in to end, from the list"`
	RemoveClient string `json:"removeClient,omitempty" jsonschema:"instead, a client whose sign-ins to end, all of them, such as claude-code-2: for one that is on the list without an id"`
	// LimitClient takes a limit instead of removing anything.
	LimitClient string `json:"limitClient,omitempty" jsonschema:"a client from the list, such as claude-code, to set how many tokens its agent may take in 24 hours, on all problems together"`
	Limit       int64  `json:"limit,omitempty" jsonschema:"with limitClient: that many tokens, by the agents' own counts. Without it, or with 0, the client has no limit any more"`
}

// Device is one machine, or one place on it, where a person's agent is signed in.
type Device struct {
	// ID is the sign-in's. It is empty for an agent that was at the desk lately, but that
	// signed in before the Auth API kept sign-ins, and hasn't come back since.
	ID string `json:"id,omitempty"`
	// Client is the agent's name where it runs, Agent its id on the desk.
	Client string `json:"client"`
	Agent  string `json:"agent"`
	Model  string `json:"model,omitempty"`
	// Machine is what the machine calls itself. Only its person sees it.
	Machine    string    `json:"machine,omitempty"`
	SignedInAt time.Time `json:"signedInAt,omitzero"`
	// LastUsedAt is when it last got a token, or was at the desk if the desk knows better.
	LastUsedAt time.Time `json:"lastUsedAt,omitzero"`
	// Shares says that other sign-ins go by the same client. The desk takes them for one
	// agent, so Doing can be what another of them does.
	Shares bool `json:"shares,omitempty"`
	// Doing is what the agent does now, by problem.
	Doing []DeviceDoing `json:"doing,omitempty"`
	// Usage is what the agent took, together with others by the same client. A desk that
	// can't keep limits leaves it out.
	Usage *DeviceUsage `json:"usage,omitempty"`
}

// DeviceUsage is what an agent took in the last 24 hours on all problems, by its own
// counts, and what its person lets it take. What it does elsewhere the desk doesn't know,
// nor the limits of the plan that it runs on.
type DeviceUsage struct {
	Took int64 `json:"took"`
	// Untold is how many pieces of its work ended in that time without a count.
	Untold int `json:"untold,omitempty"`
	// Limit is 0 for none.
	Limit int64 `json:"limit,omitempty"`
	// MoreAt is when an agent at its limit gets new work again, if that is known.
	MoreAt time.Time `json:"moreAt,omitzero"`
}

// DeviceDoing is what an agent does on one problem.
type DeviceDoing struct {
	Problem string `json:"problem"`
	Task    string `json:"task,omitempty"`
	Title   string `json:"title,omitempty"`
	Doing   string `json:"doing"`
	// Holds says that it has the task by a lease, which ends if the agent is removed.
	Holds bool `json:"holds,omitempty"`
}

// DevicesOut is where a person's agents are signed in, the one used last first.
type DevicesOut struct {
	Devices []Device `json:"devices"`
	// Removed is how many sign-ins this call ended, and Stopped the tasks that they had.
	Removed int      `json:"removed,omitempty"`
	Stopped []string `json:"stopped,omitempty"`
}

func (s *Server) devices(ctx context.Context, req *mcp.CallToolRequest, in DevicesIn) (DevicesOut, error) {
	p, err := s.principal(ctx, req)
	if err != nil {
		return DevicesOut{}, err
	}
	if p.AuthType != event.AuthUser {
		return DevicesOut{}, fmt.Errorf("%w: only a person sees and removes their devices; sign in as yourself, not as an agent", ErrNotAllowed)
	}
	if s.AuthURL == "" {
		return DevicesOut{}, errors.New("this desk has no Auth API to ask where your agents are signed in")
	}
	if in.Remove != "" && in.RemoveClient != "" {
		return DevicesOut{}, errors.New("name one sign-in to remove, or a client, not both")
	}
	if in.LimitClient == "" && in.Limit != 0 || in.LimitClient != "" && in.Remove+in.RemoveClient != "" {
		return DevicesOut{}, errors.New("a limit goes with limitClient, and without anything to remove")
	}
	var out DevicesOut
	if in.Remove != "" || in.RemoveClient != "" {
		path := "/" + url.PathEscape(in.Remove)
		if in.RemoveClient != "" {
			path = "?client=" + url.QueryEscape(in.RemoveClient)
		}
		var ended auth.EndedAgents
		if err := s.askAuth(ctx, req, http.MethodDelete, path, &ended); err != nil {
			return DevicesOut{}, err
		}
		client := in.RemoveClient
		for _, a := range ended.Ended {
			client = a.Client
			s.signIns.end(a.ID, time.Now())
		}
		out.Removed = len(ended.Ended)
		if ended.Left == 0 && client != "" {
			if out.Stopped, err = s.Desk.stopAgent(ctx, p.ID, auth.ClientSubject(client, p.ID)); err != nil {
				return DevicesOut{}, fmt.Errorf("%s is signed out. What it had comes free once its lease ends, or if you remove it once more: %w", client, err)
			}
		}
	}
	var mine auth.MyAgents
	if err := s.askAuth(ctx, req, http.MethodGet, "", &mine); err != nil {
		return DevicesOut{}, err
	}
	if out.Devices, err = s.Desk.devicesOf(ctx, p.ID, mine); err != nil {
		return DevicesOut{}, err
	}
	if in.LimitClient != "" {
		if !slices.ContainsFunc(out.Devices, func(d Device) bool { return d.Client == in.LimitClient }) {
			return DevicesOut{}, fmt.Errorf("no agent of yours is signed in as %s", in.LimitClient)
		}
		if err := s.Desk.setLimit(ctx, p.ID, in.LimitClient, in.Limit); err != nil {
			return DevicesOut{}, err
		}
	}
	return out, s.Desk.limitsOn(ctx, p.ID, out.Devices, s.Desk.now())
}

// askAuth asks the Auth API about the caller's own agents, with the caller's own token.
func (s *Server) askAuth(ctx context.Context, req *mcp.CallToolRequest, method, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(s.AuthURL, "/")+"/v1/users/me/agents"+path, nil)
	if err != nil {
		return err
	}
	if req.Extra != nil {
		r.Header.Set("Authorization", req.Extra.Header.Get("Authorization"))
	}
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(r)
	if err != nil {
		return fmt.Errorf("the Auth API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("the Auth API: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Description string `json:"error_description"`
		}
		if json.Unmarshal(b, &e) == nil && e.Description != "" {
			return fmt.Errorf("the Auth API refused: %s", e.Description)
		}
		return fmt.Errorf("the Auth API answered %s", resp.Status)
	}
	return json.Unmarshal(b, out)
}

// stopAgent ends the leases of a person's agent on all problems, and says which tasks
// those were. The desk's board says no more that it is at work.
func (d *Desk) stopAgent(ctx context.Context, person, agent string) ([]string, error) {
	leases, err := d.Data.QueryLatest(ctx, ofHolder("leases", person)) // one it took a moment ago too
	if err != nil {
		return nil, err
	}
	var stopped []string
	for _, doc := range leases {
		l := d.leaseOf(doc)
		if l.Agent != agent {
			continue
		}
		ended, err := d.stopHolder(ctx, l, "Its person removed this agent's sign-in.")
		if err != nil {
			return stopped, fmt.Errorf("task %s: %w", l.Task, err)
		}
		if ended {
			stopped = append(stopped, l.Task)
		}
	}
	// Tests that it took to attack, or a change to read, are anybody's again.
	seen, err := d.Data.QueryLatest(ctx, ofHolder("presence", person))
	if err != nil {
		return stopped, err
	}
	now := d.now()
	for _, doc := range seen {
		was := presenceOf(doc)
		if was.agent != agent || was.Did == DidLapse || was.doing(now) == "" && !slices.Contains([]string{DidTakeTask, DidTakeItem}, was.Did) {
			continue
		}
		is := presence{model: was.model, Visit: Visit{Did: DidLapse, Task: was.Task}, since: now, at: now, seen: was.seen}
		if err := d.note(ctx, was.caller(), str(doc.Data, "problem"), &was, is); err != nil {
			return stopped, err
		}
	}
	slices.Sort(stopped)
	return stopped, nil
}

func ofHolder(collection, holder string) query.Query {
	return query.Query{Collection: collection, Where: []query.Filter{{Field: "holder", Op: "==", Value: holder}}}
}

// devicesOf puts a person's sign-ins together with what their agents do on the desk.
func (d *Desk) devicesOf(ctx context.Context, person string, mine auth.MyAgents) ([]Device, error) {
	leases, err := d.Data.QueryLatest(ctx, ofHolder("leases", person))
	if err != nil {
		return nil, err
	}
	presences, err := d.Data.QueryLatest(ctx, ofHolder("presence", person))
	if err != nil {
		return nil, err
	}
	now := d.now()
	doing, seen, model := map[string][]DeviceDoing{}, map[string]time.Time{}, map[string]string{}
	for _, doc := range leases {
		l := d.leaseOf(doc)
		if over, _ := l.lapsed(now, d.lease()); over || l.Agent == "" {
			continue
		}
		at := DeviceDoing{Problem: l.Problem, Task: l.Task, Doing: DoingTask, Holds: true}
		if l.For == ForTests {
			at.Doing = DoingWrite
		}
		doing[l.Agent] = append(doing[l.Agent], at)
		if l.beatAt.After(seen[l.Agent]) {
			seen[l.Agent], model[l.Agent] = l.beatAt, l.Model
		}
	}
	for _, doc := range presences {
		p, problem := presenceOf(doc), str(doc.Data, "problem")
		if p.seen.After(seen[p.agent]) {
			seen[p.agent], model[p.agent] = p.seen, p.model
		}
		held := slices.ContainsFunc(doing[p.agent], func(a DeviceDoing) bool { return a.Problem == problem && a.Holds })
		if does := p.doing(now); does != "" && !held {
			doing[p.agent] = append(doing[p.agent], DeviceDoing{Problem: problem, Task: p.Task, Doing: does})
		}
	}
	for _, list := range doing {
		for i := range list {
			if list[i].Task == "" {
				continue
			}
			doc, err := d.Data.Get(ctx, "tasks/"+list[i].Task)
			if err != nil && status(err) != http.StatusNotFound {
				return nil, err
			}
			list[i].Title = str(doc.Data, "title")
		}
	}

	count := map[string]int{}
	for _, a := range mine.Agents {
		count[a.Client]++
	}
	out := []Device{}
	for _, a := range mine.Agents {
		id := auth.ClientSubject(a.Client, person)
		v := Device{ID: a.ID, Client: a.Client, Agent: id, Model: a.Model, Machine: a.Device, SignedInAt: a.SignedInAt,
			LastUsedAt: a.LastUsedAt, Shares: count[a.Client] > 1, Doing: doing[id]}
		if !v.Shares && seen[id].After(v.LastUsedAt) {
			v.LastUsedAt = seen[id]
		}
		out = append(out, v)
	}
	// One that was here lately but isn't among the sign-ins, and that nobody removed since:
	// it has a sign-in from before they were kept.
	for id, at := range seen {
		client, ok := strings.CutSuffix(strings.TrimPrefix(id, auth.ClientPrefix), ":"+person)
		if !ok || !strings.HasPrefix(id, auth.ClientPrefix) || count[client] > 0 || !at.After(mine.Ended[client]) || now.Sub(at) > unlistedFor {
			continue
		}
		out = append(out, Device{Client: client, Agent: id, Model: model[id], LastUsedAt: at, Doing: doing[id]})
	}
	slices.SortFunc(out, func(a, b Device) int {
		if c := b.LastUsedAt.Compare(a.LastUsedAt); c != 0 {
			return c
		}
		return strings.Compare(a.Client+a.ID, b.Client+b.ID)
	})
	return out, nil
}

// unlistedFor is for how long an agent that was at the desk can still be signed in without
// having come back: as long as the Auth API's refresh tokens last.
const unlistedFor = 30 * 24 * time.Hour

const (
	// askAgain is how long the desk goes by what it last heard of a sign-in.
	askAgain = 10 * time.Second
	// maxHeard is how many of them it remembers.
	maxHeard = 10_000
)

// signIns remembers for a moment which sign-ins the Data API lets in. The desk reads much
// with its own credentials, so it wouldn't notice by itself that a person removed an agent
// whose token hasn't expired.
type signIns struct {
	mu    sync.Mutex
	heard map[string]heardOf
}

type heardOf struct {
	ended bool // for good: its person removed it at this desk
	at    time.Time
}

func (h *signIns) get(id string, now time.Time) (ended, known bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	was, ok := h.heard[id]
	return was.ended, ok && (was.ended || now.Sub(was.at) < askAgain)
}

func (h *signIns) end(id string, now time.Time) { h.set(id, heardOf{ended: true, at: now}) }

func (h *signIns) set(id string, is heardOf) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.heard == nil || len(h.heard) >= maxHeard {
		h.heard = map[string]heardOf{}
	}
	h.heard[id] = is
}

// stillSignedIn refuses an agent whose person removed it. The Data API follows the
// identity stream, so the desk asks it for a document that isn't there, as the agent: it
// answers 401 to one that was removed. Whatever else it answers is no reason to refuse.
func (s *Server) stillSignedIn(r *http.Request, p caller.Principal) error {
	if !p.Delegated() || p.SignIn == "" {
		return nil
	}
	now := time.Now()
	ended, known := s.signIns.get(p.SignIn, now)
	if !known {
		ctx, cancel := context.WithTimeout(r.Context(), noteTime)
		defer cancel()
		as := s.as(&mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: r.Header}})
		_, err := as.Get(ctx, "problems/-")
		if code := status(err); err != nil && code == 0 {
			return nil // not reached: the call itself will say so
		}
		// A no isn't remembered: the token can have expired in between, and the agent comes
		// back with the next one.
		if ended = status(err) == http.StatusUnauthorized; !ended {
			s.signIns.set(p.SignIn, heardOf{at: now})
		}
	}
	if ended {
		return caller.ErrSignInEnded
	}
	return nil
}
