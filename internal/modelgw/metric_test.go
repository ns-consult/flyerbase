package modelgw

import (
	"context"
	"errors"
	"maps"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// failingBudget is a budget store that goes down while the model answers.
type failingBudget struct{}

func (failingBudget) Used(context.Context, string) (int, error) { return 0, nil }

func (failingBudget) Add(context.Context, string, int) (int, error) {
	return 0, errors.New("the budget store is down")
}

// Every call that a provider answered counts its tokens for the agent that
// made it, even if the gateway couldn't note them against a budget after.
// A person's own agent counts without their user id.
func TestTokensMetric(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	ctx := context.Background()
	answers := &Script{Reply: func(r Request) (Response, error) {
		if r.Session == "refused" {
			return Response{Usage: Usage{InputTokens: 9}}, errors.New("overloaded")
		}
		return Response{Model: "fake-1-0924", Usage: Usage{InputTokens: 30, OutputTokens: 10}}, nil
	}}
	g := &Gateway{Models: map[string]v1alpha1.ModelSpec{"vision": {Provider: "fake", Model: "fake-1"}, "embed": {Provider: "hash", Model: "hash-1"}},
		Providers: map[string]Provider{"fake": answers, "hash": Hash{}}, Budget: &MemoryBudget{}}
	extractor := caller.Principal{AuthType: event.AuthAgent, ID: "extractor"}
	own := caller.Principal{AuthType: event.AuthAgent, ID: "client:claude-code:u-1", OnBehalfOf: "u-1"}
	ask := func(p caller.Principal, session string) error {
		_, err := g.Complete(ctx, p, Request{Model: "vision", Session: session, Messages: []Message{{Role: "user", Content: []Part{{Type: Text, Text: "hi"}}}}})
		return err
	}
	for _, p := range []caller.Principal{extractor, extractor, own} {
		if err := ask(p, "s1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := ask(extractor, "refused"); err == nil {
		t.Fatal("the provider's error got lost")
	}
	indexer := caller.Principal{AuthType: event.AuthWorkload, ID: "indexer"}
	res, err := g.Embed(ctx, indexer, EmbedRequest{Model: "embed", Input: []string{"jazz at the lantern"}})
	if err != nil || res.Usage.InputTokens == 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	g.Budget = failingBudget{}
	if err := ask(extractor, "s1"); err == nil {
		t.Fatal("a call that no budget could count went through")
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if m.Name != "flyerbase.model.tokens" || !ok || !sum.IsMonotonic {
				t.Fatalf("metric %+v", m)
			}
			for _, p := range sum.DataPoints {
				key := ""
				for _, k := range []attribute.Key{"agent", "model", "provider_model", "type"} {
					v, _ := p.Attributes.Value(k)
					key += v.AsString() + " "
				}
				if p.Attributes.Len() != 4 {
					t.Errorf("labels %v", p.Attributes.ToSlice())
				}
				got[key] = p.Value
			}
		}
	}
	want := map[string]int64{"extractor vision fake-1-0924 input ": 90, "extractor vision fake-1-0924 output ": 30,
		"client:claude-code vision fake-1-0924 input ": 30, "client:claude-code vision fake-1-0924 output ": 10,
		"indexer embed hash-1 input ": int64(res.Usage.InputTokens)}
	if !maps.Equal(got, want) {
		t.Errorf("counted %v, want %v", got, want)
	}
}
