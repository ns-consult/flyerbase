package flyertriage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/examples/flyer-triage/golden"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestPromptReplay is the check a prompt change gets before its canary:
// replay the golden uploads through the live and the candidate prompt, in
// shadow, and score both against the golden answers. The scripted model
// gets the venue wrong whenever the prompt stops asking for it, which is
// the kind of regression a prompt edit causes.
func TestPromptReplay(t *testing.T) {
	_, js := testenv.NATS(t)
	store := storage(t)
	good := oracle(t, nil)
	model := &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		res, err := good.Reply(r)
		if err != nil || strings.Contains(r.System, "venue") {
			return res, err
		}
		for i, p := range res.Content {
			if p.Type != modelgw.ToolUse {
				continue
			}
			var in map[string]any
			_ = json.Unmarshal(p.Input, &in)
			in["data"].(map[string]any)["venue"] = nil
			res.Content[i].Input, _ = json.Marshal(in)
		}
		return res, nil
	}}
	stable := extractorRuntime(t, js, "", store.URL, model)
	cand := *stable
	a := *stable.Agent
	a.Spec.Prompt.Text = strings.ReplaceAll(a.Spec.Prompt.Text, "venue", "place")
	cand.Agent = &a

	cases, err := golden.Load("golden")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]golden.Fields{}
	var triggers []*event.Event
	for _, c := range cases {
		trg := upload(t, "ada", c.ID)
		triggers = append(triggers, trg)
		want[trg.ID] = c.Expect
	}
	rep, err := agent.Replay(context.Background(), stable, &cand, triggers)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 0 || len(rep.Cases) != len(cases) {
		t.Fatalf("%+v", rep)
	}

	score := func(run agent.Run, id string) int {
		if len(run.Writes) != 1 {
			return 0
		}
		var in struct {
			Data map[string]any `json:"data"`
		}
		_ = json.Unmarshal(run.Writes[0].Input, &in)
		if len(golden.Score(want[id], golden.FromDoc(in.Data))) == 0 {
			return 1
		}
		return 0
	}
	stablePass, candPass := 0, 0
	for _, c := range rep.Cases {
		stablePass += score(c.Stable, c.Trigger)
		candPass += score(c.Candidate, c.Trigger)
	}
	t.Logf("golden: stable %d/%d, candidate %d/%d\n%s", stablePass, len(cases), candPass, len(cases), rep.Markdown())
	if stablePass != len(cases) {
		t.Fatalf("the live prompt scores %d/%d", stablePass, len(cases))
	}
	// Every flyer with a venue shows the regression in the diff, and the
	// golden score would block the canary.
	withVenue := 0
	for _, c := range cases {
		if c.Expect.Venue != nil {
			withVenue++
		}
	}
	if rep.Different != withVenue || candPass != len(cases)-withVenue {
		t.Fatalf("different %d, candidate passes %d, flyers with a venue %d", rep.Different, candPass, withVenue)
	}
	if !strings.Contains(rep.Markdown(), "write 0 data.venue:") {
		t.Fatal(rep.Markdown())
	}
}
