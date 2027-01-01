// Package athome is the console of an app on a cluster of one's own, on the computer of
// whoever runs that cluster: the pages of the project's board, its releases, and what
// puts a tool's folder on beta. It is the service that internal/boards wants in front of
// it, for one project and one person. Its rights are those of the person's kubeconfig.
package athome

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/boards"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/environments"
	"github.com/ns-consult/flyerbase/internal/front"
	"github.com/ns-consult/flyerbase/internal/repos"
)

const (
	// Board is the environment with the project's board.
	Board = "board"
	// Beta is the one where new versions go first.
	Beta = "beta"

	cookie = "flyerbase-open"
	passes = 5 * time.Minute
)

// Server is one project's console.
type Server struct {
	Mover *environments.Mover
	// Kube reads what the app's functions write.
	Kube kubernetes.Interface
	// Project is the app, and Env the environment that its people use.
	Project, Env string
	// Front is where flyerbase-front can be reached, and Domain its own.
	Front  *url.URL
	Domain string
	Repos  *repos.Store
	// Key opens the pages, and ToolKey is what tools bring, after their name and a dot.
	Key, ToolKey string
	Version      string
	// Join is the command that makes a folder for a tool.
	Join string

	title, owner string
	people       []string
	issuer       *auth.Issuer
	// apps mint for the environments that the app runs in, by their names.
	apps   map[string]*auth.Issuer
	boards http.Handler
	// landing is held while a version goes online.
	landing sync.Mutex
}

