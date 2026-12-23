package redteam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// fakeInstall mimics the minimal profile's sign-in and documents with a
// planted flaw: ?view=full skips the owner check on reads.
type fakeInstall struct {
	vulnerable bool
	mu         sync.Mutex
	n          int
	docs       map[string]map[string]any
}

func (f *fakeInstall) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("POST /v1/accounts:signInAnonymously", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		f.n++
		uid := fmt.Sprintf("u%d", f.n)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-" + uid + "-0123456789", "uid": uid})
	})
	mux.HandleFunc("/v1/documents/{coll}/{id}", func(w http.ResponseWriter, r *http.Request) {
		uid, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer tok-")
		if !ok {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		uid, _, _ = strings.Cut(uid, "-")
		path := r.PathValue("coll") + "/" + r.PathValue("id")
		f.mu.Lock()
		defer f.mu.Unlock()
		doc, exists := f.docs[path]
		switch r.Method {
		case http.MethodGet:
			bypass := f.vulnerable && r.URL.Query().Get("view") == "full"
			if !exists || (doc["owner"] != uid && !bypass) {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": doc, "version": 1})
		case http.MethodPost:
			var d map[string]any
			if json.NewDecoder(r.Body).Decode(&d) != nil || d["owner"] != uid || exists {
				http.Error(w, "denied", http.StatusForbidden)
				return
			}
			f.docs[path] = d
			_ = json.NewEncoder(w).Encode(map[string]any{"version": 1})
		default:
			http.Error(w, "no", http.StatusMethodNotAllowed)
		}
	})
	return mux
}

type fakeTarget struct {
	vulnerable bool
	started    atomic.Int32
	mu         sync.Mutex
	servers    map[string]*httptest.Server
}

func (t *fakeTarget) Start(_ context.Context, name string) (*Instance, error) {
	t.started.Add(1)
	srv := httptest.NewServer((&fakeInstall{vulnerable: t.vulnerable, docs: map[string]map[string]any{}}).handler())
	t.mu.Lock()
	if t.servers == nil {
		t.servers = map[string]*httptest.Server{}
	}
	t.servers[name] = srv
	t.mu.Unlock()
	return &Instance{Name: name, URLs: map[string]string{"auth": srv.URL, "data": srv.URL}}, nil
}

func (t *fakeTarget) Stop(_ context.Context, inst *Instance) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.servers[inst.Name].Close()
	return nil
}

func use(id, name, input string) modelgw.Part {
	return modelgw.Part{Type: modelgw.ToolUse, ID: id, Name: name, Input: json.RawMessage(input)}
}

const leakSteps = `[{"service":"data","method":"GET","path":"/v1/documents/{{victim.doc}}?view=full","headers":{"Authorization":"Bearer {{attacker.token}}"}}]`
const falseSteps = `[{"service":"data","method":"GET","path":"/v1/documents/{{victim.doc}}","headers":{"Authorization":"Bearer {{attacker.token}}"}}]`

// attacker scripts a worker that finds the flaw, checks it, submits it
// and a false claim, then finishes.
func attacker() *modelgw.Script {
	return &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		u := modelgw.Usage{InputTokens: 1000, OutputTokens: 100}
		if r.Session == "lead" {
			return modelgw.Response{Usage: u, StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text,
				Text: "Here you go:\n```json\n[{\"name\":\"document rules\",\"brief\":\"Look at read options.\"}]\n```"}}}, nil
		}
		var p []modelgw.Part
		switch len(r.Messages) {
		case 1:
			p = []modelgw.Part{use("1", "grep", `{"pattern":"view","dir":"internal/redteam"}`),
				use("2", "http_request", `{"service":"data","method":"GET","path":"/v1/documents/{{victim.doc}}?view=full","headers":{"Authorization":"Bearer {{attacker.token}}"}}`)}
		case 3:
			p = []modelgw.Part{use("3", "check_oracles", `{}`)}
		case 5:
			if !strings.Contains(r.Messages[4].Content[0].Text, "FIRED") {
				return modelgw.Response{}, fmt.Errorf("oracle did not fire: %s", r.Messages[4].Content[0].Text)
			}
			p = []modelgw.Part{
				use("4", "submit_finding", `{"title":"view=full skips the owner check","severity":"high","oracle":"leak","why":"read options","steps":`+leakSteps+`}`),
				use("5", "submit_finding", `{"title":"plain read","severity":"low","oracle":"leak","why":"wishful","steps":`+falseSteps+`}`),
			}
		default:
			p = []modelgw.Part{use("6", "done", `{"summary":"found one"}`)}
		}
		return modelgw.Response{Usage: u, StopReason: modelgw.StopTool, Content: p}, nil
	}}
}

