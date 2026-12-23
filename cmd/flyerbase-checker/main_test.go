package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/sandbox"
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
		{append(base, "extra"), "unexpected arguments"},
	} {
		if _, err := parse(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	c, err := parse(append([]string{"-problems", "p1, p2", "-protect", "problems/**", "-protect", ".github/**"}, base[2:]...))
	if err != nil || len(c.problems) != 2 || c.problems[1] != "p2" || len(c.protect) != 2 || c.repo.Branch != "main" ||
		c.poll != 30*time.Second || c.retry != time.Minute || c.dataURL != "http://flyerbase-data:8080" || c.repo.Dir == "" {
		t.Fatalf("defaults %+v, %v", c, err)
	}
	w := worker(c, checker.Local{})
	if w.Repo.URL != "https://github.com/acme/calc" || len(w.Problems) != 2 || len(w.Protected) != 2 || w.Retry != time.Minute ||
		w.Specs == nil {
		t.Fatalf("worker %+v", w)
	}
	if w := worker(c, &checker.Sandbox{}); w.Specs == nil {
		t.Fatal("the sandbox runner writes no cards")
	}
	if w := worker(c, handinsOnly{}); w.Specs != nil {
		t.Fatalf("a runner that runs no spec checks writes cards: %+v", w.Specs)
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

func TestHandler(t *testing.T) {
	srv := httptest.NewServer(handler())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("healthz %v, %v", res, err)
	}
	_ = res.Body.Close()
}

// handinsOnly runs hand-ins' checks and no spec checks.
type handinsOnly struct{ checker.Runner }

// -once checks the hand-ins and writes the cards that are waiting, and
// exits; a Data API it can't read is an error.
func TestRunOnce(t *testing.T) {
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/query" && r.Header.Get(caller.PayloadHeader) != "" {
			_, _ = w.Write([]byte(`{"documents":[]}`))
			return
		}
		http.Error(w, `{"error":"no"}`, http.StatusForbidden)
	}))
	t.Cleanup(data.Close)
	var out strings.Builder
	if err := run(append([]string{"-once", "-data", data.URL, "-mirror", t.TempDir()}, base...), &out); err != nil || out.String() != "recorded 0 verdicts, wrote 0 cards\n" {
		t.Fatalf("%q, %v", out.String(), err)
	}
	if err := run(append([]string{"-once", "-data", data.URL + "/nope", "-mirror", t.TempDir()}, base...), &out); err == nil {
		t.Fatal("a Data API that refuses, no error")
	}
	// Either half failing is an error: the hand-ins are read and the specs
	// waiting for cards aren't, or the other way round.
	for _, refused := range []string{"tasks", "handins"} {
		data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var q dataapi.QueryRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Query.Collection == refused {
				http.Error(w, `{"error":"no"}`, http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"documents":[]}`))
		}))
		t.Cleanup(data.Close)
		out.Reset()
		if err := run(append([]string{"-once", "-data", data.URL, "-mirror", t.TempDir()}, base...), &out); err == nil ||
			out.String() != "recorded 0 verdicts, wrote 0 cards\n" {
			t.Fatalf("a Data API that refuses the %s: %q, %v", refused, out.String(), err)
		}
	}
}

func TestSandboxRunner(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:6443"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600); err != nil {
		t.Fatal(err)
	}
	args := slices.Concat(base[:4], []string{"-trust-payload-header", "-runner", "sandbox", "-sandbox-warm-pool", "checks", "-kubeconfig", kubeconfig})
	c, err := parse(append(args, "-sandbox-namespace", "sandboxes", "-sandbox-port", "9000", "-sandbox-ready-timeout", "30s"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := runnerOf(c)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := r.(*checker.Sandbox)
	if !ok {
		t.Fatalf("runner %T", r)
	}
	if p, ok := s.Pods.(*sandbox.Claims); !ok || p.Namespace != "sandboxes" || p.WarmPool != "checks" || p.Port != 9000 ||
		p.ReadyTimeout != 30*time.Second || p.Client == nil {
		t.Fatalf("pods %+v", s.Pods)
	}
	// Outside a pod, the namespace has to be named.
	if c, err = parse(args); err != nil {
		t.Fatal(err)
	}
	if _, err := runnerOf(c); err == nil || !strings.Contains(err.Error(), "-sandbox-namespace") {
		t.Errorf("no namespace: %v", err)
	}
	// And so does the cluster.
	c.sandbox.kubecfg = ""
	if _, err := runnerOf(c); err == nil || !strings.Contains(err.Error(), "kubernetes config") {
		t.Errorf("no cluster: %v", err)
	}
	// The local runner is the local runner.
	if c, err = parse(base); err != nil {
		t.Fatal(err)
	}
	if r, err := runnerOf(c); err != nil {
		t.Fatal(err)
	} else if _, ok := r.(checker.Local); !ok {
		t.Errorf("local runner %T", r)
	}
}
