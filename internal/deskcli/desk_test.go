package deskcli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// deskWorld is a real Auth API and a stand-in desk that serves the desk's
// tools over MCP, checking tokens as the desk does: one it can't verify
// gets 401 before any tool runs.
type deskWorld struct {
	t      *testing.T
	issuer *auth.Issuer
	ci     *auth.Issuer // gives CI jobs their tokens
	auth   *httptest.Server
	desk   *httptest.Server
	config string
	env    map[string]string
	agents *mcp.Server // the tools that an agent or a guest gets

	mu        sync.Mutex
	now       time.Time
	refused   map[string]bool // tokens the desk answers 401
	allStale  bool            // the desk answers every token 401
	isDown    bool            // the site in front of the desk answers 502
	drops     string          // and does that to the next call of this tool
	calls     []deskCall
	confirmed map[string]bool // cards the stand-in desk has locked
	// tooMany, when set, says which requests the site in front of the desk
	// answers 429, and after how long to try again.
	tooMany  func() (retryAfter string, refuse bool)
	slept    []time.Duration // the waits the commands made
	sleepErr error           // what a wait ends with
	// meanwhile, when set, happens while a command waits.
	meanwhile func()
	// live, when set, answers the desk's live feed.
	live http.HandlerFunc
	// has are the devices of whoever asks for theirs.
	has []desk.Device
	// next, review, write and beat, when set, say what the desk answers to the
	// nth call of desk_next, desk_review_next, desk_write_next and
	// desk_heartbeat.
	next, review, write func(n int) error
	beat                func(n int) (desk.Lease, error)
	// claimed is when the lease began on the task that desk_next or desk_work_next gives.
	claimed time.Time
	// work says of which kind the n-th call of desk_work_next gets some.
	work func(n int) (kind string, err error)
	// release, when set, says what the desk answers to the nth call of desk_release.
	release func(n int) error
	// said, when set, says what the desk answers to the nth call of desk_say.
	said func(n int, in desk.SayIn) (desk.Said, error)
	// last, when set, is what the board of problem pilot has bob's claude-code do last.
	last func() desk.LastVisit
	// more are on the list of problems besides. list, when set, says what the desk answers
	// to the nth call of desk_problems.
	more []desk.ProblemInfo
	list func(n int) error
	// kept is what desk_changes says of the problem kept.
	kept desk.Changes
	// strangers has the desk take every person for an agent.
	strangers bool
	// awake, when set, keeps this machine from going to sleep.
	awake func() (end func())
	// told is what somebody said to the agent, which comes with its next call,
	// unless that is one whose answer it says that no agent reads.
	told []desk.Message
	// notes stand on the board of problem followed.
	notes []desk.Note
}

type deskCall struct {
	tool, who string // who is the caller's subject, "" for a guest
	in        any
}

// problemsTool gives a stand-in desk server desk_problems, with a problem for
// its members and a public one.
func (w *deskWorld) problemsTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolProblems}, func(_ context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, desk.ProblemsOut, error) {
		who := w.record(req, desk.ToolProblems, nil)
		if w.list != nil {
			if err := w.list(w.count(desk.ToolProblems)); err != nil {
				return nil, desk.ProblemsOut{}, err
			}
		}
		return nil, desk.ProblemsOut{Problems: append([]desk.ProblemInfo{
			{ID: "pilot", Title: "Flyerbase \x1b[2Jroadmap", Visibility: "internal", Repository: "https://github.com/acme/app", Works: who != ""},
			{ID: "pub", Title: "Public", Visibility: "public"},
		}, w.more...)}, nil
	})
}