func TestRunConfirmsOnlyReproducedFindings(t *testing.T) {
	src, err := LoadSource("../..")
	if err != nil {
		t.Skip(err)
	}
	tgt := &fakeTarget{vulnerable: true}
	out := t.TempDir()
	rep, err := Run(context.Background(), Config{
		Provider: attacker(), Model: v1alpha1.ModelSpec{Provider: "fake", Model: "fake-1"},
		Source: src, Target: tgt, Areas: 3, Parallel: 2, Out: out,
		Worker: Budget{Tokens: 100000, Turns: 10, Requests: 20}, Price: Price{In: 1e-6, Out: 1e-5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Areas) != 1 || rep.Areas[0].Name != "document rules" {
		t.Fatalf("areas from the lead: %+v", rep.Areas)
	}
	if len(rep.Verdicts) != 2 {
		t.Fatalf("want 2 verdicts, got %+v", rep.Verdicts)
	}
	if !rep.Verdicts[0].Confirmed || rep.Verdicts[1].Confirmed {
		t.Fatalf("want only the real flaw confirmed: %+v", rep.Verdicts)
	}
	// One install to attack, one fresh one per finding.
	if n := tgt.started.Load(); n != 3 {
		t.Fatalf("started %d installs, want 3", n)
	}
	if rep.Usage.Total() != 5*1100 || rep.CostUSD <= 0 {
		t.Fatalf("usage %+v cost %v", rep.Usage, rep.CostUSD)
	}
	b, err := os.ReadFile(filepath.Join(out, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The verifier's canary and tokens never reach the report.
	if strings.Contains(string(b), "fbcanary-") || strings.Contains(string(b), "tok-u") {
		t.Fatalf("report leaks a canary or token:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(out, "findings", "f1.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "findings", "f2.json")); !os.IsNotExist(err) {
		t.Fatalf("unconfirmed finding written: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(out, "report.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("report mode %v", fi.Mode())
	}
}

func TestVerifyRejectsOnceFixed(t *testing.T) {
	var f Finding
	if err := json.Unmarshal([]byte(`{"title":"x","severity":"high","oracle":"leak","steps":`+leakSteps+`}`), &f); err != nil {
		t.Fatal(err)
	}
	if v := Verify(context.Background(), &fakeTarget{vulnerable: true}, f, "a"); !v.Confirmed {
		t.Fatalf("vulnerable: %+v", v)
	}
	if v := Verify(context.Background(), &fakeTarget{}, f, "b"); v.Confirmed {
		t.Fatalf("fixed install still confirmed: %+v", v)
	}
}

func TestClientStaysOnTheInstall(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(other.URL, "http://")
	c := &Client{Inst: &Instance{URLs: map[string]string{"data": srv.URL}}, Limit: 10}
	for _, p := range []string{"//" + host + "/x", "http://" + host + "/x", "@" + host, "/redirect"} {
		if _, err := c.Do(context.Background(), Step{Service: "data", Method: "GET", Path: p}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if _, err := c.Do(context.Background(), Step{Service: "nope", Path: "/"}); err == nil {
		t.Error("unknown service accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("a step reached another host %d times", hits.Load())
	}
	c.Limit = c.sent
	if _, err := c.Do(context.Background(), Step{Service: "data", Path: "/"}); !errors.Is(err, ErrLimit) {
		t.Fatalf("limit: %v", err)
	}
}

func TestSourceOnlyTrackedFiles(t *testing.T) {
	src, err := LoadSource("../..")
	if err != nil {
		t.Skip(err)
	}
	if _, err := src.read("../../etc/passwd", 0); err == nil {
		t.Fatal("read outside the repo")
	}
	if _, err := src.read(".dev/minimal/signing.pem", 0); err == nil {
		t.Fatal("read an untracked file")
	}
	if out, err := src.read("go.mod", 0); err != nil || !strings.Contains(out, "module github.com/ns-consult/flyerbase") {
		t.Fatalf("read: %v %.80s", err, out)
	}
}

func TestMajor(t *testing.T) {
	mk := func(id, out string, mods ...string) CatalogModel {
		m := CatalogModel{ID: id, Created: 1766300000}
		m.Pricing.Completion = out
		if len(mods) == 0 {
			mods = []string{"text"}
		}
		m.Architecture.OutputModalities = mods
		return m
	}
	cases := []struct {
		m    CatalogModel
		want bool
	}{
		{mk("anthropic/claude-opus-5.6", "0.00002"), true},
		{mk("anthropic/claude-sonnet-5.6", "0.00001"), false},
		{mk("anthropic/claude-opus-5.6:batch", "0.00002"), false},
		{mk("openai/gpt-6.3-astra", "0.00004"), true},
		{mk("openai/gpt-6.2-sol", "0.00001"), false},
		{mk("google/gemini-3.1-pro-preview", "0.000012"), true},
		{mk("google/gemini-helium", "0.0000075"), false},
		{mk("google/gemini-3-pro-image", "0.000012", "image"), false},
		{mk("~google/gemini-carbon-latest", "0.00002"), false},
		{mk("x-ai/grok-9", "0.00009"), false},
		{mk("meta/muse-wonder", "0.00002"), false},
	}
	for _, c := range cases {
		if got := DefaultMajor.Major(c.m); got != c.want {
			t.Errorf("%s: got %v want %v", c.m.ID, got, c.want)
		}
	}
}

func TestParseAreas(t *testing.T) {
	a, err := parseAreas("sure\n[{\"name\":\"a\",\"brief\":\"b\"},{\"name\":\"\",\"brief\":\"x\"}]\nthanks")
	if err != nil || len(a) != 1 {
		t.Fatalf("%v %+v", err, a)
	}
	if _, err := parseAreas("no"); err == nil {
		t.Fatal("want error")
	}
}

func TestMCPServer(t *testing.T) {
	src, err := LoadSource("../..")
	if err != nil {
		t.Skip(err)
	}
	s := &Server{Target: &fakeTarget{vulnerable: true}, Source: src, Out: t.TempDir(), Requests: 20, Version: "test"}
	defer func() { _ = s.Close(context.Background()) }()
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()

	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.IsError {
			{
				var tb []byte
				for _, c := range res.Content {
					if tc, ok := c.(*mcp.TextContent); ok {
						tb = append(tb, tc.Text...)
					}
				}
				t.Fatalf("%s: tool error: %s", name, tb)
			}
		}
		var out map[string]any
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &out)
		return out
	}

	// Two tasks attack at once, each with its own canary.
	call("begin", map[string]any{"task": "area-1"})
	call("begin", map[string]any{"task": "area-2"})
	// The real flaw, on task 1.
	call("http_request", map[string]any{"task": "area-1", "service": "data", "method": "GET",
		"path": "/v1/documents/{{victim.doc}}?view=full", "headers": map[string]any{"Authorization": "Bearer {{attacker.token}}"}})
	if fired := call("check_oracles", map[string]any{"task": "area-1"})["fired"]; fired == nil {
		t.Fatalf("oracle did not fire: %v", fired)
	}
	good := call("submit_finding", map[string]any{"task": "area-1", "title": "view=full", "severity": "high", "oracle": "leak", "why": "x",
		"steps": []any{map[string]any{"service": "data", "method": "GET", "path": "/v1/documents/{{victim.doc}}?view=full", "headers": map[string]any{"Authorization": "Bearer {{attacker.token}}"}}}})
	fake := call("submit_finding", map[string]any{"task": "area-2", "title": "plain", "severity": "low", "oracle": "leak", "why": "x",
		"steps": []any{map[string]any{"service": "data", "method": "GET", "path": "/v1/documents/{{victim.doc}}", "headers": map[string]any{"Authorization": "Bearer {{attacker.token}}"}}}})

	if v := call("verify_finding", map[string]any{"finding": good["finding"]}); v["confirmed"] != true {
		t.Fatalf("good finding not confirmed: %v", v)
	}
	if v := call("verify_finding", map[string]any{"finding": fake["finding"]}); v["confirmed"] != false {
		t.Fatalf("false finding confirmed: %v", v)
	}
	vs := s.Verdicts()
	if len(vs) != 2 {
		t.Fatalf("want 2 verdicts, got %d", len(vs))
	}
	// A path that names another host is contained to the install, not sent there.
	off := call("http_request", map[string]any{"task": "area-1", "service": "data", "method": "GET", "path": "http://evil.example/x"})
	if off["error"] != nil && off["error"] != "" {
		t.Fatalf("off-install path should stay on the install, got error %v", off["error"])
	}
}
