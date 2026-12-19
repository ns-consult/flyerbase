// Package stub is an offline stand-in for the flyer triage demo's model, so
// the demo runs in CI and on a laptop with no provider key. The model
// gateway serves it as provider "flyer-triage-stub"; a Model that names it
// keeps every agent, tool, rule and event exactly as with a real model.
//
// It plays both agents by the tools it is offered: as the extractor it
// answers from the golden set by the flyer's file name, and as the checker
// it calls calendar_conflicts and writes what that found.
package stub

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ns-consult/flyerbase/examples/flyer-triage/golden"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// ProviderName is the Model provider that selects the stub.
const ProviderName = "flyer-triage-stub"

var flyerName = regexp.MustCompile(`flyers/[^/"]+/([0-9a-z-]+)\.png`)

// Provider returns the stub.
func Provider() *modelgw.Script {
	cases := golden.Cases()
	return &modelgw.Script{Reply: func(r modelgw.Request) (modelgw.Response, error) {
		offered := map[string]bool{}
		for _, t := range r.Tools {
			offered[t.Name] = true
		}
		switch {
		case offered["data_create"]:
			return extract(cases, r)
		case offered["calendar_conflicts"]:
			return check(r)
		}
		return modelgw.Response{}, errors.New("stub: no flyer triage tools offered")
	}}
}

func text(m modelgw.Message) string {
	var b strings.Builder
	for _, p := range m.Content {
		if p.Type == modelgw.Text || p.Type == modelgw.ToolResult {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

func use(n int, name string, in any) modelgw.Response {
	b, _ := json.Marshal(in)
	return modelgw.Response{StopReason: modelgw.StopTool, Usage: modelgw.Usage{InputTokens: 800, OutputTokens: 40},
		Content: []modelgw.Part{{Type: modelgw.ToolUse, ID: fmt.Sprintf("stub-%d", n), Name: name, Input: b}}}
}

func done(msg string) modelgw.Response {
	return modelgw.Response{StopReason: modelgw.EndTurn, Usage: modelgw.Usage{InputTokens: 200, OutputTokens: 5},
		Content: []modelgw.Part{{Type: modelgw.Text, Text: msg}}}
}

// extract records the golden answer for the flyer named in the trigger.
func extract(cases []golden.Case, r modelgw.Request) (modelgw.Response, error) {
	if len(r.Messages) > 1 {
		return done("Recorded."), nil
	}
	m := flyerName.FindStringSubmatch(text(r.Messages[0]))
	if m == nil {
		return modelgw.Response{}, errors.New("stub: no flyer named in the trigger")
	}
	for _, c := range cases {
		if c.ID == m[1] {
			return use(0, "data_create", map[string]any{"collection": "events", "data": c.Expect.Answer()}), nil
		}
	}
	return modelgw.Response{}, fmt.Errorf("stub: %s is not in the golden set", m[1])
}

// check asks the calendar, then writes its findings as the status.
func check(r modelgw.Request) (modelgw.Response, error) {
	switch len(r.Messages) {
	case 1:
		var trig struct {
			Subject string `json:"subject"`
		}
		t := text(r.Messages[0])
		if i, j := strings.Index(t, "{"), strings.LastIndex(t, "}"); i >= 0 && j > i {
			_ = json.Unmarshal([]byte(t[i:j+1]), &trig)
		}
		path, ok := strings.CutPrefix(trig.Subject, "documents/")
		if !ok {
			return modelgw.Response{}, errors.New("stub: no document in the trigger")
		}
		return use(1, "calendar_conflicts", map[string]any{"path": path}), nil
	case 3:
		res := r.Messages[2].Content[0]
		if res.IsError {
			return modelgw.Response{}, fmt.Errorf("stub: calendar_conflicts failed: %s", res.Text)
		}
		var out struct {
			Findings []struct {
				Kind   string `json:"kind"`
				With   string `json:"with,omitempty"`
				Reason string `json:"reason"`
			} `json:"findings"`
		}
		_ = json.Unmarshal([]byte(res.Text), &out)
		status, flags := "ok", []map[string]any{}
		for _, f := range out.Findings {
			status = "flagged"
			fl := map[string]any{"kind": f.Kind, "reason": f.Reason}
			if f.With != "" {
				fl["with"] = f.With
			}
			flags = append(flags, fl)
		}
		// The path is the one the calendar was asked about.
		var asked struct {
			Path string `json:"path"`
		}
		for _, p := range r.Messages[1].Content {
			if p.Type == modelgw.ToolUse {
				_ = json.Unmarshal(p.Input, &asked)
			}
		}
		return use(3, "data_update", map[string]any{"path": asked.Path, "fields": map[string]any{"status": status, "flags": flags}}), nil
	}
	return done("Checked."), nil
}