func newDeskWorld(t *testing.T) *deskWorld {
	t.Helper()
	w := &deskWorld{t: t, now: time.Now().Truncate(time.Second), refused: map[string]bool{}, env: map[string]string{}}
	w.config = filepath.Join(t.TempDir(), "conf", "desk.json")

	_, js := testenv.NATS(t)
	ctx := context.Background()
	dir := &auth.Directory{JS: js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"}
	if err := dir.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"bob"} {
		if err := dir.Create(ctx, &auth.User{UID: uid, CreatedAt: time.Now().UTC()},
			event.Origin{AuthType: event.AuthUser, AuthID: uid, Sensitivity: event.Confidential}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := auth.EphemeralKeys("k1")
	if err != nil {
		t.Fatal(err)
	}
	w.issuer = &auth.Issuer{URL: "https://auth.acme-dev.test", Audience: "fb-acme-dev", Keys: keys,
		TTL: 15 * time.Minute, RefreshTTL: time.Hour, Now: w.clock}
	w.ci = ciPlatform(t, w.clock)
	svc := &auth.Service{Project: "acme", Env: "dev", Issuer: w.issuer, Dir: dir, Config: &auth.Config{
		Clients: []auth.Client{{Name: "claude-code"}, {Name: "antigravity"}, {Name: "claude-code-3"}, {Name: "claude-code-4"}},
		Agents: []auth.Agent{{Name: "planner", Revision: "claude-planner-1", Workload: ciMain,
			Scopes: []string{"problems:read", "problems:spec", "problems:plan"}}},
	}, Upstream: &auth.Verifier{Now: w.clock, Upstreams: []auth.Upstream{{Issuer: w.ci.URL, Audience: w.ci.Audience, Kind: auth.KindWorkload}}}}
	w.auth = httptest.NewServer(svc.Handler())
	t.Cleanup(w.auth.Close)

	srv := mcp.NewServer(&mcp.Implementation{Name: "desk"}, nil)
	srv.AddReceivingMiddleware(w.tells)
	w.agents = srv
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolBrief}, func(_ context.Context, req *mcp.CallToolRequest, in desk.TaskIn) (*mcp.CallToolResult, desk.BriefOut, error) {
		w.record(req, desk.ToolBrief, in)
		if strings.HasPrefix(in.Problem, "gone") {
			return nil, desk.BriefOut{}, desk.NoProblem(in.Problem)
		}
		out := desk.BriefOut{Brief: "Task " + in.Task + "\n\tmake TestAdd pass\x1b]0;owned\x07"}
		if in.Files {
			out.Files = briefFiles(in.Problem)
		}
		if in.Problem == "collected" {
			out.Branch = "beta"
		}
		return nil, out, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolNext}, func(_ context.Context, req *mcp.CallToolRequest, in desk.NextIn) (*mcp.CallToolResult, desk.NextOut, error) {
		w.record(req, desk.ToolNext, in)
		if in.Problem == "drained" {
			return nil, desk.NextOut{}, errors.New("no task is ready on problem drained")
		}
		if w.next != nil {
			if err := w.next(w.count(desk.ToolNext)); err != nil {
				return nil, desk.NextOut{}, err
			}
		}
		out := nextOut(in.Problem, in.Files)
		out.Lease.ClaimedAt = w.claimed
		return nil, out, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolHeartbeat}, func(_ context.Context, req *mcp.CallToolRequest, in desk.HeartbeatIn) (*mcp.CallToolResult, desk.Lease, error) {
		w.record(req, desk.ToolHeartbeat, in)
		if w.beat != nil {
			l, err := w.beat(w.count(desk.ToolHeartbeat))
			l.Task = in.Task
			return nil, l, err
		}
		return nil, desk.Lease{Task: in.Task, ExpiresAt: noonAnd(10)}, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolHandin}, func(_ context.Context, req *mcp.CallToolRequest, in desk.HandinIn) (*mcp.CallToolResult, desk.HandinOut, error) {
		w.record(req, desk.ToolHandin, in)
		return nil, desk.HandinOut{Handin: "problems/pilot/handins/" + in.Task}, nil
	})
	w.upholdTool(srv)
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolTakeBack}, func(_ context.Context, req *mcp.CallToolRequest, in desk.TakeBackIn) (*mcp.CallToolResult, desk.TurnedDown, error) {
		w.record(req, desk.ToolTakeBack, in)
		out := desk.TurnedDown{Handin: in.Handin, Problem: "pilot", Task: "t1", Patch: "board:" + in.Handin, Rejected: desk.Rejected{TakenBack: true, Reason: in.Reason}}
		if in.Handin == "t1-8" {
			out.Patch = "https://github.com/acme/app/pull/8"
		}
		return nil, out, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolRelease}, func(_ context.Context, req *mcp.CallToolRequest, in desk.ReleaseIn) (*mcp.CallToolResult, desk.ReleaseOut, error) {
		w.record(req, desk.ToolRelease, in)
		if w.release != nil {
			if err := w.release(w.count(desk.ToolRelease)); err != nil {
				return nil, desk.ReleaseOut{}, err
			}
		}
		out := desk.ReleaseOut{Released: true}
		if in.Why == desk.WhyUnclear || len(in.Parts) > 0 {
			out.Question = "pilot-1"
		}
		return nil, out, nil
	})
	// As the desk does, only a person signed in as themselves is offered
	// desk_confirm, desk_reject, desk_approve, desk_admit, desk_close, desk_members and desk_open.
	people := mcp.NewServer(&mcp.Implementation{Name: "desk"}, nil)
	w.upholdTool(people)
	people.AddReceivingMiddleware(w.tells)
	w.lockTools(srv)
	w.lockTools(people)
	w.confirmTool(people)
	w.rejectTool(people)
	w.approveTool(people)
	w.admitTool(people)
	w.closeTool(people)
	w.membersTool(people)
	w.devicesTool(people)
	w.openTool(people)
	w.reviewTools(srv) // as the desk does, for agents only
	w.readTools(srv)
	w.judgeTools(srv)
	w.splitTool(srv)
	w.draftTool(srv)
	w.writeTool(srv)
	w.workTool(srv)
	w.summaryTool(srv)
	for _, s := range []*mcp.Server{srv, people} {
		w.problemsTool(s)
		w.statusTool(s)
		w.changesTool(s)
		w.publishTool(s)
		w.addTool(s)
		w.sayTool(s)
	}
	h := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			if c, err := w.issuer.Verify(tok); err == nil && c.Kind == auth.KindUser && !w.strangers {
				return people
			}
		}
		return srv
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	w.desk = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		down := w.isDown
		if w.drops != "" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			if bytes.Contains(b, []byte(strconv.Quote(w.drops))) {
				down, w.drops = true, ""
			}
		}
		w.mu.Unlock()
		if down {
			rw.WriteHeader(http.StatusBadGateway)
			return
		}
		if after, refuse := w.busy(); refuse {
			rw.Header().Set("Retry-After", after)
			http.Error(rw, "Too many requests. Slow down and try again.", http.StatusTooManyRequests)
			return
		}
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			w.mu.Lock()
			stale := w.allStale || w.refused[tok]
			w.mu.Unlock()
			if _, err := w.issuer.Verify(tok); err != nil || stale {
				rw.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				http.Error(rw, "sign in again", http.StatusUnauthorized)
				return
			}
		}
		if r.URL.Path == desk.ListenPath && w.live != nil {
			w.live(rw, r)
			return
		}
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(w.desk.Close)
	return w
}

