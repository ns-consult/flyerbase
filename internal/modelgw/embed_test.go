package modelgw

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/genai"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	return dot / math.Sqrt(na*nb)
}

func TestHashEmbeddings(t *testing.T) {
	m := v1alpha1.ModelSpec{Provider: "hash", Model: "hash-1", Dimensions: 64}
	res, err := Hash{}.Embed(context.Background(), m, EmbedRequest{Input: []string{
		"Jazz night at the Blue Lantern", "jazz NIGHT, blue lantern!", "Poetry slam downtown", "",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Vectors) != 4 || len(res.Vectors[0]) != 64 {
		t.Fatalf("%d vectors of %d", len(res.Vectors), len(res.Vectors[0]))
	}
	if n := cosine(res.Vectors[0], res.Vectors[0]); math.Abs(n-1) > 1e-6 {
		t.Errorf("not normalized: %v", n)
	}
	same, other := cosine(res.Vectors[0], res.Vectors[1]), cosine(res.Vectors[0], res.Vectors[2])
	if same < 0.8 || other > same/2 {
		t.Errorf("similar text %.2f, other text %.2f", same, other)
	}
	for _, f := range res.Vectors[3] {
		if f != 0 {
			t.Fatal("empty text has a non-zero vector")
		}
	}
	again, _ := Hash{}.Embed(context.Background(), m, EmbedRequest{Input: []string{"Jazz night at the Blue Lantern"}})
	if cosine(again.Vectors[0], res.Vectors[0]) < 0.999999 {
		t.Error("not deterministic")
	}
	if res.Usage.InputTokens != 6+4+3 {
		t.Errorf("tokens %d", res.Usage.InputTokens)
	}
}

func TestEmbed(t *testing.T) {
	ctx := context.Background()
	_, js := testenv.NATS(t)
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "AGENTS", Subjects: []string{"fb.demo.dev.agent.>"}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, "AGENTS", nil) })
	g := &Gateway{
		Models: map[string]v1alpha1.ModelSpec{
			"embeddings": {Provider: "hash", Model: "hash-1", Dimensions: 32},
			"vision":     {Provider: "fake", Model: "fake-1"},
		},
		Providers: map[string]Provider{"hash": Hash{}, "fake": &Script{}},
		Budgets:   map[string]int{"extractor": 8}, Budget: &MemoryBudget{},
		JS: js, Project: "demo", Env: "dev", Source: "//test/modelgw",
	}
	indexer := caller.Principal{AuthType: event.AuthWorkload, ID: "flyerbase-data"}
	agent := caller.Principal{AuthType: event.AuthAgent, ID: "extractor"}

	res, err := g.Embed(ctx, indexer, EmbedRequest{Model: "embeddings", Input: []string{"a b", "c"}})
	if err != nil || len(res.Vectors) != 2 || res.Dimensions != 32 || res.Model != "hash-1" || res.Usage.InputTokens != 3 {
		t.Fatalf("%+v %v", res, err)
	}

	bad := []struct {
		name string
		p    caller.Principal
		r    EmbedRequest
		want error
	}{
		{"user", caller.Principal{AuthType: event.AuthUser, ID: "alice"}, EmbedRequest{Model: "embeddings", Input: []string{"x"}}, ErrForbidden},
		{"no input", indexer, EmbedRequest{Model: "embeddings"}, ErrBadInput},
		{"too many", indexer, EmbedRequest{Model: "embeddings", Input: make([]string, MaxEmbedInputs+1)}, ErrBadInput},
		{"too big", indexer, EmbedRequest{Model: "embeddings", Input: []string{strings.Repeat("x", MaxEmbedInputSize+1)}}, ErrBadInput},
		{"task", indexer, EmbedRequest{Model: "embeddings", Input: []string{"x"}, Task: "classify"}, ErrBadInput},
		{"unknown model", indexer, EmbedRequest{Model: "nope", Input: []string{"x"}}, ErrUnknownModel},
		{"not an embedder", indexer, EmbedRequest{Model: "vision", Input: []string{"x"}}, ErrUnknownModel},
	}
	for _, c := range bad {
		if _, err := g.Embed(ctx, c.p, c.r); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// An agent's session pays for its embeddings; without a session the
	// call is not budgeted.
	for i, words := range []string{"one two three four five", "six seven eight"} {
		if _, err := g.Embed(ctx, agent, EmbedRequest{Model: "embeddings", Input: []string{words}, Task: TaskQuery, Session: "s1"}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if _, err := g.Embed(ctx, agent, EmbedRequest{Model: "embeddings", Input: []string{"nine"}, Session: "s1"}); !errors.Is(err, ErrBudget) {
		t.Fatalf("over budget: %v", err)
	}
	if _, err := g.Embed(ctx, agent, EmbedRequest{Model: "embeddings", Input: []string{"nine"}}); err != nil {
		t.Fatalf("no session: %v", err)
	}

	counts := map[string]int{}
	for _, who := range []string{"flyerbase-data", "extractor"} {
		cons, _ := js.OrderedConsumer(ctx, "AGENTS", jetstream.OrderedConsumerConfig{FilterSubjects: []string{subject.AgentUsage("demo", "dev", who)}})
		batch, _ := cons.FetchNoWait(100)
		for m := range batch.Messages() {
			var e event.Event
			_ = json.Unmarshal(m.Data(), &e)
			counts[who+" "+e.Type]++
		}
	}
	want := map[string]int{"flyerbase-data " + event.ModelEmbedded: 1, "extractor " + event.ModelEmbedded: 3, "extractor " + event.BudgetExhausted: 1}
	for k, n := range want {
		if counts[k] != n {
			t.Errorf("events: %v, want %v", counts, want)
			break
		}
	}
}

func TestEmbedHTTP(t *testing.T) {
	g := &Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"embeddings": {Provider: "hash", Model: "hash-1"}},
		Providers: map[string]Provider{"hash": Hash{}}, Budget: &MemoryBudget{},
		Auth: caller.Authenticator{TrustPayloadHeader: true},
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	post := func(claims caller.Claims, body string) (int, EmbedResponse) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/embed", strings.NewReader(body))
		cb, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(cb))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out EmbedResponse
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	wl := caller.Claims{Sub: "system:serviceaccount:fb-demo-dev:flyerbase-data", Kind: "workload"}
	if st, out := post(wl, `{"model":"embeddings","input":["jazz"]}`); st != 200 || out.Dimensions != HashDimensions {
		t.Fatalf("workload: %d %+v", st, out)
	}
	if st, _ := post(caller.Claims{Sub: "alice"}, `{"model":"embeddings","input":["jazz"]}`); st != 403 {
		t.Errorf("user: %d", st)
	}
	if st, _ := post(wl, `{"model":"embeddings","input":[]}`); st != 400 {
		t.Errorf("no input: %d", st)
	}
}

