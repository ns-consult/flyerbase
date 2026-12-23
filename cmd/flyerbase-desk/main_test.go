package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/desk"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "set -issuer"},
		{[]string{"-issuer", "https://auth.example"}, "set -auth"},
		{[]string{"-trust-payload-header", "-lease", "0s"}, "want a positive lease"},
		{[]string{"-trust-payload-header", "-lease", "3h"}, "no longer than the hold"},
		{[]string{"-trust-payload-header", "-sweep", "-1s"}, "negative"},
		{[]string{"-trust-payload-header", "extra"}, "unexpected arguments"},
	} {
		if _, err := parse(tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	c, err := parse([]string{"-issuer", "https://auth.example", "-auth", "http://flyerbase-auth:8080"})
	if err != nil || c.lease != desk.DefaultLease || c.maxHold != desk.DefaultMaxHold || c.sweep != time.Minute || c.dataURL != "http://flyerbase-data:8080" {
		t.Fatalf("defaults %+v, %v", c, err)
	}
}

// In local development the desk sends its own claims unsigned, with the
// desk role.
func TestDeskAuthDevelopment(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := deskAuth(config{trustHeader: true})(r); err != nil {
		t.Fatal(err)
	}
	b, _ := base64.RawURLEncoding.DecodeString(r.Header.Get(caller.PayloadHeader))
	var c caller.Claims
	if err := json.Unmarshal(b, &c); err != nil || c.Sub != "flyerbase-desk" || c.Kind != "workload" || len(c.Roles) != 1 || c.Roles[0] != "desk" {
		t.Fatalf("claims %s, %v", b, err)
	}
}

// Otherwise it exchanges its service account token for its workload token.
func TestDeskAuthExchange(t *testing.T) {
	sa := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(sa, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" || r.FormValue("grant_type") != auth.GrantTokenExchange || r.FormValue("subject_token") != "sa-jwt" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(auth.Token{AccessToken: "desk-token", ExpiresIn: 3600})
	}))
	t.Cleanup(authAPI.Close)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := deskAuth(config{authURL: authAPI.URL, saToken: sa})(r); err != nil {
		t.Fatal(err)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer desk-token" || r.Header.Get(caller.PayloadHeader) != "" {
		t.Fatalf("Authorization %q", got)
	}
	if err := deskAuth(config{authURL: authAPI.URL, saToken: filepath.Join(t.TempDir(), "missing")})(r); err == nil {
		t.Fatal("no service account token, no error")
	}
}

func TestHandler(t *testing.T) {
	c, err := parse([]string{"-trust-payload-header"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(handler(c, &desk.Desk{Data: desk.Client{URL: "http://127.0.0.1:1"}}))
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("healthz %v, %v", res, err)
	}
	_ = res.Body.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// A guest is offered the agents' tools: those that read a public
	// problem, those that take tasks or attack specs once signed in, and
	// not desk_confirm, which only a person signed in as themselves is
	// offered.
	got := map[string]bool{}
	for _, tl := range tools.Tools {
		got[tl.Name] = true
	}
	for name, want := range map[string]bool{desk.ToolProblems: true, desk.ToolBrief: true, desk.ToolNext: true, desk.ToolLocks: true,
		desk.ToolCard: true, desk.ToolReviewNext: true, desk.ToolAttack: true, desk.ToolStatus: true, desk.ToolConfirm: false} {
		if got[name] != want {
			t.Errorf("%s offered: %v, want %v (tools %v)", name, got[name], want, got)
		}
	}
}

// The sweep runs every interval until its context ends.
func TestSweep(t *testing.T) {
	var queries atomic.Int32
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/query" {
			queries.Add(1)
		}
		_, _ = w.Write([]byte(`{"documents":[]}`))
	}))
	t.Cleanup(data.Close)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { sweep(ctx, &desk.Desk{Data: desk.Client{URL: data.URL}}, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for queries.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("%d sweeps in 5s", queries.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}