// noonAnd is some minutes past noon on the day of the stand-in desk's leases.
func noonAnd(minutes int) time.Time { return time.Date(2026, 12, 23, 12, minutes, 0, 0, time.UTC) }

// nextOut is the task that the stand-in desk gives to make its change.
func nextOut(problem string, files bool) desk.NextOut {
	out := desk.NextOut{Lease: desk.Lease{Problem: problem, Task: "t1", Holder: "bob", ExpiresAt: noonAnd(5), HoldEndsAt: noonAnd(59)},
		Brief: "the brief", Then: "heartbeat, then hand in"}
	if files {
		out.Files = briefFiles(problem)
	}
	if problem == "collected" {
		out.Branch = "team/beta"
	}
	return out
}

// briefFiles is what the stand-in desk sends for a brief's files: the
// problems fixture's spec and its locked test, which a local check can
// run, which names the problem for calc and desk-only and another one for
// mixed-up, none for problem nospec, and a test that would land outside the
// directory for problem escape.
func briefFiles(problem string) map[string]string {
	switch problem {
	case "nospec":
		return nil
	case "calc", "desk-only":
		return map[string]string{desk.SpecFile: cliSpecOf(problem), "tests/double_test.go": cliLockedTest}
	case "mixed-up":
		return map[string]string{desk.SpecFile: cliSpecOf("calc"), "tests/double_test.go": cliLockedTest}
	case "escape":
		return map[string]string{desk.SpecFile: cliSpec(), "../escaped_test.go": cliLockedTest}
	}
	return map[string]string{desk.SpecFile: cliSpec(), "tests/double_test.go": cliLockedTest}
}

func (w *deskWorld) busy() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tooMany == nil {
		return "", false
	}
	return w.tooMany()
}

// sleep stands in for a wait.
func (w *deskWorld) sleep(_ context.Context, d time.Duration) error {
	if w.meanwhile != nil {
		w.meanwhile()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.slept = append(w.slept, d)
	return w.sleepErr
}

func (w *deskWorld) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *deskWorld) advance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

// record notes a tool call, and returns the caller's subject.
func (w *deskWorld) record(req *mcp.CallToolRequest, tool string, in any) string {
	who := ""
	if tok, ok := strings.CutPrefix(req.Extra.Header.Get("Authorization"), "Bearer "); ok {
		c, err := w.issuer.Verify(tok)
		if err != nil {
			w.t.Errorf("%s ran with a token the desk can't verify: %v", tool, err)
		} else {
			who = c.Subject
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, deskCall{tool: tool, who: who, in: in})
	return who
}

// asked is how many calls of tool with in the desk got.
func (w *deskWorld) asked(tool string, in any) int {
	w.t.Helper()
	said := func(in any) string {
		b, err := json.Marshal(in)
		if err != nil {
			w.t.Fatal(err)
		}
		return string(b)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c.tool == tool && said(c.in) == said(in) {
			n++
		}
	}
	return n
}

// count is how many calls of tool the desk got.
func (w *deskWorld) count(tool string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.calls {
		if c.tool == tool {
			n++
		}
	}
	return n
}

func (w *deskWorld) lastCall() deskCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.calls) == 0 {
		w.t.Fatal("the desk got no call")
	}
	return w.calls[len(w.calls)-1]
}

// userToken is a person's own Flyerbase token, in a file.
func (w *deskWorld) userToken(uid string) string {
	w.t.Helper()
	tok, _, err := w.issuer.Mint(auth.Claims{Claims: jwt.Claims{Subject: uid}, Kind: auth.KindUser})
	if err != nil {
		w.t.Fatal(err)
	}
	return w.file(uid+".token", tok)
}

func (w *deskWorld) file(name, content string) string {
	w.t.Helper()
	p := filepath.Join(w.t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content+"\n"), 0o600); err != nil {
		w.t.Fatal(err)
	}
	return p
}

// run runs flyerbase desk with the world's config file and environment.
func (w *deskWorld) run(args ...string) (string, string, error) {
	return w.runIn("", args...)
}

// runIn runs flyerbase desk with stdin.
func (w *deskWorld) runIn(stdin string, args ...string) (string, string, error) {
	return w.cli(stdin, func(d *deskCLI) error { return d.run(append([]string{args[0], "-config", w.config}, args[1:]...)) })
}

// cli runs a command with the world's environment.
func (w *deskWorld) cli(stdin string, run func(*deskCLI) error) (string, string, error) {
	var out, errOut bytes.Buffer
	err := run(&deskCLI{stdin: strings.NewReader(stdin), stdout: &out, stderr: &errOut, transport: http.DefaultTransport, now: w.clock,
		sleep: w.sleep, getenv: func(k string) string { return w.env[k] }, hostname: func() (string, error) { return "box", nil },
		interrupted: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		signals:     func() (<-chan os.Signal, func()) { return nil, func() {} }, self: program})
	return out.String(), errOut.String(), err
}

func (w *deskWorld) must(args ...string) string {
	w.t.Helper()
	out, errOut, err := w.run(args...)
	if err != nil {
		w.t.Fatalf("flyerbase desk %s: %v\n%s", strings.Join(args, " "), err, errOut)
	}
	return out
}

func (w *deskWorld) login(extra ...string) string {
	w.t.Helper()
	return w.must(append([]string{"login", "-desk", w.desk.URL, "-auth", w.auth.URL, "-token-file", w.userToken("bob")}, extra...)...)
}

func (w *deskWorld) saved() deskConfig {
	w.t.Helper()
	b, err := os.ReadFile(w.config)
	if err != nil {
		w.t.Fatal(err)
	}
	var c deskConfig
	if err := json.Unmarshal(b, &c); err != nil {
		w.t.Fatal(err)
	}
	return c
}

