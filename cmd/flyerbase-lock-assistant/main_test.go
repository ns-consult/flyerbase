package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/lockassist"
)

func args(more ...string) []string {
	return slices.Concat([]string{"-problems", "p1", "-tasks", "t1", "-auth", "http://auth", "-repository", "https://github.com/acme/calc", "-runner", "local"}, more)
}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "set -problems"},
		{args("-problems", " , "), "set -problems"},
		{[]string{"-problems", "p1"}, `set -tasks, the tasks to spend tokens on, or "all"`},
		{args("-tasks", ","), "set -tasks"},
		{[]string{"-problems", "p1", "-tasks", "all"}, "set -auth"},
		{args("-desk", "flyerbase-desk:8080/mcp"), `-desk "flyerbase-desk:8080/mcp": want the http`},
		{args("-desk", "http:///mcp"), "want the http"},
		{args("-desk", "http://u:p@desk/mcp"), "want the http"},
		{args("-desk", "http://desk/%zz"), "want the http"},
		{args("-model", ""), "-model and -session can't be empty"},
		{args("-session", ""), "-model and -session can't be empty"},
		{args("-rounds", "0"), "-rounds 0,"},
		{args("-spec-tokens", "0"), "-spec-tokens 0,"},
		{args("-answer-tokens", "-1"), "-answer-tokens -1,"},
		{args("-code-bytes", "0"), "-code-bytes 0,"},
		{args("-parallel", "0"), "-parallel 0 and"},
		{args("-poll", "0s"), "-poll 0s must be positive"},
		{args("-grace", "-1s"), "-grace -1s can't be negative"},
		{args("-once", "-lease", "assistant"), "leave out -lease"},
		{args("-repository", "http://github.com/acme/calc"), "want the https address"},
		{args("extra"), "unexpected arguments"},
		{args("-no-such-flag"), "not defined"},
	} {
		if _, err := parse(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.args, err, c.want)
		}
	}
	c, err := parse(args())
	if err != nil {
		t.Fatal(err)
	}
	if c.poll != time.Minute || c.once || c.addr != ":8080" {
		t.Errorf("defaults %+v", c)
	}
	a := assistant(c, checker.Local{})
	if d := a.Desk.(lockassist.MCPDesk).Server; d.Endpoint != "http://flyerbase-desk:8080/mcp" || d.Client != "flyerbase-lock-assistant" {
		t.Errorf("the desk %+v", d)
	}
	if g := a.Model.(lockassist.GatewayModel); g.Gateway.URL != "http://flyerbase-modelgw:8080" {
		t.Errorf("the gateway %+v", g)
	}
	if a.ModelName != "lock-assistant" || a.Session != "lock-assistant" || a.Rounds != 2 || a.SpecTokens != 200_000 || a.AnswerTokens != 48_000 ||
		a.CodeBytes != 200<<10 || a.Parallel != 1 || a.Grace != 0 || a.Repo.Branch != "main" || !slices.Equal(a.Problems, []string{"p1"}) || !slices.Equal(a.Tasks, []string{"t1"}) {
		t.Errorf("the assistant by default: %+v", a)
	}

	c, err = parse(args("-problems", "p1,p2", "-tasks", "all", "-model", "m", "-session", "s", "-rounds", "3", "-spec-tokens", "4", "-answer-tokens", "5",
		"-code-bytes", "6", "-parallel", "7", "-poll", "8s", "-grace", "9s", "-desk", "https://desk/mcp", "-modelgw", "http://gw", "-branch", "next", "-lease", "assistant"))
	if err != nil || c.poll != 8*time.Second || c.checks.Lease != "assistant" {
		t.Fatalf("%+v, %v", c, err)
	}
	a = assistant(c, checker.Local{})
	if a.Desk.(lockassist.MCPDesk).Server.Endpoint != "https://desk/mcp" || a.Model.(lockassist.GatewayModel).Gateway.URL != "http://gw" ||
		a.ModelName != "m" || a.Session != "s" || a.Rounds != 3 || a.SpecTokens != 4 || a.AnswerTokens != 5 || a.CodeBytes != 6 || a.Parallel != 7 || a.Grace != 9*time.Second ||
		a.Repo.Branch != "next" || a.Repo.URL != "https://github.com/acme/calc" || !slices.Equal(a.Problems, []string{"p1", "p2"}) || a.Tasks != nil {
		t.Errorf("the assistant: %+v", a)
	}
	// Every task has to be asked for by itself.
	if c, err := parse(args("-tasks", "all,t1")); err != nil || !slices.Equal(c.tasks, []string{"all", "t1"}) {
		t.Errorf("tasks %q, %v", c.tasks, err)
	}
}

// platform serves the Auth API, which gives the assistant its token for its
// service account's, and a desk that wants that token and has no spec to
// attack.
type platform struct {
	auth, desk, token string

	mu    sync.Mutex
	asked []desk.ReviewIn
	seen  chan struct{} // closed when the desk is first asked
	// before, when set, runs before the desk answers.
	before func(context.Context)
}

