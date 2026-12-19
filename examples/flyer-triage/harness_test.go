package flyertriage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/examples/flyer-triage/golden"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// claimsCreds stands in for event delegation (tested in internal/auth): it
// sends the claims the Auth API would have signed, for a Data API that
// trusts the payload header.
type claimsCreds struct{ c caller.Claims }

func (cc claimsCreds) Apply(r *http.Request) {
	b, _ := json.Marshal(cc.c)
	r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	r.Header.Set("Authorization", "Bearer test")
}

// delegated issues what event delegation would: obo the trigger's
// initiator, the agent's scopes, one hop deeper.
type delegated struct {
	name, rev string
	scopes    string
}

func (d delegated) For(_ context.Context, trg *event.Event, obo bool) (agent.Credentials, error) {
	c := caller.Claims{Sub: d.name, Kind: "agent", AgentRev: d.rev, Scope: d.scopes}
	if obo {
		c.ActOnBehalf, c.Hops = agent.Initiator(trg), trg.Hops+1
	}
	return claimsCreds{c}, nil
}

// inProcess calls a gateway directly, as the named agent.
type inProcess struct {
	g    *modelgw.Gateway
	name string
}

func (ip inProcess) Complete(ctx context.Context, _ agent.Credentials, r modelgw.Request) (modelgw.Response, error) {
	res, err := ip.g.Complete(ctx, caller.Principal{AuthType: event.AuthAgent, ID: ip.name}, r)
	if errors.Is(err, modelgw.ErrBudget) {
		return res, &agent.APIError{Status: http.StatusPaymentRequired, Msg: err.Error()}
	}
	return res, err
}

func gateway(p modelgw.Provider) *modelgw.Gateway {
	m, _ := v1alpha1.LoadModel("models/vision.yaml")
	if _, fake := p.(*modelgw.Script); fake {
		m.Spec.Provider = "fake"
	}
	return &modelgw.Gateway{
		Models:    map[string]v1alpha1.ModelSpec{m.Metadata.Name: m.Spec},
		Providers: map[string]modelgw.Provider{m.Spec.Provider: p},
		Budget:    &modelgw.MemoryBudget{}, DefaultBudget: 20000,
	}
}

// storage serves golden flyers as the Storage API would: a signed URL,
// then the bytes. Requests without credentials are refused.
func storage(t *testing.T) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/files/") {
			w.Header().Set("Content-Type", "image/png")
			http.ServeFile(w, r, filepath.Join("golden/flyers", filepath.Base(r.URL.Path)))
			return
		}
		if r.Header.Get("Authorization") == "" {
			http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"url": srv.URL + "/files/" + filepath.Base(r.URL.Path)})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// capture is a Data API that records creates.
type capture struct {
	mu   sync.Mutex
	docs map[string]map[string]any
	srv  *httptest.Server
}

func newCapture(t *testing.T) *capture {
	c := &capture{docs: map[string]map[string]any{}}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.mu.Lock()
		c.docs[strings.TrimPrefix(r.URL.Path, "/v1/documents/")] = body
		c.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"version":1}`)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *capture) only(t *testing.T) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.docs) != 1 {
		t.Fatalf("%d documents written, want 1", len(c.docs))
	}
	for _, d := range c.docs {
		return d
	}
	return nil
}

func extractorRuntime(t *testing.T, js jetstream.JetStream, dataURL, storageURL string, p modelgw.Provider) *agent.Runtime {
	t.Helper()
	a, err := v1alpha1.LoadAgent("agents/extractor/agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := agent.BuildTools(a, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := &agent.Runtime{
		Agent: a, Tools: tools, JS: js, Project: "demo", Env: "dev", Source: "//test/agents/flyer-extractor",
		DataURL: dataURL, StorageURL: storageURL,
		Model:  inProcess{gateway(p), a.Metadata.Name},
		Tokens: delegated{a.Metadata.Name, a.Revision(), "flyers:read events:write"},
	}
	if err := rt.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	return rt
}

func upload(t *testing.T, uploader, caseID string) *event.Event {
	t.Helper()
	name := "flyers/" + uploader + "/" + caseID + ".png"
	e, err := event.New(event.ObjectFinalized, "buckets/uploads/objects/"+name,
		event.Origin{Source: "//test/storage", AuthType: event.AuthUser, AuthID: uploader},
		event.ObjectData{Bucket: "uploads", Name: name, ContentType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	e.Taint = "untrusted-content"
	return e
}

var flyerName = regexp.MustCompile(`flyers/[^/]+/([0-9a-z-]+)\.png`)

// oracle answers like a perfect extractor: it looks the flyer up in the
// golden set by name. bad, when set, is sent first to exercise the schema.
func oracle(t *testing.T, bad map[string]any) *modelgw.Script {
	cases, err := golden.Load("golden")
	if err != nil {
		t.Fatal(err)
	}
	return &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		first := r.Messages[0].Content[0].Text
		m := flyerName.FindStringSubmatch(first)
		if m == nil {
			return modelgw.Response{}, errors.New("no flyer named in the trigger")
		}
		turn := len(r.Messages) / 2
		var want golden.Fields
		for _, c := range cases {
			if c.ID == m[1] {
				want = c.Expect
			}
		}
		call := func(id string, data any) modelgw.Response {
			in, _ := json.Marshal(map[string]any{"collection": "events", "data": data})
			return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 1000, OutputTokens: 50},
				Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: id, Name: "data_create", Input: in}}}
		}
		switch {
		case turn == 0 && bad != nil:
			return call("call-bad", bad), nil
		case turn == 0 || (turn == 1 && bad != nil):
			return call("call-ok", want.Answer()), nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: "Recorded."}}}, nil
	}}
}

// liveProvider is the provider models/vision.yaml names, with real
// credentials: GEMINI_API_KEY or GOOGLE_CLOUD_PROJECT (Vertex AI, with
// Application Default Credentials) for gemini, ANTHROPIC_API_KEY for
// anthropic. Without them the test is skipped.
func liveProvider(t *testing.T) modelgw.Provider {
	t.Helper()
	m, err := v1alpha1.LoadModel("models/vision.yaml")
	if err != nil {
		t.Fatal(err)
	}
	switch m.Spec.Provider {
	case "gemini":
		g, err := modelgw.NewGemini(os.Getenv("GOOGLE_CLOUD_PROJECT"), os.Getenv("GOOGLE_CLOUD_LOCATION"))
		if err != nil {
			t.Skipf("live model: %v", err)
		}
		return g
	case "anthropic":
		if os.Getenv("ANTHROPIC_API_KEY") == "" {
			t.Skip("live model: set ANTHROPIC_API_KEY")
		}
		return modelgw.NewAnthropic()
	}
	t.Fatalf("no live provider for %q", m.Spec.Provider)
	return nil
}