// claims verifies a token as the desk would.
func (w *deskWorld) claims(tok string) *auth.Claims {
	w.t.Helper()
	c, err := w.issuer.Verify(tok)
	if err != nil {
		w.t.Fatalf("token: %v", err)
	}
	return c
}

func TestDeskLoginAndHeaders(t *testing.T) {
	w := newDeskWorld(t)
	out := w.login("-model", "claude-opus-5-5")
	if !strings.Contains(out, "Signed in client:claude-code:bob for bob, with scope desk, to "+w.desk.URL+"/mcp") {
		t.Fatalf("login said %q", out)
	}
	for p, want := range map[string]os.FileMode{w.config: 0o600, filepath.Dir(w.config): 0o700} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: %v, %v; want mode %v", p, fi.Mode(), err, want)
		}
	}
	c := w.saved()
	if c.Agent != "client:claude-code:bob" || c.Person != "bob" || c.Model != "claude-opus-5-5" || c.Scope != "desk" ||
		c.Desk != w.desk.URL+"/mcp" || c.Auth != w.auth.URL || c.RefreshToken == "" || !c.ExpiresAt.Equal(w.clock().Add(15*time.Minute)) {
		t.Fatalf("saved %+v", c)
	}

	// headers is what Claude Code's headersHelper wants: a JSON object of
	// headers, with the agent's token, which isn't renewed while it's good.
	headers := func() string {
		t.Helper()
		var h map[string]string
		if err := json.Unmarshal([]byte(w.must("headers")), &h); err != nil || len(h) != 1 {
			t.Fatalf("headers: %v, %v", h, err)
		}
		tok, ok := strings.CutPrefix(h["Authorization"], "Bearer ")
		if !ok {
			t.Fatalf("headers %v", h)
		}
		if cl := w.claims(tok); cl.Subject != "client:claude-code:bob" || cl.OnBehalfOf != "bob" || cl.Kind != auth.KindAgent {
			t.Fatalf("token claims %+v", cl)
		}
		return tok
	}
	if tok := headers(); tok != c.AccessToken {
		t.Fatal("headers renewed a token that was good for 15 minutes")
	}
	w.advance(13 * time.Minute)
	if tok := headers(); tok != c.AccessToken {
		t.Fatal("headers renewed a token that was good for 2 more minutes")
	}

	// Within a minute of its expiry, the token is renewed and the new
	// tokens saved.
	w.advance(90 * time.Second)
	renewed := headers()
	if renewed == c.AccessToken {
		t.Fatal("headers gave a token that lapses within a minute")
	}
	c2 := w.saved()
	if c2.AccessToken != renewed || c2.RefreshToken == c.RefreshToken || !c2.ExpiresAt.Equal(w.clock().Add(15*time.Minute)) || c2.Agent != c.Agent {
		t.Fatalf("after renewal saved %+v", c2)
	}
	if tok := strings.TrimSpace(w.must("token")); tok != renewed {
		t.Fatalf("token printed %q", tok)
	}

	// The token goes to its own desk only.
	w.env["CLAUDE_CODE_MCP_SERVER_URL"] = "https://elsewhere.example/mcp"
	for _, cmd := range []string{"headers", "token"} {
		if out, _, err := w.run(cmd); err == nil || out != "" || !strings.Contains(err.Error(), "its own desk only") {
			t.Fatalf("%s for another server: %q, %v", cmd, out, err)
		}
	}
	w.env["CLAUDE_CODE_MCP_SERVER_URL"] = w.desk.URL + "/mcp"
	headers()

	out = w.must("status")
	for _, want := range []string{"client:claude-code:bob is signed in for bob", "scope desk and model claude-opus-5-5", "Desk: " + w.desk.URL + "/mcp", w.config} {
		if !strings.Contains(out, want) {
			t.Errorf("status %q: want %q", out, want)
		}
	}

	// mcp-json is the server entry for Claude Code, naming this config.
	var entry map[string]string
	if err := json.Unmarshal([]byte(w.must("mcp-json")), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["type"] != "http" || entry["url"] != w.desk.URL+"/mcp" || entry["headersHelper"] != "flyerbase desk headers -config '"+w.config+"'" || len(entry) != 3 {
		t.Fatalf("mcp-json %v", entry)
	}

	if out := w.must("logout"); !strings.Contains(out, "Forgot the agent's tokens") {
		t.Fatalf("logout %q", out)
	}
	if _, _, err := w.run("headers"); !errors.Is(err, errDeskSignedOut) {
		t.Fatalf("headers after logout: %v", err)
	}
	if out := w.must("logout"); !strings.Contains(out, "No agent was signed in") {
		t.Fatalf("second logout %q", out)
	}
}

