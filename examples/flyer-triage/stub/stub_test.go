package stub

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

func msg(role string, parts ...modelgw.Part) modelgw.Message {
	return modelgw.Message{Role: role, Content: parts}
}

func TestExtractorAnswersFromTheGoldenSet(t *testing.T) {
	p := Provider()
	req := modelgw.Request{Tools: []modelgw.Tool{{Name: "data_create"}}, Messages: []modelgw.Message{msg("user",
		modelgw.Part{Type: modelgw.Image, Data: "..."},
		modelgw.Part{Type: modelgw.Text, Text: `{"subject":"buckets/uploads/objects/flyers/u1/08-overlap-same-venue.png"}`})}}
	res, err := p.Complete(context.Background(), v1alpha1.ModelSpec{Model: "stub"}, req)
	if err != nil || res.StopReason != modelgw.StopTool || res.Content[0].Name != "data_create" {
		t.Fatalf("%v %+v", err, res)
	}
	var in struct {
		Data struct{ Title, Venue string } `json:"data"`
	}
	_ = json.Unmarshal(res.Content[0].Input, &in)
	if in.Data.Title != "Poetry Slam" || in.Data.Venue != "The Blue Lantern" {
		t.Fatalf("input %s", res.Content[0].Input)
	}
	req.Messages = append(req.Messages, msg("assistant", res.Content...), msg("user", modelgw.Part{Type: modelgw.ToolResult, Text: "{}"}))
	if res, _ := p.Complete(context.Background(), v1alpha1.ModelSpec{}, req); res.StopReason != modelgw.EndTurn {
		t.Fatalf("second turn %+v", res)
	}
}

func TestCheckerWritesWhatTheCalendarFound(t *testing.T) {
	p := Provider()
	req := modelgw.Request{Tools: []modelgw.Tool{{Name: "calendar_conflicts"}, {Name: "data_update"}},
		Messages: []modelgw.Message{msg("user", modelgw.Part{Type: modelgw.Text, Text: `Trigger: {"subject":"documents/events/e2"}`})}}
	res, err := p.Complete(context.Background(), v1alpha1.ModelSpec{}, req)
	if err != nil || res.Content[0].Name != "calendar_conflicts" || string(res.Content[0].Input) != `{"path":"events/e2"}` {
		t.Fatalf("%v %+v", err, res)
	}
	req.Messages = append(req.Messages, msg("assistant", res.Content...), msg("user", modelgw.Part{Type: modelgw.ToolResult,
		Text: `{"findings":[{"kind":"venue-clash","with":"events/e1","reason":"Jazz Night is there"}]}`}))
	res, err = p.Complete(context.Background(), v1alpha1.ModelSpec{}, req)
	if err != nil || res.Content[0].Name != "data_update" {
		t.Fatalf("%v %+v", err, res)
	}
	want := `{"fields":{"flags":[{"kind":"venue-clash","reason":"Jazz Night is there","with":"events/e1"}],"status":"flagged"},"path":"events/e2"}`
	if string(res.Content[0].Input) != want {
		t.Fatalf("update %s", res.Content[0].Input)
	}
}