func TestGeminiEmbed(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.NewDecoder(bytes.NewReader(b)).Decode(&body)
		mu.Lock()
		paths, bodies = append(paths, r.URL.Path), append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"embeddings":[{"values":[0.1,0.2,0.3]},{"values":[0.3,0.2,0.1]}]}`)
	}))
	t.Cleanup(srv.Close)
	g := &Gemini{Config: genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test",
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL + "/"}}}
	m := v1alpha1.ModelSpec{Provider: "gemini", Model: "gemini-embedding-test", Dimensions: 3}
	res, err := g.Embed(context.Background(), m, EmbedRequest{Input: []string{"jazz night", "poetry"}, Task: TaskQuery})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Vectors) != 2 || res.Vectors[1][0] != 0.3 || res.Model != "gemini-embedding-test" || res.Usage.InputTokens != 3+2 {
		t.Fatalf("%+v", res)
	}
	if len(paths) != 1 || !strings.Contains(paths[0], "gemini-embedding-test") {
		t.Fatalf("paths %v", paths)
	}
	raw, _ := json.Marshal(bodies[0])
	for _, want := range []string{`"RETRIEVAL_QUERY"`, `"outputDimensionality":3`, `"jazz night"`, `"poetry"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("request %s lacks %s", raw, want)
		}
	}
}