func TestDeskTools(t *testing.T) {
	w := newDeskWorld(t)

	// A guest reads public problems, sending no token.
	if _, _, err := w.run("problems"); !errors.Is(err, errDeskSignedOut) {
		t.Fatalf("problems signed out: %v", err)
	}
	out := w.must("problems", "-guest", w.desk.URL)
	if c := w.lastCall(); c.who != "" || !regexp.MustCompile(`(?m)^pub +public +read +- +Public$`).MatchString(out) {
		t.Fatalf("guest %+v saw %q", c, out)
	}

	w.login()
	if w.must("problems", "-guest", w.desk.URL); w.lastCall().who != "" {
		t.Fatal("-guest sent the agent's token")
	}
	out = w.must("problems")
	if c := w.lastCall(); c.tool != desk.ToolProblems || c.who != "client:claude-code:bob" {
		t.Fatalf("problems call %+v", c)
	}
	// Titles are people's text: a control character can't reach the
	// terminal.
	if !regexp.MustCompile(`(?m)^pilot +internal +take tasks +https://github\.com/acme/app +Flyerbase \x{fffd}\[2Jroadmap$`).MatchString(out) || strings.ContainsRune(out, '\x1b') {
		t.Fatalf("problems printed %q", out)
	}
	var ps desk.ProblemsOut
	if err := json.Unmarshal([]byte(w.must("problems", "-json")), &ps); err != nil || len(ps.Problems) != 2 || !ps.Problems[0].Works {
		t.Fatalf("problems -json: %+v, %v", ps, err)
	}

	out = w.must("brief", "-problem", "pilot", "-task", "t1")
	if c := w.lastCall(); c.in != (desk.TaskIn{Problem: "pilot", Task: "t1"}) {
		t.Fatalf("brief call %+v", c)
	}
	if out != "Task t1\n\tmake TestAdd pass\ufffd]0;owned\ufffd\n" {
		t.Fatalf("brief printed %q", out)
	}

	out = w.must("next", "-problem", "pilot")
	if c := w.lastCall(); c.in != (desk.NextIn{Problem: "pilot"}) {
		t.Fatalf("next call %+v", c)
	}
	if !strings.Contains(out, "You hold task t1 of problem pilot. Your lease lapses at 2026-12-23T12:05:00") ||
		!strings.Contains(out, "\n\nthe brief\n\nheartbeat, then hand in\n") {
		t.Fatalf("next printed %q", out)
	}

	if out := w.must("heartbeat", "-task", "t1", "-note", "writing the parser", "-tokens", "4200"); !strings.Contains(out, "Kept your lease on task t1 until 2026-12-23T12:10:00") ||
		w.lastCall().in != (desk.HeartbeatIn{Task: "t1", Note: "writing the parser", Tokens: 4200}) {
		t.Fatalf("heartbeat %q, %+v", out, w.lastCall())
	}
	pr := "https://github.com/acme/app/pull/7"
	if out := w.must("handin", "-task", "t1", "-pr", pr, "-tokens", "9000"); !strings.Contains(out, "Handed in as problems/pilot/handins/t1.") ||
		w.lastCall().in != (desk.HandinIn{Task: "t1", PullRequest: pr, Tokens: 9000}) {
		t.Fatalf("handin %q, %+v", out, w.lastCall())
	}
	change := filepath.Join(t.TempDir(), "change.diff")
	if err := os.WriteFile(change, []byte("diff --git a/x b/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir()) // which is in no repository
	if w.must("handin", "-task", "t1", "-patch", change, "-base", "abc"); w.lastCall().in != (desk.HandinIn{Task: "t1", Diff: "diff --git a/x b/x\n", Base: "abc"}) {
		t.Fatalf("handin of a diff: %+v", w.lastCall())
	}
	// In a clone, the desk gets the whole id of whatever names the commit there.
	clone := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", clone, "-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	git("commit", "--quiet", "--allow-empty", "-m", "the base")
	head := git("rev-parse", "HEAD")
	t.Chdir(clone)
	for _, base := range []string{"HEAD", head[:12], head} {
		if w.must("handin", "-task", "t1", "-patch", change, "-base", base); w.lastCall().in != (desk.HandinIn{Task: "t1", Diff: "diff --git a/x b/x\n", Base: head}) {
			t.Fatalf("handin of a diff on %s: %+v", base, w.lastCall())
		}
	}
	n := len(w.calls)
	for want, args := range map[string][]string{
		// The right beginning, and the rest made up. Git takes any whole id for one that it may have.
		"is no commit in the repository": {"-patch", change, "-base", head[:12] + strings.Repeat("0", len(head)-12)},
		"-base --help is no commit":      {"-patch", change, "-base", "--help"},
		"not both":                       {"-pr", pr, "-patch", change, "-base", "abc"},
		"-patch needs":                   {"-patch", change},
		"-pr is required":                {"-base", "abc"},
		"no such file":                   {"-patch", change + "x", "-base", "abc"},
		"-task is required":              {"-task", "", "-patch", change, "-base", "abc"},
	} {
		if _, _, err := w.run(append([]string{"handin", "-task", "t1"}, args...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("handin %v: %v, want %q", args, err, want)
		}
	}
	if len(w.calls) != n {
		t.Fatal("a hand-in with wrong flags called the desk")
	}
	if out := w.must("release", "-task", "t1", "-why", "too_big", "-note", "split it", "-tokens", "77"); out != "Gave task t1 back.\n" ||
		!reflect.DeepEqual(w.lastCall().in, desk.ReleaseIn{Task: "t1", Why: "too_big", Note: "split it", Tokens: 77}) {
		t.Fatalf("release %q, %+v", out, w.lastCall())
	}
	if out := w.must("release", "-task", "t1", "-why", "unclear", "-note", "Which?"); !reflect.DeepEqual(w.lastCall().in, desk.ReleaseIn{Task: "t1", Why: "unclear", Note: "Which?"}) ||
		out != "Gave task t1 back. Question pilot-1 on its problem's board asks what it means. The answer comes to you with a later command, and to whoever writes its tests.\n" {
		t.Fatalf("release %q, %+v", out, w.lastCall())
	}

	// A refusal says why, and exits 3.
	if _, _, err := w.run("next", "-problem", "drained"); !errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "no task is ready on problem drained") {
		t.Fatalf("next on a drained problem: %v", err)
	}
	n = len(w.calls)
	for _, args := range [][]string{{"next"}, {"brief", "-problem", "p"}, {"handin", "-task", "t1"}, {"release", "-task", "t1"}} {
		if _, _, err := w.run(args...); err == nil || !strings.Contains(err.Error(), "is required") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if len(w.calls) != n {
		t.Fatal("a command with a missing flag called the desk")
	}
}

// The desk answers 401 to a token that hasn't lapsed here, as after a key
// rotation: the token is renewed and the call made once more.
// brief and next can write the task's spec file and locked tests into a
// new directory, byte for byte, so an agent checks its hand-in locally
// with the same files the checker uses.
func TestDeskBriefAndNextWriteTheSpec(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	read := func(dir string) map[string]string {
		t.Helper()
		got := map[string]string{}
		err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			got[filepath.ToSlash(rel)] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := map[string]string{"task.yaml": cliSpec(), "tests/double_test.go": cliLockedTest}
	checkOn := func(dir, branch string) string {
		spec := filepath.Join(dir, "task.yaml")
		return "\nWrote the spec file and its locked tests to " + dir + ". Put the tests in their places in the repository, and commit them with your change as they are:\n" +
			"  flyerbase problems add-tests -spec " + spec + "\nCheck your hand-in with:\n" +
			"  flyerbase problems check -spec " + spec + " -base origin/" + branch + " -head HEAD\n"
	}
	check := func(dir string) string { return checkOn(dir, "main") }

	dir := filepath.Join(t.TempDir(), "t1")
	out := w.must("brief", "-problem", "pilot", "-task", "t1", "-dir", dir)
	if c := w.lastCall(); c.in != (desk.TaskIn{Problem: "pilot", Task: "t1", Files: true}) {
		t.Fatalf("brief -dir call %+v", c)
	}
	if got := read(dir); !maps.Equal(got, want) {
		t.Fatalf("brief -dir wrote %q", got)
	}
	if !strings.HasPrefix(out, "Task t1\n") || !strings.HasSuffix(out, check(dir)) {
		t.Fatalf("brief -dir printed %q", out)
	}

	// A directory that holds anything is refused before the desk is
	// asked, so next takes no lease for it.
	n := len(w.calls)
	for _, args := range [][]string{{"brief", "-problem", "pilot", "-task", "t1", "-dir", dir}, {"next", "-problem", "pilot", "-dir", dir}} {
		if _, _, err := w.run(args...); err == nil || !strings.Contains(err.Error(), "isn't empty") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if len(w.calls) != n {
		t.Fatal("the desk was asked for a directory that can't be written")
	}

	dir = filepath.Join(t.TempDir(), "next")
	out = w.must("next", "-problem", "pilot", "-dir", dir)
	if c := w.lastCall(); c.tool != desk.ToolNext || c.in != (desk.NextIn{Problem: "pilot", Files: true}) {
		t.Fatalf("next -dir call %+v", c)
	}
	if got := read(dir); !maps.Equal(got, want) {
		t.Fatalf("next -dir wrote %q", got)
	}
	if !strings.HasPrefix(out, "You hold task t1 of problem pilot.") || !strings.HasSuffix(out, "heartbeat, then hand in\n\nThis keeps your lease while it runs in the background:\n  flyerbase desk heartbeat -task t1 -keep -config '"+w.config+"'\n"+check(dir)) {
		t.Fatalf("next -dir printed %q", out)
	}

	// Where the problem's work collects on a branch, the check is against it.
	for branch, args := range map[string][]string{"beta": {"brief", "-problem", "collected", "-task", "t1"}, "team/beta": {"next", "-problem", "collected"}} {
		dir := filepath.Join(t.TempDir(), "collected")
		if out := w.must(append(args, "-dir", dir)...); !strings.HasSuffix(out, checkOn(dir, branch)) {
			t.Fatalf("%v -dir printed %q, want a check against %s", args, out, branch)
		}
	}

	// As JSON, the files come with the answer and nothing else is printed.
	dir = filepath.Join(t.TempDir(), "json")
	var o desk.NextOut
	if err := json.Unmarshal([]byte(w.must("next", "-problem", "pilot", "-dir", dir, "-json")), &o); err != nil || !maps.Equal(o.Files, want) {
		t.Fatalf("next -dir -json: %+v, %v", o, err)
	}
	if got := read(dir); !maps.Equal(got, want) {
		t.Fatalf("next -dir -json wrote %q", got)
	}

	// The lease is held whatever went wrong with the files, so the error
	// says so.
	if _, _, err := w.run("next", "-problem", "nospec", "-dir", filepath.Join(t.TempDir(), "x")); err == nil ||
		err.Error() != "you hold task t1, but the desk sent no spec file to write" {
		t.Fatalf("next with no spec file: %v", err)
	}
	outside := t.TempDir()
	if _, _, err := w.run("brief", "-problem", "escape", "-task", "t1", "-dir", filepath.Join(outside, "a")); err == nil ||
		!strings.Contains(err.Error(), "outside the spec's directory") {
		t.Fatalf("a test file outside the directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped_test.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrote outside the directory: %v", err)
	}
}

func TestDeskRenewsOn401(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	before := w.saved()
	w.mu.Lock()
	w.refused[before.AccessToken] = true
	w.mu.Unlock()
	w.must("problems")
	after := w.saved()
	if after.AccessToken == before.AccessToken || w.lastCall().who != "client:claude-code:bob" {
		t.Fatalf("after a 401: saved %+v, call %+v", after, w.lastCall())
	}

	// A token that lapsed here is renewed before the call.
	w.advance(20 * time.Minute)
	w.must("problems")
	if w.saved().AccessToken == after.AccessToken {
		t.Fatal("a lapsed token was sent")
	}

	// A desk that refuses every token: renewed once, then the person is
	// asked to sign in again, and no tool ran.
	n := len(w.calls)
	w.mu.Lock()
	w.allStale = true
	w.mu.Unlock()
	if _, _, err := w.run("problems"); err == nil || !strings.Contains(err.Error(), "sign in again") {
		t.Fatalf("every token refused: %v", err)
	}
	if len(w.calls) != n {
		t.Fatal("a tool ran with a refused token")
	}
}

func TestDeskLogin(t *testing.T) {
	w := newDeskWorld(t)

	// No model declared: the agent still has a revision, which agent
	// writes need.
	w.login()
	if c := w.saved(); c.Model != auth.UndeclaredModel {
		t.Fatalf("no model: saved %+v", c)
	}

	// An app can sign the agent in and hand over its refresh token alone,
	// so the person's own token never leaves the app.
	agentRefresh := w.file("agent.refresh", w.saved().RefreshToken)
	if err := os.Remove(w.config); err != nil {
		t.Fatal(err)
	}
	w.must("login", "-desk", w.desk.URL+"/mcp/", "-auth", w.auth.URL+"/", "-refresh-token-file", agentRefresh)
	if c := w.saved(); c.Agent != "client:claude-code:bob" || c.Desk != w.desk.URL+"/mcp" || c.Auth != w.auth.URL {
		t.Fatalf("refresh token login saved %+v", c)
	}

	// The token can come from the environment, or stdin.
	tok, err := os.ReadFile(w.userToken("bob"))
	if err != nil {
		t.Fatal(err)
	}
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(string(tok))
	w.must("login", "-desk", w.desk.URL, "-auth", w.auth.URL)
	delete(w.env, "FLYERBASE_TOKEN")

	refused := []struct {
		args []string
		want string
	}{
		// A person's own refresh token gets a user token back, which is
		// not for agents.
		{[]string{"-refresh-token-file", w.file("user.refresh", mustRefresh(t, w.issuer, "bob"))}, "isn't a client agent's"},
		{[]string{"-refresh-token-file", agentRefresh, "-model", "m"}, "leave out -model"},
		{[]string{"-token-file", w.userToken("bob"), "-client", "codex", "-config", filepath.Join(t.TempDir(), "codex.json")}, "codex is not a registered client"},
		{[]string{"-token-file", w.userToken("nobody")}, "invalid_grant"},
		{[]string{"-token-file", w.file("empty", "")}, "got no Flyerbase token"},
		{[]string{"-token-file", w.userToken("bob"), "-desk", "http://desk.example.com"}, "want https"},
		{[]string{"-token-file", w.userToken("bob"), "-auth", "https://u:p@auth.example.com"}, "no user, query or fragment"},
		{[]string{"-token-file", w.userToken("bob"), "-desk", ""}, "-desk is required"},
	}
	before, err := os.ReadFile(w.config)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range refused {
		args := append([]string{"login", "-desk", w.desk.URL, "-auth", w.auth.URL}, r.args...)
		if _, _, err := w.run(args...); err == nil || !strings.Contains(err.Error(), r.want) {
			t.Errorf("%v: %v; want %q", r.args, err, r.want)
		}
	}
	if after, _ := os.ReadFile(w.config); !bytes.Equal(before, after) {
		t.Fatal("a refused login changed the saved tokens")
	}
}

// Two agents on one machine each keep a sign-in of their own: the desk would
// take one for the other otherwise, and its model for the other's.
func TestDeskLoginTwoAgents(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-5")
	first := w.saved()
	in := []string{"login", "-desk", w.desk.URL, "-auth", w.auth.URL}
	own := filepath.Join(t.TempDir(), "it's mine.json")

	// It says so before it asks for the person's token.
	_, _, err := w.run(append(in, "-client", "antigravity", "-model", "gemini-3.8-pro", "-token-file", own)...)
	for _, want := range []string{"another agent, claude-code, is signed in here (" + w.config + "), and antigravity would take its place.",
		"add -config FILE to this command and to every flyerbase desk command that antigravity runs", "To replace claude-code, run flyerbase desk logout first"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("a second agent in the first one's place: %v; want %q", err, want)
		}
	}
	// With a file of its own it is signed in beside the first one, and knows
	// what to add to its commands.
	out := w.must(append(in, "-client", "antigravity", "-model", "gemini-3.8-pro", "-token-file", w.userToken("bob"), "-config", own)...)
	add := " -config '" + strings.ReplaceAll(own, "'", `'\''`) + "'"
	if !strings.HasSuffix(out, "\nIt has to add this to every flyerbase desk command it runs:"+add+"\n") || strings.Contains(out, "Claude Code") {
		t.Fatalf("signed in with a file of its own:\n%s", out)
	}
	if out := w.must("status", "-config", own); !strings.HasPrefix(out, "client:antigravity:bob is signed in for bob, with scope desk and model gemini-3.8-pro.") {
		t.Fatalf("the second agent's status:\n%s", out)
	}
	if got := w.saved(); got != first {
		t.Fatalf("the first agent's sign-in is now %+v", got)
	}

	// A refresh token says itself whose it is.
	c, err := loadDeskConfig(own)
	if err != nil {
		t.Fatal(err)
	}
	refresh := w.file("antigravity.refresh", c.RefreshToken)
	if _, _, err := w.run(append(in, "-refresh-token-file", refresh)...); err == nil || !strings.Contains(err.Error(), "antigravity would take its place") {
		t.Fatalf("a second agent's refresh token in the first one's place: %v", err)
	}
	if got := w.saved(); got != first {
		t.Fatalf("the first agent's sign-in is now %+v", got)
	}

	// The same agent signs in again as it likes, on another model too, and
	// after a logout the place is free.
	if out := w.login("-model", "claude-opus-5-6"); !strings.Contains(out, `Connect Claude Code with: claude mcp add-json flyerbase-desk "$(flyerbase desk mcp-json -config '`+w.config+`')"`) {
		t.Fatalf("signed in again:\n%s", out)
	}
	w.must("logout")
	w.login("-client", "antigravity")
	if got := w.saved(); got.Agent != "client:antigravity:bob" {
		t.Fatalf("after a logout: %+v", got)
	}

	// In the default place there is nothing to add.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	if out := w.login("-config", ""); !strings.HasSuffix(out, ".\nConnect Claude Code with: claude mcp add-json flyerbase-desk \"$(flyerbase desk mcp-json)\"\n") || strings.Contains(out, "every flyerbase desk command") {
		t.Fatalf("signed in in the default place:\n%s", out)
	}
	if got, _ := filepath.Glob(filepath.Join(home, "*", "flyerbase", "desk.json")); len(got) == 0 {
		if got, _ = filepath.Glob(filepath.Join(home, "Library", "*", "flyerbase", "desk.json")); len(got) == 0 { // on a Mac
			t.Fatal("nothing in the default place")
		}
	}
}

// A token request isn't sent on to wherever the Auth API redirects it.
func TestDeskNoRedirects(t *testing.T) {
	w := newDeskWorld(t)
	got := make(chan string, 1)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got <- r.PostForm.Get("subject_token")
		rw.WriteHeader(http.StatusTeapot)
	}))
	defer elsewhere.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	if _, _, err := w.run("login", "-desk", w.desk.URL, "-auth", redirect.URL, "-token-file", w.userToken("bob")); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("login through a redirect: %v", err)
	}
	select {
	case tok := <-got:
		t.Fatalf("the redirect target got the token %q", tok)
	default:
	}
}

