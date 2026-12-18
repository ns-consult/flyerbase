package flyertriage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// checkerScript plays a model that follows the checker's prompt: check,
// then write what the tool found.
func checkerScript() *modelgw.Script {
	return &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		var trig struct {
			Subject string `json:"subject"`
		}
		txt := r.Messages[0].Content[0].Text
		_ = json.Unmarshal([]byte(txt[strings.Index(txt, "{"):strings.LastIndex(txt, "}")+1]), &trig)
		path := strings.TrimPrefix(trig.Subject, "documents/")
		use := func(name string, in any) modelgw.Response {
			b, _ := json.Marshal(in)
			return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 500, OutputTokens: 40},
				Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: fmt.Sprintf("c%d", len(r.Messages)), Name: name, Input: b}}}
		}
		switch len(r.Messages) {
		case 1:
			return use("calendar_conflicts", map[string]any{"path": path}), nil
		case 3:
			var res struct{ Findings []Finding }
			last := r.Messages[2].Content[0]
			if last.IsError {
				return modelgw.Response{}, fmt.Errorf("tool failed: %s", last.Text)
			}
			_ = json.Unmarshal([]byte(last.Text), &res)
			status, flags := "ok", []map[string]any{}
			for _, f := range res.Findings {
				status = "flagged"
				fl := map[string]any{"kind": f.Kind, "reason": f.Reason}
				if f.With != "" {
					fl["with"] = f.With
				}
				flags = append(flags, fl)
			}
			return use("data_update", map[string]any{"path": path, "fields": map[string]any{"status": status, "flags": flags}}), nil
		}
		return modelgw.Response{StopReason: modelgw.EndTurn, Content: []modelgw.Part{{Type: modelgw.Text, Text: "Checked."}}}, nil
	}}
}

func TestCheckerFlagsConflicts(t *testing.T) { checkerScenario(t, checkerScript()) }

// The same scenario against the real model. Skipped without credentials.
func TestCheckerLive(t *testing.T) { checkerScenario(t, liveProvider(t)) }

func checkerScenario(t *testing.T, model modelgw.Provider) {
	t.Helper()
	s := dataStack(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	a, err := v1alpha1.LoadAgent("agents/checker/agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := agent.BuildTools(a, agent.Custom{"calendar.conflicts": ConflictsTool()})
	if err != nil {
		t.Fatal(err)
	}
	rt := &agent.Runtime{Agent: a, Tools: tools, JS: js, Project: "demo", Env: "dev", Source: "//test/agents/flyer-checker",
		DataURL: s.srv.URL, Model: inProcess{gateway(model), a.Metadata.Name},
		Tokens: delegated{a.Metadata.Name, a.Revision(), "events:read events:check"}}
	if err := rt.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	// The extractor writes three events for different people.
	ext := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "x", Scope: "events:write", Hops: 1}
	write := func(id, owner string, doc map[string]any) *event.Event {
		doc["owner"], doc["status"] = owner, "pending"
		c := ext
		c.ActOnBehalf = owner
		if st, out := s.do(t, c, "POST", "events/"+id, doc, nil); st != 201 {
			t.Fatalf("seed %s: %d %v", id, st, out)
		}
		e, _, _, err := s.log.Current(ctx, "events/"+id)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	write("jazz", "alice", map[string]any{"title": "Jazz Night", "start": "2027-03-13T20:00", "end": "2027-03-13T23:00", "venue": "The Blue Lantern"})
	slam := write("slam", "bob", map[string]any{"title": "Poetry Slam", "start": "2027-03-13T21:00", "end": nil, "venue": "The Blue Lantern"})
	swap := write("swap", "carol", map[string]any{"title": "Book Swap", "start": nil, "end": nil, "venue": "Corner Café", "lowConfidence": []any{"start"}})
	chess := write("chess", "dave", map[string]any{"title": "Chess", "start": "2027-03-20T09:00", "end": "2027-03-20T17:00", "venue": "Lincoln Library"})

	check := func(trg *event.Event) map[string]any {
		t.Helper()
		ended, err := rt.Handle(ctx, trg)
		if err != nil || ended.Outcome != agent.Done {
			t.Fatalf("%s: %+v %v", trg.Subject, ended, err)
		}
		e, _, _, _ := s.log.Current(ctx, strings.TrimPrefix(trg.Subject, "documents/"))
		if e.Type != event.DocumentUpdated || e.AuthID != "flyer-checker" || e.OnBehalfOf != "" ||
			e.CausationID != trg.ID || e.Hops != trg.Hops+1 {
			t.Errorf("%s envelope: %+v", trg.Subject, e)
		}
		var dd event.DocumentData
		_ = json.Unmarshal(e.Data, &dd)
		if !equalSet(dd.UpdateMask, "checkedAt", "flags", "status") {
			t.Errorf("%s touched %v", trg.Subject, dd.UpdateMask)
		}
		return dd.New
	}

	if d := check(slam); d["status"] != "flagged" || !strings.Contains(fmt.Sprint(d["flags"]), "venue-clash") ||
		!strings.Contains(fmt.Sprint(d["flags"]), "events/jazz") || d["title"] != "Poetry Slam" {
		t.Errorf("conflict: %v", d)
	}
	if d := check(swap); d["status"] != "flagged" || !strings.Contains(fmt.Sprint(d["flags"]), "ambiguous-date") {
		t.Errorf("ambiguous: %v", d)
	}
	if d := check(chess); d["status"] != "ok" || d["checkedAt"] == nil {
		t.Errorf("no conflict: %v", d)
	}
}

func equalSet(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			return false
		}
	}
	return true
}
