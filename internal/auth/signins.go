package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Where a person's own agents are signed in (docs/auth-api.md, "Where your agents are
// signed in"). Each sign-in of a client agent has an id, which its refresh tokens and its
// access tokens carry as sid. A person sees theirs and ends one, and the agent on that
// machine gets no token from then on. Services that follow the identity stream
// (internal/liveauth) refuse the token that it has within seconds.

const (
	// usedEvery is how much later an agent has to refresh for its last use to be written
	// down anew.
	usedEvery = time.Hour
	// maxSignIns is how many of a person's sign-ins are kept. One more ends the one that
	// was used the longest ago.
	maxSignIns = 200
	// maxDevice is how long a machine's name may be.
	maxDevice = 64
)

// AgentSignIn is one place where a person's own agent is signed in.
type AgentSignIn struct {
	ID     string `json:"id"`
	Client string `json:"client"`
	Model  string `json:"model,omitempty"`
	// Device is what the machine calls itself, if the client said so. It can hold a
	// person's name, so only the person sees it.
	Device string `json:"device,omitempty"`
	// SignedInAt is zero for a sign-in from before these were kept.
	SignedInAt time.Time `json:"signedInAt,omitzero"`
	// LastUsedAt is when the agent last got a token, to within usedEvery.
	LastUsedAt time.Time `json:"lastUsedAt"`
	EndedAt    time.Time `json:"endedAt,omitzero"`
}

// AgentSignIns is a person's record of them, the data of the latest event on their
// subject fb.{p}.{e}.auth.agents.{uid}. Those that ended stay in it for as long as a
// refresh token of theirs could still be good.
type AgentSignIns struct {
	UID    string        `json:"uid"`
	Agents []AgentSignIn `json:"agents"`
	// RefusedBefore is, by client, until when refresh tokens without a sign-in's id were
	// given out that are refused now. The Auth API gave those out before it kept sign-ins.
	RefusedBefore map[string]time.Time `json:"refusedBefore,omitempty"`
}

func (r *AgentSignIns) find(id string) *AgentSignIn {
	if i := slices.IndexFunc(r.Agents, func(a AgentSignIn) bool { return a.ID == id }); i >= 0 {
		return &r.Agents[i]
	}
	return nil
}

// tidy forgets what can't matter any more: sign-ins whose newest refresh token has lapsed
// by now.
func (r *AgentSignIns) tidy(now time.Time, ttl time.Duration) {
	r.Agents = slices.DeleteFunc(r.Agents, func(a AgentSignIn) bool {
		return !now.Before(laterOf(a.LastUsedAt.Add(usedEvery), a.EndedAt).Add(ttl))
	})
	for client, at := range r.RefusedBefore {
		if !now.Before(at.Add(ttl)) {
			delete(r.RefusedBefore, client)
		}
	}
	for len(r.Agents) > maxSignIns {
		oldest := 0
		for i, a := range r.Agents {
			if a.LastUsedAt.Before(r.Agents[oldest].LastUsedAt) {
				oldest = i
			}
		}
		// A token whose sign-in isn't in the record is refused.
		r.Agents = slices.Delete(r.Agents, oldest, oldest+1)
	}
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// live are the sign-ins that haven't ended or lapsed, the one used last first.
func (r *AgentSignIns) live() []AgentSignIn {
	out := []AgentSignIn{}
	for _, a := range r.Agents {
		if a.EndedAt.IsZero() {
			out = append(out, a)
		}
	}
	slices.SortStableFunc(out, func(a, b AgentSignIn) int { return b.LastUsedAt.Compare(a.LastUsedAt) })
	return out
}

// AgentSignIns reads a person's record, which is empty for one who has none.
func (d *Directory) AgentSignIns(ctx context.Context, uid string) (*AgentSignIns, error) {
	r, _, err := d.agentSignIns(ctx, uid)
	return r, err
}

func (d *Directory) agentSignIns(ctx context.Context, uid string) (*AgentSignIns, uint64, error) {
	ev, seq, err := d.last(ctx, subject.AuthAgents(d.Project, d.Env, uid))
	if errors.Is(err, ErrNotFound) {
		return &AgentSignIns{UID: uid}, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var r AgentSignIns
	if err := json.Unmarshal(ev.Data, &r); err != nil {
		return nil, 0, fmt.Errorf("where the agents of %s are signed in: %w", uid, err)
	}
	return &r, seq, nil
}

// changeSignIns changes a person's record with change, which says whether it did. If
// somebody else writes to it meanwhile, it starts anew. Only the newest event is kept:
// it has all that counts, and an agent at work writes one an hour.
func (d *Directory) changeSignIns(ctx context.Context, uid string, by event.Origin, change func(*AgentSignIns) (bool, error)) error {
	subj := subject.AuthAgents(d.Project, d.Env, uid)
	for range changeAttempts {
		r, seq, err := d.agentSignIns(ctx, uid)
		if err != nil {
			return err
		}
		if changed, err := change(r); err != nil || !changed {
			return err
		}
		if r.Agents == nil {
			r.Agents = []AgentSignIn{}
		}
		ev, err := d.event(event.AgentsUpdated, uid, by, r)
		if err != nil {
			return err
		}
		b, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		_, err = d.JS.Publish(ctx, subj, b, jetstream.WithExpectLastSequencePerSubject(seq), jetstream.WithMsgID(ev.ID))
		if isWrongSeq(err) {
			continue
		}
		if err != nil {
			return err
		}
		if seq > 0 {
			st, err := d.JS.Stream(ctx, d.Stream())
			if err == nil {
				err = st.Purge(ctx, jetstream.WithPurgeSubject(subj), jetstream.WithPurgeKeep(1))
			}
			if err != nil { // the next change does it
				slog.WarnContext(ctx, "auth: earlier events of a person's agent sign-ins stay", "err", err)
			}
		}
		return nil
	}
	return fmt.Errorf("%w of where the agents of user %s are signed in, retry", errConcurrent, uid)
}

// deviceName is a machine's name as it is kept: printable, and not too long.
func deviceName(s string) string {
	rs := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))))
	return strings.TrimSpace(string(rs[:min(len(rs), maxDevice)]))
}

