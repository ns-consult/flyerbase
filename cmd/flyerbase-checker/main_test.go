package main

import (
	"encoding/base64"
	"encoding/json"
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

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
)

var base = []string{"-problems", "p1", "-repository", "https://github.com/acme/calc", "-runner", "local", "-trust-payload-header"}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "set -problems"},
		{[]string{"-problems", " , "}, "set -problems"},
		{[]string{"-problems", "p1"}, "-repository"},
		{[]string{"-problems", "p1", "-repository", "http://github.com/acme/calc"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https://u:p@github.com/acme/calc"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc?x=1"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https:///acme/calc"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc#x"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https://github.com/%zz"}, "want the https address"},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc"}, `-runner ""`},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc", "-runner", "remote"}, `-runner "remote"`},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc", "-runner", "sandbox"}, "-sandbox-warm-pool"},
		{append(base[:4:4], "-runner", "sandbox", "-sandbox-warm-pool", "checks", "-sandbox-port", "0"), "-sandbox-port 0"},
		{append(base[:4:4], "-runner", "sandbox", "-sandbox-warm-pool", "checks", "-sandbox-port", "70000"), "-sandbox-port 70000"},
		{append(base[:4:4], "-runner", "sandbox", "-sandbox-warm-pool", "checks", "-sandbox-ready-timeout", "0s"), "positive wait"},
		{[]string{"-problems", "p1", "-repository", "https://github.com/acme/calc", "-runner", "local"}, "set -auth"},
		{append([]string{"-poll", "0s"}, base...), "must be positive"},
		{append([]string{"-retry", "-1s"}, base...), "must be positive"},
		{append([]string{"-grace", "-1s"}, base...), "-grace -1s can't be negative"},
		{append([]string{"-once", "-lease", "checker"}, base...), "leave out -lease"},
		{append(base, "extra"), "unexpected arguments"},
	} {
		if _, err := parse(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	c, err := parse(append([]string{"-problems", "p1, p2", "-protect", "problems/**", "-protect", ".github/**"}, base[2:]...))
	if err != nil || len(c.problems) != 2 || c.problems[1] != "p2" || len(c.protect) != 2 || c.checks.Repo.Branch != "main" ||
		c.poll != 30*time.Second || c.retry != time.Minute || c.dataURL != "http://flyerbase-data:8080" || c.checks.Repo.Dir == "" {
		t.Fatalf("defaults %+v, %v", c, err)
	}
	w := worker(c, checker.Local{})
	if w.Repo.URL != "https://github.com/acme/calc" || len(w.Problems) != 2 || len(w.Protected) != 2 || w.Retry != time.Minute ||
		w.Grace != 0 || w.Watch != 30*time.Second || w.Specs == nil {
		t.Fatalf("worker %+v", w)
	}
	c.grace = time.Hour
	if w := worker(c, checker.Local{}); w.Grace != time.Hour {
		t.Errorf("a worker with a grace of %s, want an hour", w.Grace)
	}
	if c, err := parse(append([]string{"-grace", "9s", "-lease", "checker"}, base...)); err != nil || c.grace != 9*time.Second || c.checks.Lease != "checker" {
		t.Errorf("-grace 9s is %s, and -lease %q, %v", c.grace, c.checks.Lease, err)
	}
	if w := worker(c, &checker.Sandbox{}); w.Specs == nil {
		t.Fatal("the sandbox runner writes no cards")
	}
	if w := worker(c, handinsOnly{}); w.Specs != nil {
		t.Fatalf("a runner that runs no spec checks writes cards: %+v", w.Specs)
	}
	// Two checks at the same time only where each has a pod of its own, and a card and a hand-in for every two pods.
	for _, tc := range []struct {
		where        string
		atOnce, each int
		want         bool
	}{{"sandbox", 5, 2, true}, {"sandbox", 4, 2, true}, {"sandbox", 2, 1, true}, {"sandbox", 1, 0, false}, {"local", 4, 2, false}} {
		c.checks.Where, c.checks.AtOnce = tc.where, tc.atOnce
		if w := worker(c, checker.Local{}); w.Beside != tc.want || w.CardsAtOnce != tc.each || w.HandinsAtOnce != tc.each {
			t.Errorf("-runner %s -sandbox-at-once %d checks beside each other: %t, with %d cards and %d hand-ins, want %t, with %d of each",
				tc.where, tc.atOnce, w.Beside, w.CardsAtOnce, w.HandinsAtOnce, tc.want, tc.each)
		}
	}
}

// In local development the checker sends its own claims unsigned, with
// the checker role.
func TestCheckerAuthDevelopment(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := checkerAuth(config{trustHeader: true})(r); err != nil {
		t.Fatal(err)
	}
	b, _ := base64.RawURLEncoding.DecodeString(r.Header.Get(caller.PayloadHeader))
	var c caller.Claims
	if err := json.Unmarshal(b, &c); err != nil || c.Sub != "flyerbase-checker" || c.Kind != "workload" || len(c.Roles) != 1 || c.Roles[0] != "checker" {
		t.Fatalf("claims %s, %v", b, err)
	}
}

// Otherwise it exchanges its service account token for its workload token.
func TestCheckerAuthExchange(t *testing.T) {
	sa := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(sa, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" || r.FormValue("grant_type") != auth.GrantTokenExchange || r.FormValue("subject_token") != "sa-jwt" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(auth.Token{AccessToken: "checker-token", ExpiresIn: 3600})
	}))
	t.Cleanup(authAPI.Close)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := checkerAuth(config{authURL: authAPI.URL, saToken: sa, trustHeader: true})(r); err != nil {
		t.Fatal(err)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer checker-token" || r.Header.Get(caller.PayloadHeader) != "" {
		t.Fatalf("Authorization %q", got)
	}
	if err := checkerAuth(config{authURL: authAPI.URL, saToken: filepath.Join(t.TempDir(), "missing")})(r); err == nil {
		t.Fatal("no service account token, no error")
	}
}