func newPlatform(t *testing.T) *platform {
	t.Helper()
	p := &platform{token: filepath.Join(t.TempDir(), "token"), seen: make(chan struct{})}
	if err := os.WriteFile(p.token, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" || r.FormValue("grant_type") != auth.GrantTokenExchange || r.FormValue("subject_token") != "sa-jwt" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(auth.Token{AccessToken: "assistant-token", ExpiresIn: 3600})
	}))
	t.Cleanup(authAPI.Close)
	s := mcp.NewServer(&mcp.Implementation{Name: "desk", Version: "test"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: desk.ToolReviewNext}, func(ctx context.Context, _ *mcp.CallToolRequest, in desk.ReviewIn) (*mcp.CallToolResult, desk.ReviewOut, error) {
		if p.before != nil {
			p.before(ctx)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.asked = append(p.asked, in); len(p.asked) == 1 {
			close(p.seen)
		}
		return nil, desk.ReviewOut{}, desk.ErrNoReview
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
	deskAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer assistant-token" {
			http.Error(w, "who is asking?", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { deskAPI.CloseClientConnections(); deskAPI.Close() })
	p.auth, p.desk = authAPI.URL, deskAPI.URL
	return p
}

func (p *platform) args(t *testing.T, more ...string) []string {
	return args(slices.Concat([]string{"-auth", p.auth, "-sa-token", p.token, "-desk", p.desk, "-mirror", t.TempDir()}, more)...)
}

// -once attacks what waits and exits; a desk it can't ask is an error.
func TestRunOnce(t *testing.T) {
	p := newPlatform(t)
	var out strings.Builder
	if err := run(p.args(t, "-once"), &out); err != nil || out.String() != "recorded 0 attacks\n" {
		t.Fatalf("%q, %v", out.String(), err)
	}
	if len(p.asked) != 1 || p.asked[0].Problem != "p1" {
		t.Errorf("the desk was asked %+v", p.asked)
	}
	if err := run(p.args(t, "-once", "-sa-token", filepath.Join(t.TempDir(), "missing")), &out); err == nil || !strings.Contains(err.Error(), "the assistant's token: ") {
		t.Errorf("no service account token: %v", err)
	}
	if err := run([]string{"-once"}, &out); err == nil {
		t.Error("no flags, no error")
	}
	if err := run(args("-once", "-runner", "sandbox", "-sandbox-warm-pool", "checks"), &out); err == nil || !strings.Contains(err.Error(), "kubernetes config") {
		t.Errorf("no cluster: %v", err)
	}
	// Told to stop before it is through, it hasn't done what it was asked.
	p.before = func(ctx context.Context) {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Error("the assistant waits for the desk after it was told to stop")
		}
	}
	if err := run(p.args(t, "-once"), &out); !errors.Is(err, context.Canceled) {
		t.Errorf("told to stop: %v", err)
	}
}

// The token goes to the desk alone, wherever the desk may send its callers.
func TestTokenStaysWithTheDesk(t *testing.T) {
	p := newPlatform(t)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("%s got the token %q", r.URL, r.Header.Get("Authorization"))
	}))
	t.Cleanup(elsewhere.Close)
	moved := httptest.NewServer(http.RedirectHandler(elsewhere.URL, http.StatusTemporaryRedirect))
	t.Cleanup(moved.Close)
	if err := run(p.args(t, "-once", "-desk", moved.URL), &strings.Builder{}); err == nil {
		t.Error("a desk that moved, no error")
	}
}

// logs keeps what the program logs.
type logs struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Without -once it goes on until it is told to stop.
func TestRun(t *testing.T) {
	var said logs
	before := slog.Default()
	t.Cleanup(func() { slog.SetDefault(before) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&said, nil)))
	p := newPlatform(t)
	ended := make(chan error, 1)
	go func() { ended <- run(p.args(t, "-addr", "127.0.0.1:0", "-grace", "1m"), &strings.Builder{}) }()
	select {
	case <-p.seen:
	case err := <-ended:
		t.Fatalf("it ended by itself: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("it never asked the desk")
	}
	select {
	case err := <-ended:
		t.Fatalf("it ended by itself: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("it didn't stop")
	}
	// It waits for what it has begun, and then has ten seconds to put things
	// away.
	if s := said.String(); !strings.Contains(s, "grace=1m10s") {
		t.Errorf("its log doesn't say how long it may still take: %s", s)
	}
	if err := run(p.args(t, "-addr", "not an address"), &strings.Builder{}); err == nil {
		t.Error("an address it can't listen on, no error")
	}
	// It takes turns only on a cluster.
	if err := run(p.args(t, "-lease", "assistant", "-kubeconfig", filepath.Join(t.TempDir(), "missing")), &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "-lease assistant") {
		t.Errorf("a lease with no cluster: %v", err)
	}
}