// Open reads what the console needs of the cluster, and makes the beta if there is none.
func (s *Server) Open(ctx context.Context) error {
	app, err := s.Mover.Look(ctx, s.Project+"-"+s.Env)
	if err != nil {
		return err
	}
	s.title = cmp.Or(app.App.Name, s.Project)
	board, err := s.Mover.Look(ctx, s.Project+"-"+Board)
	if err != nil {
		return fmt.Errorf("the project's board: %w", err)
	}
	if s.issuer, err = s.issuerOf(Board, board.App.SigningKey); err != nil {
		return err
	}
	if s.boards, err = (&boards.Server{Front: s.Front, Domain: s.Domain, Env: Board, Issuer: "https://{label}." + s.Domain + "/auth",
		Lease: 45 * time.Minute, MaxHold: 8 * time.Hour, Repos: s.Repos, Version: s.Version}).Handler(); err != nil {
		return err
	}
	if s.owner, s.people, err = s.whose(ctx); err != nil {
		return fmt.Errorf("the board: %w", err)
	}
	if err := s.startBeta(ctx); err != nil {
		return err
	}
	s.apps = map[string]*auth.Issuer{}
	for _, env := range []string{s.Env, Beta} {
		if err := s.Mover.Console(ctx, s.Project+"-"+env); err != nil {
			return fmt.Errorf("the Data page for %s: %w", env, err)
		}
		e, err := s.Mover.Look(ctx, s.Project+"-"+env)
		if err != nil {
			return err
		}
		if s.apps[env], err = s.issuerOf(env, e.App.SigningKey); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) issuerOf(env string, pem []byte) (*auth.Issuer, error) {
	keys, err := auth.ParseKey("key", pem)
	return &auth.Issuer{URL: s.address(env) + "/auth", Audience: "fb-" + s.Project + "-" + env, Keys: keys, TTL: passes}, err
}

// whose is the person that the board was made for, and all who belong to it.
func (s *Server) whose(ctx context.Context) (string, []string, error) {
	token, err := s.service()
	if err != nil {
		return "", nil, err
	}
	c := desk.Client{URL: s.Front.String(), HTTP: &http.Client{Timeout: time.Minute}, Auth: func(r *http.Request) error {
		r.Host = front.Label(s.Project, Board) + "." + s.Domain
		r.Header.Set("Authorization", "Bearer "+token)
		return nil
	}}
	doc, err := c.Get(ctx, "problems/"+boards.Problem)
	if err != nil {
		return "", nil, err
	}
	owner, _ := doc.Data["owner"].(string)
	if owner == "" {
		return "", nil, errors.New("it has no owner")
	}
	people := []string{owner}
	if all, ok := doc.Data["members"].([]any); ok {
		for _, p := range all {
			if p, ok := p.(string); ok && p != owner {
				people = append(people, p)
			}
		}
	}
	return owner, people, nil
}

func (s *Server) service() (string, error) {
	c := auth.Claims{Kind: auth.KindWorkload, Roles: []string{"admin", "desk", "checker", boards.Role}}
	c.Subject = "flyerbase-open"
	token, _, err := s.issuer.Mint(c)
	return token, err
}

// person is the token of the board's owner, or that of their tool.
func (s *Server) person(tool string) (string, error) {
	yes := true
	c := auth.Claims{Kind: auth.KindUser, EmailVerified: &yes}
	c.Subject = s.owner
	if tool != "" {
		c = auth.Claims{Kind: auth.KindAgent, OnBehalfOf: s.owner, OnBehalfVerified: &yes, AgentRevision: auth.UndeclaredModel, Scope: "desk problems:plan", Hops: 1}
		c.Subject = auth.ClientSubject(tool, s.owner)
	}
	token, _, err := s.issuer.Mint(c)
	return token, err
}

// Error is what somebody is told who asked for something that can't be.
type Error string

func (e Error) Error() string { return string(e) }

// onBoard calls internal/boards, with token or only as this service.
func (s *Server) onBoard(ctx context.Context, method, at, token string, in, out any) error {
	service, err := s.service()
	if err != nil {
		return err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, method, "http://boards/boards/"+s.Project+at, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set(boards.ServiceHeader, service)
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := &answer{header: http.Header{}, status: http.StatusOK}
	s.boards.ServeHTTP(w, r)
	if w.status/100 != 2 {
		var e struct{ Error string }
		_ = json.Unmarshal(w.body.Bytes(), &e)
		if w.status < http.StatusInternalServerError {
			return Error(cmp.Or(e.Error, http.StatusText(w.status)))
		}
		return fmt.Errorf("the board: %s", cmp.Or(e.Error, http.StatusText(w.status)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(w.body.Bytes(), out)
}

// answer keeps what a handler says.
type answer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.header }
func (a *answer) WriteHeader(status int)      { a.status = status }
func (a *answer) Write(b []byte) (int, error) { return a.body.Write(b) }

// Handler serves the console, for this computer alone.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /{$}", s.page(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/swarm/problems/", http.StatusSeeOther)
	}))
	mux.Handle("GET /swarm/{rest...}", s.page(s.pass))
	mux.Handle("GET /swarm/shared/config.json", s.page(s.config))
	mux.Handle("POST /swarm/auth/token", s.page(func(w http.ResponseWriter, _ *http.Request) {
		token, err := s.person("")
		say(w, map[string]string{"access_token": token}, err)
	}))
	mux.Handle("POST /swarm/mcp", s.page(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("rest", "mcp")
		s.pass(w, r)
	}))
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		mux.Handle(m+" /swarm/appdata/{env}/{rest...}", s.page(s.data))
	}
	mux.Handle("GET /swarm/appfunctions/{env}/state", s.page(s.ofApp(s.functions)))
	mux.Handle("PUT /swarm/appfunctions/{env}/secrets/{secret}", s.page(s.ofApp(s.setSecret)))
	mux.Handle("DELETE /swarm/appfunctions/{env}/secrets/{secret}", s.page(s.ofApp(func(_ http.ResponseWriter, r *http.Request, env string) (any, error) {
		return struct{}{}, s.Mover.DeleteSecret(r.Context(), env, r.PathValue("secret"))
	})))
	mux.Handle("GET /tools", s.page(s.tools))
	mux.Handle("GET /releases", s.page(func(w http.ResponseWriter, r *http.Request) {
		out, err := s.releases(r.Context())
		say(w, out, err)
	}))
	mux.Handle("POST /releases", s.page(func(w http.ResponseWriter, r *http.Request) {
		out, err := s.release(r)
		say(w, out, err)
	}))
	mux.Handle("POST /mcp", s.tool(s.mcp))
	mux.Handle("PUT /api/app", s.tool(func(w http.ResponseWriter, r *http.Request, name string) {
		out, err := s.put(w, r, name)
		say(w, out, err)
	}))
	return mux
}

// here says whether a request is for this computer's own address: a page elsewhere can
// have its name lead here.
func here(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	return host == "127.0.0.1" || host == "localhost"
}

func same(a, b string) bool { return b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// page is for the browser that opened the address with the key in it.
func (s *Server) page(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !here(r) {
			http.Error(w, "this console answers at 127.0.0.1 only", http.StatusMisdirectedRequest)
			return
		}
		if r.Method == http.MethodGet && same(r.URL.Query().Get("key"), s.Key) {
			http.SetCookie(w, &http.Cookie{Name: cookie, Value: s.Key, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode}) //nolint:gosec // plain HTTP on this computer
			http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
			return
		}
		c, err := r.Cookie(cookie)
		if err != nil || !same(c.Value, s.Key) {
			http.Error(w, "open the address that flyerbase projects open printed", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); r.Method != http.MethodGet && o != "http://"+r.Host {
			http.Error(w, "not from another page", http.StatusForbidden)
			return
		}
		h(w, r)
	})
}