// handinsOnly runs hand-ins' checks and no spec checks.
type handinsOnly struct{ checker.Runner }

// -once checks the hand-ins, writes the cards that are waiting, marks the
// tasks whose work has merged, takes back the ones whose work was reverted,
// and exits; a Data API it can't read is an error.
func TestRunOnce(t *testing.T) {
	// empty is a Data API with nothing in it, not even the problem, that refuses
	// what is about one thing.
	empty := func(refused string) string {
		data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var q dataapi.QueryRequest
			switch {
			case r.Header.Get(caller.PayloadHeader) == "" || strings.Contains(r.URL.Path, "/"+refused+"/"):
				http.Error(w, `{"error":"no"}`, http.StatusForbidden)
			case r.URL.Path != "/v1/query":
				http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			case json.NewDecoder(r.Body).Decode(&q) != nil || q.Collection == refused ||
				slices.ContainsFunc(q.Where, func(f query.Filter) bool { return f.Field == refused }):
				http.Error(w, `{"error":"no"}`, http.StatusForbidden)
			default:
				_, _ = w.Write([]byte(`{"documents":[]}`))
			}
		}))
		t.Cleanup(data.Close)
		return data.URL
	}
	const nothing = "recorded 0 verdicts, wrote 0 cards, marked 0 tasks done, found reverted work on 0 tasks\n"
	var out strings.Builder
	if err := run(append([]string{"-once", "-data", empty("nothing"), "-mirror", t.TempDir()}, base...), &out); err != nil || out.String() != nothing {
		t.Fatalf("%q, %v", out.String(), err)
	}
	// Any part failing is an error: only the first reads verdicts, the second cards,
	// and the third the hand-ins that passed. All but the first read the problem.
	for _, refused := range []string{"verdicts", "cards", "verified", "problems"} {
		out.Reset()
		err := run(append([]string{"-once", "-data", empty(refused), "-mirror", t.TempDir()}, base...), &out)
		if err == nil || !strings.Contains(err.Error(), "403") || out.String() != nothing {
			t.Fatalf("a Data API that refuses the %s: %q, %v", refused, out.String(), err)
		}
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
	asked, once := make(chan struct{}), sync.Once{}
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(asked) })
		_, _ = w.Write([]byte(`{"documents":[]}`))
	}))
	t.Cleanup(data.Close)
	args := append([]string{"-data", data.URL, "-mirror", t.TempDir(), "-addr", "127.0.0.1:0", "-grace", "1m"}, base...)
	ended := make(chan error, 1)
	go func() { ended <- run(args, &strings.Builder{}) }()
	select {
	case <-asked:
	case err := <-ended:
		t.Fatalf("it ended by itself: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("it never looked for hand-ins")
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
	if err := run(append(args, "-addr", "not an address"), &strings.Builder{}); err == nil {
		t.Error("an address it can't listen on, no error")
	}
	// It takes turns only on a cluster.
	if err := run(append(args, "-lease", "checker", "-kubeconfig", filepath.Join(t.TempDir(), "missing")), &strings.Builder{}); err == nil ||
		!strings.Contains(err.Error(), "-lease checker") {
		t.Errorf("a lease with no cluster: %v", err)
	}
}