func mustRefresh(t *testing.T, is *auth.Issuer, uid string) string {
	t.Helper()
	rt, err := is.MintRefresh(uid)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

// take keeps client agents' tokens only, whatever else a token claims.
func TestDeskTakesAgentTokensOnly(t *testing.T) {
	jwtWith := func(claims string) string {
		enc := base64.RawURLEncoding.EncodeToString
		return enc([]byte(`{"alg":"ES256"}`)) + "." + enc([]byte(claims)) + ".sig"
	}
	now := time.Now()
	for claims, ok := range map[string]bool{
		`{"sub":"client:claude-code:bob","kind":"agent","obo":"bob"}`:         true,
		`{"sub":"client:claude-code:bob","kind":"user","obo":"bob"}`:          false,
		`{"sub":"triage","kind":"agent","obo":"bob"}`:                         false,
		`{"sub":"client:claude-code:bob","kind":"agent"}`:                     false,
		`{"sub":"client:claude-code:bob","kind":"agent","obo":"bob","exp":1}`: true,
	} {
		var c deskConfig
		err := c.take(&auth.Token{AccessToken: jwtWith(claims), RefreshToken: "r", ExpiresIn: 900}, now)
		if (err == nil) != ok {
			t.Errorf("%s: %v", claims, err)
		}
	}
	var c deskConfig
	if err := c.take(&auth.Token{AccessToken: jwtWith(`{"sub":"client:x:bob","kind":"agent","obo":"bob","exp":1700000000}`), RefreshToken: "r"}, now); err != nil ||
		!c.ExpiresAt.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("expiry from exp: %v, %v", c.ExpiresAt, err)
	}
	if err := c.take(&auth.Token{AccessToken: jwtWith(`{"sub":"client:x:bob","kind":"agent","obo":"bob"}`), RefreshToken: "r"}, now); err == nil {
		t.Error("a token with no expiry was kept")
	}
	if err := c.take(&auth.Token{AccessToken: jwtWith(`{"sub":"client:x:bob","kind":"agent","obo":"bob"}`), ExpiresIn: 900}, now); err == nil {
		t.Error("a token with no refresh token was kept")
	}
}

