// Package boards serves the desk of many projects from one process: the board that a
// project's people and their agents work from, and the project's code (internal/repos).
//
// Each project has its board in an environment of its own on a shared cluster, beside the
// one that its app runs in. So its data has an account, a database and a signing key that
// no other project's has. This process has no rights of its own to any of them. Every call
// brings two tokens of that project's Auth API: the caller's, and one of the service that
// calls (ServiceHeader), which needs the roles desk, checker and boards. Both are checked against the
// project's own keys, so one project's tokens open nothing of another.
package boards

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	problemsapp "github.com/ns-consult/flyerbase/examples/problems"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/deskui"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/front"
	"github.com/ns-consult/flyerbase/internal/pagecheck"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/repos"
)

const (
	// ServiceHeader has the token of the service that calls, a workload of the board's
	// environment.
	ServiceHeader = "X-Board-Token"
	// AppHeader has, for the Data and People pages, a token of the app's own environment that the
	// service made for somebody who may see all of the app's data and accounts.
	AppHeader = "X-App-Token"
	// Problem is the one problem that each board has.
	Problem = "app"
	// Role is what lets a service set boards up and change their code.
	Role = "boards"

	// idle is how long an unused board stays in memory.
	idle    = 30 * time.Minute
	maxBody = 40 << 20
	// tries is how often a request goes to a front that is too busy for it.
	tries = 5
)

var projectName = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// Server serves boards under /boards/{project}/.
type Server struct {
	// Front is the front's address inside the cluster, such as
	// http://flyerbase-front.flyerbase-system:8080, and Domain its wildcard host's.
	Front  *url.URL
	Domain string
	// Env is the environment that a project's board is in.
	Env string
	// Issuer is the environments' token issuer, with {label} for each one's name at the
	// front.
	Issuer string
	// Lease is how long an item stays an agent's that says nothing, and MaxHold how long
	// at most.
	Lease, MaxHold time.Duration
	Repos          *repos.Store
	Version        string
	// HTTP makes the calls to the front; nil means one with a timeout that a sleeping
	// environment can wake up in.
	HTTP http.RoundTripper

	mu     sync.Mutex
	boards map[string]*board
}

// board is what the process keeps of one project.
type board struct {
	desk *desk.Desk
	mcp  http.Handler
	as   func(token string) desk.Client
	auth caller.Authenticator
	// service is the last good token of the service that calls.
	service atomic.Pointer[string]
	used    time.Time
}

// toFront sends requests for an environment's address to the front.
type toFront struct {
	front *url.URL
	next  http.RoundTripper
}