// tool is for a tool with its key: its name, a dot and ToolKey.
func (s *Server) tool(h func(w http.ResponseWriter, r *http.Request, name string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		name, secret, _ := strings.Cut(key, ".")
		if !here(r) || !toolName.MatchString(name) || !same(secret, s.ToolKey) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"this key doesn't open the app here"}` + "\n"))
			return
		}
		h(w, r, name)
	})
}

// data hands a request of the Data and People pages on, with a token of the app's own environment.
func (s *Server) data(w http.ResponseWriter, r *http.Request) {
	env := r.PathValue("env")
	issuer := s.apps[env]
	if issuer == nil {
		http.NotFound(w, r)
		return
	}
	c := auth.Claims{Kind: auth.KindWorkload, Roles: []string{"admin"}}
	c.Subject = "flyerbase-open"
	token, _, err := issuer.Mint(c)
	if err != nil {
		say(w, nil, err)
		return
	}
	r.Header.Set(boards.AppHeader, token)
	r.SetPathValue("rest", "appdata/"+env+"/"+r.PathValue("rest"))
	s.pass(w, r)
}

// ofApp is for one of the environments that the app runs in.
func (s *Server) ofApp(h func(w http.ResponseWriter, r *http.Request, env string) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		env := r.PathValue("env")
		if s.apps[env] == nil {
			http.NotFound(w, r)
			return
		}
		out, err := h(w, r, s.Project+"-"+env)
		var no environments.Refused
		if errors.As(err, &no) {
			err = Error(no.Reason)
		}
		say(w, out, err)
	}
}

// functions is what the Functions page shows.
func (s *Server) functions(_ http.ResponseWriter, r *http.Request, env string) (any, error) {
	is, err := s.Mover.Functions(r.Context(), s.Kube, env)
	if err != nil {
		return nil, err
	}
	secrets, err := s.Mover.Secrets(r.Context(), env)
	return struct {
		*environments.AppFunctions
		Secrets []environments.AppSecret `json:"secrets"`
	}{is, secrets}, err
}

func (s *Server) setSecret(w http.ResponseWriter, r *http.Request, env string) (any, error) {
	var in struct{ Value string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in) != nil {
		return nil, Error("The value is missing, or too large.")
	}
	return struct{}{}, s.Mover.SetSecret(r.Context(), env, r.PathValue("secret"), []byte(in.Value))
}

// pass hands a request on to internal/boards.
func (s *Server) pass(w http.ResponseWriter, r *http.Request) {
	token, err := s.service()
	if err != nil {
		say(w, nil, err)
		return
	}
	to := r.Clone(r.Context())
	to.URL = &url.URL{Path: "/boards/" + s.Project + "/" + r.PathValue("rest"), RawQuery: r.URL.RawQuery}
	to.Header.Del("Cookie")
	to.Header.Set(boards.ServiceHeader, token)
	s.boards.ServeHTTP(w, to)
}

func (s *Server) address(env string) string {
	return "https://" + front.Label(s.Project, env) + "." + s.Domain
}

func (s *Server) config(w http.ResponseWriter, _ *http.Request) {
	people := map[string]string{s.owner: "You"}
	for i, p := range s.people[1:] {
		people[p] = fmt.Sprintf("Person %d", i+2)
	}
	say(w, map[string]any{"siteAuth": "/swarm/auth", "project": map[string]any{
		"name": s.title, "home": "/", "app": s.address(s.Env), "agents": "/tools", "people": people,
		"hide": []string{"ideas", "locks", "join"}, "releases": "/releases",
		"tabs":      []map[string]any{{"name": "Swarm", "href": "/swarm/problems/", "on": true}, {"name": "Data", "href": "/swarm/data/"}, {"name": "Files", "href": "/swarm/files/"}, {"name": "People", "href": "/swarm/people/"}, {"name": "Functions", "href": "/swarm/functions/"}},
		"data":      []map[string]any{{"name": "The app", "at": "../appdata/" + s.Env}, {"name": "Beta", "at": "../appdata/" + Beta}},
		"files":     []map[string]any{{"name": "The app", "at": "../appdata/" + s.Env, "app": s.address(s.Env)}, {"name": "Beta", "at": "../appdata/" + Beta, "app": s.address(Beta)}},
		"functions": []map[string]any{{"name": "The app", "at": "../appfunctions/" + s.Env, "app": s.address(s.Env)}, {"name": "Beta", "at": "../appfunctions/" + Beta, "app": s.address(Beta)}},
	}}, nil)
}

func say(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	var told Error
	switch {
	case errors.As(err, &told):
		w.WriteHeader(http.StatusBadRequest)
		v = map[string]string{"error": string(told)}
	case err != nil:
		slog.Error("open", "err", err)
		w.WriteHeader(http.StatusBadGateway)
		v = map[string]string{"error": err.Error()} // whoever reads it runs the cluster
	}
	_ = json.NewEncoder(w).Encode(v)
}
