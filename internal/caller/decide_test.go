package caller

import (
	"context"
	"reflect"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// halves lets agents at what doesn't start with "a" and users at what
// doesn't start with "u", and names whoever asked.
type halves struct{ asked []string }

func (h *halves) Evaluate(_ context.Context, r rules.Request) (rules.Decision, error) {
	h.asked = append(h.asked, r.Subject.Type+":"+r.Resource.ID)
	_, hops := r.Context["hops"]
	deny := "u"
	if hops {
		deny = "a"
	}
	return rules.Decision{ID: r.Resource.ID, Allow: r.Resource.ID[:1] != deny, Reasons: []string{r.Subject.ID}}, nil
}

type batchHalves struct {
	halves
	calls int
	short bool
}

func (b *batchHalves) EvaluateAll(ctx context.Context, rs []rules.Request) ([]rules.Decision, error) {
	b.calls++
	var out []rules.Decision
	for _, r := range rs {
		d, _ := b.Evaluate(ctx, r)
		out = append(out, d)
	}
	if b.short {
		out = out[1:]
	}
	return out, nil
}

func TestDecideAll(t *testing.T) {
	var reqs []rules.Request
	for _, id := range []string{"x1", "a1", "u1", "x2"} {
		reqs = append(reqs, rules.Request{Action: "list", Resource: rules.Ref{Type: "Doc", ID: id}, Context: map[string]any{"limit": 5}})
	}
	for name, p := range map[string]Principal{
		"person":           {ID: "nora", AuthType: "user"},
		"agent for a user": {ID: "bot", AuthType: "agent", OnBehalfOf: "nora", Hops: 1},
	} {
		var want []rules.Decision
		one := &halves{}
		for _, r := range reqs {
			d, err := Decide(context.Background(), one, p, r)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, d)
		}
		each, batch := &halves{}, &batchHalves{}
		for kind, az := range map[string]Authorizer{"one by one": each, "at once": batch} {
			got, err := DecideAll(context.Background(), az, p, reqs)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: %+v %v, want %+v", name, kind, got, err, want)
			}
		}
		if len(batch.asked) != len(one.asked) {
			t.Errorf("%s: asked %v, want %v", name, batch.asked, one.asked)
		}
		wantCalls := 1
		if p.Delegated() {
			wantCalls = 2
		}
		if batch.calls != wantCalls {
			t.Errorf("%s: %d calls, want %d", name, batch.calls, wantCalls)
		}
		if _, err := DecideAll(context.Background(), &batchHalves{short: true}, p, reqs); err == nil {
			t.Errorf("%s: a missing decision went unnoticed", name)
		}
	}
	if reqs[0].Context["hops"] != nil || reqs[0].Subject.ID != "" {
		t.Errorf("the caller's requests were changed: %+v", reqs[0])
	}
}