// newSignIn writes down that a person signed a client in, and returns the sign-in's id.
func (s *Service) newSignIn(ctx context.Context, uid, client, model, device string) (string, error) {
	now := s.Issuer.now().UTC()
	a := AgentSignIn{ID: event.NewID(), Client: client, Model: model, Device: deviceName(device), SignedInAt: now, LastUsedAt: now}
	return a.ID, s.Dir.changeSignIns(ctx, uid, s.origin(event.AuthUser, uid), func(r *AgentSignIns) (bool, error) {
		r.Agents = append(r.Agents, a)
		r.tidy(now, s.Issuer.RefreshTTL)
		return true, nil
	})
}

// errSignInEnded is the refusal of an agent whose person removed it.
var errSignInEnded = fmt.Errorf("%w: this agent's sign-in was removed", ErrInvalidToken)

// origin is the client agent that the refresh token was given to.
func (c *clientRefreshClaims) origin(s *Service) event.Origin {
	o := s.origin(event.AuthAgent, ClientSubject(c.Client, c.Subject))
	o.OnBehalfOf, o.AgentRevision = c.Subject, cmp.Or(c.Model, UndeclaredModel)
	return o
}

// useSignIn checks that the sign-in that a client's refresh token is of hasn't ended,
// notes that it is in use, and returns its id. A refresh token from before sign-ins were
// kept gets one, always the same one, however often it is used.
func (s *Service) useSignIn(ctx context.Context, c *clientRefreshClaims, device string) (string, error) {
	now, device := s.Issuer.now().UTC(), deviceName(device)
	id, unlisted := c.SignIn, c.SignIn == ""
	if unlisted {
		id = "before-" + c.ID
	}
	refused, known := false, false
	err := s.Dir.changeSignIns(ctx, c.Subject, c.origin(s), func(r *AgentSignIns) (bool, error) {
		a := r.find(id)
		refused = a == nil && !unlisted || a != nil && !a.EndedAt.IsZero() ||
			unlisted && c.IssuedAt != nil && !c.IssuedAt.Time().After(r.RefusedBefore[c.Client])
		if refused {
			return false, nil
		}
		changed := false
		known = a != nil
		if a == nil {
			r.Agents = append(r.Agents, AgentSignIn{ID: id, Client: c.Client, Model: c.Model})
			a = &r.Agents[len(r.Agents)-1]
		}
		if a.Device == "" && device != "" {
			a.Device, changed = device, true
		}
		if now.Sub(a.LastUsedAt) >= usedEvery {
			a.LastUsedAt, changed = now, true
		}
		if changed {
			r.tidy(now, s.Issuer.RefreshTTL)
		}
		return changed, nil
	})
	if err != nil && known && !refused {
		// Only the note of its last use wasn't written, and an agent at work goes on without.
		slog.WarnContext(ctx, "auth: when an agent was last used isn't noted", "err", err)
		return id, nil
	}
	if err != nil {
		return "", err
	}
	if refused {
		return "", errSignInEnded
	}
	return id, nil
}

// EndedAgents says which of a person's sign-ins ended.
type EndedAgents struct {
	Ended []AgentSignIn `json:"ended"`
	// Left is how many sign-ins of the same client the person still has.
	Left int `json:"left"`
}