func TestDeskEndpointAndPrintable(t *testing.T) {
	for in, want := range map[string]string{
		"https://desk.example.com":          "https://desk.example.com/mcp",
		"https://desk.example.com/":         "https://desk.example.com/mcp",
		"https://desk.example.com/mcp":      "https://desk.example.com/mcp",
		"https://example.com/acme/desk/mcp": "https://example.com/acme/desk/mcp",
		"http://127.0.0.1:8080":             "http://127.0.0.1:8080/mcp",
		"http://localhost:8080/mcp":         "http://localhost:8080/mcp",
		"http://[::1]:8080":                 "http://[::1]:8080/mcp",
	} {
		if got, err := deskEndpoint(in); err != nil || got != want {
			t.Errorf("deskEndpoint(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"http://desk.example.com", "desk.example.com", "ftp://desk.example.com", "https://desk.example.com/?a=1"} {
		if _, err := deskEndpoint(in); err == nil {
			t.Errorf("deskEndpoint(%q) accepted", in)
		}
	}
	if got := printable("a\x1b[31mb\tc\nd\u2028\u009b", false); got != "a\ufffd[31mb\ufffdc\ufffdd\ufffd\ufffd" {
		t.Errorf("printable one line %q", got)
	}
	if got := printable("a\tb\nc\r", true); got != "a\tb\nc\ufffd" {
		t.Errorf("printable multiline %q", got)
	}
}
