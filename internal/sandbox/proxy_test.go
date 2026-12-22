package sandbox_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/mcpclient"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/sandbox"
	"github.com/ns-consult/flyerbase/internal/toolproxy"
)

type counting struct{ n atomic.Int32 }

func (c *counting) Run(context.Context, sandbox.Program) (sandbox.Result, error) {
	c.n.Add(1)
	return sandbox.Result{Stdout: "42\n"}, nil
}

// The whole path an agent's call takes: tool proxy, rules (the sample
// ruleset in docs/agents.md), broker, backend.
func TestRunCodeThroughToolProxy(t *testing.T) {
	const server = "http://flyerbase-sandbox:8080/mcp"
	backend := &counting{}
	broker := httptest.NewServer((&sandbox.Server{Backend: backend}).Handler())
	t.Cleanup(broker.Close)
	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	mc := &mcpclient.Server{Endpoint: broker.URL}
	t.Cleanup(mc.Close)
	// The proxy knows the broker by its in-cluster URL, which the rules name.
	p := &toolproxy.Proxy{Servers: map[string]*mcpclient.Server{server: mc}, Rules: rules.New(rs), TrustPayloadHeader: true}
	proxy := httptest.NewServer(p.Handler())
	t.Cleanup(proxy.Close)

	call := func(who caller.Claims) (int, map[string]any) {
		b, _ := json.Marshal(map[string]any{"server": server, "tool": sandbox.ToolRunCode,
			"arguments": map[string]string{"language": "python", "code": "print(6*7)"}})
		req, _ := http.NewRequest(http.MethodPost, proxy.URL+"/v1/tools/call", bytes.NewReader(b))
		cb, _ := json.Marshal(who)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(cb))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	for name, c := range map[string]struct {
		who  caller.Claims
		want int
	}{
		"agent without code:run":           {caller.Claims{Sub: "triage", Kind: "agent"}, 403},
		"agent for a non-analyst":          {caller.Claims{Sub: "triage", Kind: "agent", Scope: "code:run", ActOnBehalf: "ola", OboRoles: []string{"support"}}, 403},
		"person calling directly, no role": {caller.Claims{Sub: "ola"}, 403},
	} {
		if code, out := call(c.who); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, out, c.want)
		}
	}
	if n := backend.n.Load(); n != 0 {
		t.Fatalf("a denied call ran code %d times", n)
	}
	for name, who := range map[string]caller.Claims{
		"agent in self mode":   {Sub: "analyst-bot", Kind: "agent", Scope: "code:run"},
		"agent for an analyst": {Sub: "triage", Kind: "agent", Scope: "code:run", ActOnBehalf: "sam", OboRoles: []string{"analyst"}},
	} {
		code, out := call(who)
		sc, _ := out["structuredContent"].(map[string]any)
		if code != 200 || sc["stdout"] != "42\n" {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
}