// RoundTrip waits and asks again when the front says that the board gets too many requests
// at the moment: one page or one call of a tool takes many, so a few tools at once reach
// that limit for a second. The front turned the request away, so nothing happens twice.
func (t toFront) RoundTrip(r *http.Request) (*http.Response, error) {
	to := *r.URL
	to.Scheme, to.Host = t.front.Scheme, t.front.Host
	for try := 1; ; try++ {
		c := r.Clone(r.Context())
		c.Host, c.URL = r.URL.Host, &to
		if try > 1 && r.GetBody != nil {
			body, err := r.GetBody()
			if err != nil {
				return nil, err
			}
			c.Body = body
		}
		res, err := t.next.RoundTrip(c)
		if err != nil || res.StatusCode != http.StatusTooManyRequests || try == tries || r.Body != nil && r.Body != http.NoBody && r.GetBody == nil {
			return res, err
		}
		// A longer wait is for a limit that a few seconds don't help with.
		after, err := strconv.Atoi(res.Header.Get("Retry-After"))
		if err != nil || after < 1 || after > 5 {
			return res, nil
		}
		_ = res.Body.Close()
		wait := time.Duration(after) * time.Second
		select {
		case <-time.After(wait + rand.N(wait)): // not all of them at once
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}

// client makes calls to environments by their addresses at the front.
func (s *Server) client() *http.Client {
	next := s.HTTP
	if next == nil {
		next = http.DefaultTransport
	}
	return &http.Client{Transport: toFront{s.Front, next}, Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *Server) board(project string) *board {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for name, b := range s.boards {
		if now.Sub(b.used) > idle {
			delete(s.boards, name)
		}
	}
	if b, ok := s.boards[project]; ok {
		b.used = now
		return b
	}
	label := front.Label(project, s.Env)
	hc := s.client()
	at := "http://" + label + "." + s.Domain
	b := &board{used: now}
	b.auth = caller.Authenticator{Verifier: &authn.Verifier{Issuer: strings.ReplaceAll(s.Issuer, "{label}", label), Audience: "fb-" + project + "-" + s.Env,
		JWKSURL: at + "/auth/.well-known/jwks.json", Client: hc}}
	b.as = func(token string) desk.Client {
		return desk.Client{URL: at, HTTP: hc, Auth: func(r *http.Request) error { r.Header.Set("Authorization", "Bearer "+token); return nil }}
	}
	own := desk.Client{URL: at, HTTP: hc, Kept: &desk.Kept{}, Auth: func(r *http.Request) error {
		t := b.service.Load()
		if t == nil {
			return errors.New("no service has called for this board yet")
		}
		r.Header.Set("Authorization", "Bearer "+*t)
		return nil
	}}
	b.desk = &desk.Desk{Data: own, Lease: s.Lease, MaxHold: s.MaxHold}
	b.mcp = (&desk.Server{Desk: b.desk, DataURL: at, HTTP: hc, Auth: b.auth, Version: s.Version}).Handler()
	if s.boards == nil {
		s.boards = map[string]*board{}
	}
	s.boards[project] = b
	return b
}

// refusal is an error for whoever called, with its status.
type refusal struct {
	status int
	reason string
}

func (r refusal) Error() string { return r.reason }

// serve hands a call on once it is from the service that runs this project's board.
func (s *Server) serve(h func(w http.ResponseWriter, r *http.Request, project string, b *board) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := func() (any, error) {
			project, token := r.PathValue("project"), r.Header.Get(ServiceHeader)
			if len(project) > 30 || !projectName.MatchString(project) || strings.Contains(project, "--") {
				return nil, refusal{http.StatusNotFound, "no such board"}
			}
			b := s.board(project)
			p, _, err := b.auth.PrincipalFromToken(r.Context(), token)
			if err != nil {
				return nil, refusal{http.StatusUnauthorized, "the service's token: " + err.Error()}
			}
			if p.AuthType != event.AuthWorkload || !slices.Contains(p.Roles, Role) {
				return nil, refusal{http.StatusForbidden, "only the service that runs this board calls here"}
			}
			b.service.Store(&token)
			r.Header.Del(ServiceHeader)
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			return h(w, r, project, b)
		}()
		if err != nil {
			fail(w, r, err)
			return
		}
		if out != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}
	}
}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadGateway
	var ref refusal
	var de *desk.Error
	switch {
	case errors.As(err, &ref):
		status = ref.status
	case errors.Is(err, repos.ErrBad):
		status = http.StatusBadRequest
	case errors.Is(err, repos.ErrMoved), errors.Is(err, desk.ErrNotHolder):
		status = http.StatusConflict
	case errors.Is(err, repos.ErrFull):
		status = http.StatusInsufficientStorage
	case errors.Is(err, desk.ErrNotAllowed):
		status = http.StatusForbidden
	case errors.As(err, &de) && de.Status < 500:
		status = de.Status
	}
	if status >= 500 {
		slog.ErrorContext(r.Context(), "board", "project", r.PathValue("project"), "path", r.URL.Path, "err", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return refusal{http.StatusBadRequest, "the request's body: " + err.Error()}
	}
	return nil
}

// MergeOut is a merge with the mistakes that it brings. Whoever asked for it decides
// whether it goes online with them.
type MergeOut struct {
	*repos.Merged
	Faults []pagecheck.Fault `json:"faults,omitempty"`
}

// LandIn is a merged change that is online now.
type LandIn struct {
	// On and Commit are Merged's.
	On     string `json:"on"`
	Commit string `json:"commit"`
	// Task is the item that it finishes, or "" for none, and Note what its maker says.
	// The caller's own token says whose item it is.
	Task   string `json:"task,omitempty"`
	Note   string `json:"note,omitempty"`
	Tokens int64  `json:"tokens,omitempty"`
}

// beta is the branch that a project's changes collect on, once it has releases.
const beta = "beta"

// ReleaseIn is a version that is online now: beta's newest one, or an earlier release.
type ReleaseIn struct {
	// On is the release that was online before it.
	On     string `json:"on"`
	Commit string `json:"commit"`
}

// FilesOut is a project's newest code, or that of one of its releases.
type FilesOut struct {
	Commit string            `json:"commit"`
	Files  map[string][]byte `json:"files"`
}

// Handler serves the boards, the pages, and at /app.json what a board's environment has
// to run (spec.app). It is for a service in front of it, and not for the public.
func (s *Server) Handler() (http.Handler, error) {
	app, err := problemsapp.App()
	if err != nil {
		return nil, fmt.Errorf("the board's rules: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(app)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	pages := deskui.Handler(deskui.Config{})
	for _, p := range deskui.Paths {
		mux.HandleFunc("GET /boards/{project}"+p, func(w http.ResponseWriter, r *http.Request) {
			http.StripPrefix("/boards/"+r.PathValue("project"), pages).ServeHTTP(w, r)
		})
	}
	const at = "/boards/{project}"
	mux.HandleFunc("PUT "+at, s.serve(func(_ http.ResponseWriter, r *http.Request, _ string, b *board) (any, error) {
		in := desk.Setup{}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		in.Problem = Problem
		return map[string]string{"problem": Problem}, b.desk.SetUp(r.Context(), in)
	}))
	mux.HandleFunc(at+"/mcp", s.serve(func(w http.ResponseWriter, r *http.Request, _ string, b *board) (any, error) {
		b.mcp.ServeHTTP(w, r)
		return nil, nil
	}))
	mux.HandleFunc("GET "+at+"/files", s.serve(func(_ http.ResponseWriter, r *http.Request, project string, _ *board) (any, error) {
		if commit := r.URL.Query().Get("commit"); commit != "" {
			files, err := s.Repos.FilesAt(r.Context(), project, commit)
			return FilesOut{commit, files}, err
		}
		commit, files, err := s.Repos.Files(r.Context(), project)
		return FilesOut{commit, files}, err
	}))
	mux.HandleFunc("POST "+at+"/beta", s.serve(func(_ http.ResponseWriter, r *http.Request, project string, b *board) (any, error) {
		if err := s.Repos.StartBeta(r.Context(), project); err != nil {
			return nil, err
		}
		if err := b.desk.Collect(r.Context(), Problem, beta); err != nil {
			return nil, err
		}
		return s.stand(r.Context(), project, b)
	}))
	mux.HandleFunc("GET "+at+"/releases", s.serve(func(_ http.ResponseWriter, r *http.Request, project string, b *board) (any, error) {
		return s.stand(r.Context(), project, b)
	}))
	mux.HandleFunc("POST "+at+"/release", s.serve(s.release))
	mux.HandleFunc("POST "+at+"/merge", s.serve(func(_ http.ResponseWriter, r *http.Request, project string, _ *board) (any, error) {
		var in repos.Change
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		m, err := s.Repos.Merge(r.Context(), project, in)
		if err != nil || m.Commit == "" || m.Commit == m.On {
			return MergeOut{Merged: m}, err
		}
		found, err := s.check(r.Context(), project, m.On, m.Files)
		return MergeOut{m, found.Faults}, err
	}))
	mux.HandleFunc("POST "+at+"/land", s.serve(s.land))
	mux.HandleFunc("GET "+at+"/bundle", s.serve(func(w http.ResponseWriter, r *http.Request, project string, _ *board) (any, error) {
		w.Header().Set("Content-Type", "application/octet-stream")
		var out bytes.Buffer
		ok, err := s.Repos.Bundle(r.Context(), project, &out)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refusal{http.StatusNotFound, "the project has no code yet"}
		}
		// Whoever puts it in an archive needs its size first.
		w.Header().Set("Content-Length", strconv.Itoa(out.Len()))
		_, _ = out.WriteTo(w)
		return nil, nil
	}))
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		mux.HandleFunc(m+" "+at+"/appdata/{env}/{rest...}", s.serve(s.appData))
	}
	mux.HandleFunc("DELETE "+at, s.serve(func(w http.ResponseWriter, _ *http.Request, project string, _ *board) (any, error) {
		if err := s.Repos.Remove(project); err != nil {
			return nil, err
		}
		s.mu.Lock()
		delete(s.boards, project)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return nil, nil
	}))
	return mux, nil
}

// check looks at a change for what anybody can see without running it.
func (s *Server) check(ctx context.Context, project, on string, files map[string][]byte) (pagecheck.Report, error) {
	before := map[string][]byte{}
	if on != "" {
		var err error
		if before, err = s.Repos.At(ctx, project, on); err != nil {
			return pagecheck.Report{}, err
		}
	}
	return pagecheck.Changes(before, files), nil
}

// land makes a change the project's newest, and its item done.
func (s *Server) land(_ http.ResponseWriter, r *http.Request, project string, b *board) (any, error) {
	var in LandIn
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	ctx := r.Context()
	diff, landed := "", in.Commit != ""
	if !landed && in.Task != "" { // it needed no change: it goes out with what is there
		var err error
		if in.Commit, err = s.Repos.Head(ctx, project); err != nil {
			return nil, err
		}
		in.On = in.Commit
	} else if landed {
		var err error
		if diff, err = s.Repos.Land(ctx, project, in.On, in.Commit); err != nil {
			return nil, err
		}
	}
	defer func() {
		// The board can follow later: the next look at the releases sees to that.
		if _, err := s.stand(context.WithoutCancel(ctx), project, b); err != nil {
			slog.WarnContext(ctx, "the board doesn't know yet what is on beta", "project", project, "err", err)
		}
	}()
	if in.Task == "" {
		return map[string]bool{"landed": landed}, nil
	}
	p, err := b.auth.Principal(r)
	if err != nil {
		return nil, refusal{http.StatusUnauthorized, err.Error()}
	}
	c := desk.Caller{Person: p.Person()}
	switch {
	case p.AuthType == event.AuthAgent && c.Person != "":
		c.Agent, c.Model = p.ID, p.AgentRev
	case p.AuthType != event.AuthUser:
		return nil, refusal{http.StatusForbidden, "a person finishes an item, or somebody's agent"}
	}
	token, _ := authn.BearerToken(r)
	done := desk.Landing{Task: in.Task, Base: in.On, Commit: in.Commit, Diff: diff, Note: in.Note, Tokens: in.Tokens}
	steps, whole, err := s.Repos.Work(ctx, project, in.Task)
	if err != nil {
		slog.WarnContext(ctx, "only the last change of an item is on record", "project", project, "err", err)
	}
	if len(steps) > 0 {
		done.Base, done.Diff = steps[0].On, whole
	} else if landed && in.Commit != in.On {
		steps = []repos.Step{{On: in.On, Commit: in.Commit}}
	}
	done.Checks, done.Places = s.checked(ctx, project, steps)
	return map[string]bool{"landed": landed, "done": true}, b.desk.Land(context.WithoutCancel(ctx), b.as(token), c, done)
}

// checked are the checks that an item's changes pass, and where whoever reviews it looks
// first. They are online by now, so nothing here turns them away.
func (s *Server) checked(ctx context.Context, project string, steps []repos.Step) (passed []string, first []problems.Place) {
	if len(steps) == 0 {
		return nil, nil
	}
	// With what others did in between, so it only says what is left of each step.
	last, err := s.Repos.At(ctx, project, steps[len(steps)-1].Commit)
	var whole pagecheck.Report
	if err == nil {
		whole, err = s.check(ctx, project, steps[0].On, last)
	}
	if err != nil {
		slog.WarnContext(ctx, "a change isn't checked", "project", project, "err", err)
		return nil, nil
	}
	failed := map[string]bool{}
	for i, step := range steps {
		files, err := s.Repos.At(ctx, project, step.Commit)
		var found pagecheck.Report
		if err == nil {
			found, err = s.check(ctx, project, step.On, files)
		}
		if err != nil {
			slog.WarnContext(ctx, "a change isn't checked", "project", project, "commit", step.Commit, "err", err)
			return nil, nil
		}
		if i == len(steps)-1 { // what an earlier one got wrong may be right by now
			for _, f := range found.Faults {
				failed[f.Check] = true
			}
		}
		for _, p := range found.Places {
			// Of what came and went again, nothing is left to look at.
			if now := func(q problems.Place) bool { return q.Path == p.Path && q.Why == p.Why }; !slices.ContainsFunc(whole.Places, now) || slices.ContainsFunc(first, now) {
				continue
			}
			first = append(first, p)
		}
	}
	for _, name := range pagecheck.All {
		if !failed[name] {
			passed = append(passed, name)
		}
	}
	return passed, first
}

// stand says where the project's branches are, once its board says the same.
func (s *Server) stand(ctx context.Context, project string, b *board) (*repos.Released, error) {
	now, err := s.Repos.Released(ctx, project)
	if err != nil || now.Beta == "" {
		return now, err
	}
	out := now.Releases[0]
	return now, b.desk.Stand(ctx, Problem, desk.Stand{Beta: now.Beta, Main: now.Main, At: out.At, Has: func(ctx context.Context, commits []string) (map[string]bool, error) {
		return s.Repos.Has(ctx, project, out.Source, commits)
	}})
}

// release records what is online now, for the person who had it put there.
func (s *Server) release(_ http.ResponseWriter, r *http.Request, project string, b *board) (any, error) {
	var in ReleaseIn
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	p, err := b.auth.Principal(r)
	if err != nil {
		return nil, refusal{http.StatusUnauthorized, err.Error()}
	}
	if p.AuthType != event.AuthUser || p.Person() == "" {
		return nil, refusal{http.StatusForbidden, "a release is a person's to make"}
	}
	if _, err := s.Repos.Release(r.Context(), project, in.On, in.Commit, p.Person()); err != nil {
		return nil, err
	}
	return s.stand(context.WithoutCancel(r.Context()), project, b)
}