// endSignIns ends a person's sign-in by its id, or all of a client's if id is "". It is
// ErrNotFound for an id that they don't have, and does nothing anew for one that ended.
func (s *Service) endSignIns(ctx context.Context, uid, id, client string, by event.Origin) (EndedAgents, error) {
	var out EndedAgents
	now := s.Issuer.now().UTC()
	err := s.Dir.changeSignIns(ctx, uid, by, func(r *AgentSignIns) (bool, error) {
		out = EndedAgents{Ended: []AgentSignIn{}}
		of, all := client, id == ""
		if !all {
			a := r.find(id)
			if a == nil {
				return false, fmt.Errorf("%w: no such sign-in of yours", ErrNotFound)
			}
			of = a.Client
		}
		changed := false
		for i := range r.Agents {
			switch a := &r.Agents[i]; {
			case all && a.Client == of && a.EndedAt.IsZero(), a.ID == id && a.EndedAt.IsZero():
				a.EndedAt, changed = now, true
				out.Ended = append(out.Ended, *a)
			case a.ID == id:
				out.Ended = append(out.Ended, *a)
			case a.Client == of && a.EndedAt.IsZero():
				out.Left++
			}
		}
		// Older refresh tokens of a sign-in from before these were kept have no id to know
		// them by, so none without one is good any more.
		// An agent that signs itself out has only the one, and the rest are other machines'.
		if all || changed && strings.HasPrefix(id, "before-") && by.AuthType != event.AuthAgent {
			if r.RefusedBefore == nil {
				r.RefusedBefore = map[string]time.Time{}
			}
			r.RefusedBefore[of], changed = now, true
		}
		if changed {
			r.tidy(now, s.Issuer.RefreshTTL)
		}
		return changed, nil
	})
	return out, err
}

// self is the person who sends their own token, not an agent's.
func (s *Service) self(r *http.Request) (*Claims, error) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, ErrInvalidToken
	}
	c, err := s.Issuer.Verify(bearer)
	if err != nil {
		return nil, err
	}
	if c.Kind != KindUser || c.Subject == "" || c.OnBehalfOf != "" || c.Actor != nil {
		return nil, fmt.Errorf("%w: only a person's own token shows or removes their agents", ErrForbidden)
	}
	return c, c.errByServer()
}

// myAgents answers GET /v1/users/me/agents.
func (s *Service) myAgents(w http.ResponseWriter, r *http.Request) {
	c, err := s.self(r)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	rec, err := s.Dir.AgentSignIns(r.Context(), c.Subject)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	rec.tidy(s.Issuer.now(), s.Issuer.RefreshTTL)
	// When one of each client's last ended, so that whoever knows an agent from elsewhere
	// can tell whether it may still be signed in.
	ended := map[string]time.Time{}
	for client, at := range rec.RefusedBefore {
		ended[client] = at
	}
	for _, a := range rec.Agents {
		if !a.EndedAt.IsZero() {
			ended[a.Client] = laterOf(ended[a.Client], a.EndedAt)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusOK, MyAgents{Agents: rec.live(), Ended: ended})
}

// MyAgents is the answer of GET /v1/users/me/agents.
type MyAgents struct {
	Agents []AgentSignIn `json:"agents"`
	// Ended is, by client, when a sign-in of it last ended.
	Ended map[string]time.Time `json:"ended,omitempty"`
}

// endMyAgents answers DELETE /v1/users/me/agents/{id} and DELETE /v1/users/me/agents?client=.
func (s *Service) endMyAgents(w http.ResponseWriter, r *http.Request) {
	c, err := s.self(r)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	id, client := r.PathValue("id"), r.URL.Query().Get("client")
	if (id == "") == (client == "") || client != "" && !clientName.MatchString(client) {
		s.write(w, nil, fmt.Errorf("%w: name one sign-in, or a client", ErrBadRequest))
		return
	}
	out, err := s.endSignIns(r.Context(), c.Subject, id, client, s.origin(c.AuthType(), c.Subject))
	switch {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": "you have no such sign-in"})
	case err != nil:
		s.write(w, nil, err)
	default:
		w.Header().Set("Cache-Control", "no-store")
		reply(w, http.StatusOK, out)
	}
}

// revoke is the OAuth revocation endpoint (RFC 7009): whoever has a client agent's refresh
// token ends the sign-in that it is of. A token that isn't good any more is no error.
func (s *Service) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("token") == "" {
		s.write(w, nil, ErrBadRequest)
		return
	}
	var c clientRefreshClaims
	if err := s.Issuer.verify(r.PostForm.Get("token"), s.Issuer.refreshAudience(), &c, &c.Claims); err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if c.Typ != typClientRefresh || c.Subject == "" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "unsupported_token_type", "error_description": "only a client agent's refresh token can be revoked"})
		return
	}
	id, err := s.useSignIn(r.Context(), &c, "")
	if errors.Is(err, ErrInvalidToken) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err == nil {
		_, err = s.endSignIns(r.Context(), c.Subject, id, "", c.origin(s))
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.write(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}
