// Package flyertriage holds the flyer triage demo's code: the checker
// agent's calendar tool. The rest of the demo is configuration (agents,
// rules, models) next to it. See README.md.
package flyertriage

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Event is the part of an event document the calendar reads.
type Event struct {
	Path          string   `json:"path"`
	Owner         string   `json:"owner"`
	Title         string   `json:"title"`
	Start         *string  `json:"start"`
	End           *string  `json:"end"`
	Venue         *string  `json:"venue"`
	LowConfidence []string `json:"lowConfidence"`
}

// DefaultLength is how long an event without an end is taken to last.
const DefaultLength = 2 * time.Hour

// Span is when an event happens, as local wall-clock time. ok is false
// when the start is missing or unreadable: an ambiguous date.
func (e Event) Span() (from, to time.Time, ok bool) {
	if e.Start == nil {
		return from, to, false
	}
	from, dateOnly, err := parseLocal(*e.Start)
	if err != nil {
		return from, to, false
	}
	switch {
	case e.End != nil:
		end, endDateOnly, err := parseLocal(*e.End)
		if err != nil {
			return from, to, false
		}
		if endDateOnly {
			end = end.AddDate(0, 0, 1) // through the end of that day
		}
		to = end
	case dateOnly:
		to = from.AddDate(0, 0, 1)
	default:
		to = from.Add(DefaultLength)
	}
	if !to.After(from) {
		to = from.Add(DefaultLength)
	}
	return from, to, true
}

func parseLocal(s string) (time.Time, bool, error) {
	if t, err := time.Parse("2006-01-02T15:04", s); err == nil {
		return t, false, nil
	}
	t, err := time.Parse("2006-01-02", s)
	return t, true, err
}

// Finding is one reason to look at an event again.
type Finding struct {
	Kind   string `json:"kind"` // venue-clash, owner-clash, ambiguous-date, unsure
	With   string `json:"with,omitempty"`
	Reason string `json:"reason"`
}

func sameVenue(a, b *string) bool {
	return a != nil && b != nil && strings.EqualFold(strings.TrimSpace(*a), strings.TrimSpace(*b))
}

// Check compares one event with the rest of the calendar. Events overlap
// when their spans intersect; one without an end lasts DefaultLength, and
// a date without a time is the whole day.
func Check(e Event, others []Event) []Finding {
	var out []Finding
	from, to, ok := e.Span()
	if !ok {
		out = append(out, Finding{Kind: "ambiguous-date", Reason: "the start date is missing or could not be read"})
	}
	for _, f := range e.LowConfidence {
		if f != "start" || ok {
			out = append(out, Finding{Kind: "unsure", Reason: "the extractor was not confident about " + f})
		}
	}
	if !ok {
		return out
	}
	for _, o := range others {
		if o.Path == e.Path {
			continue
		}
		of, ot, ok := o.Span()
		if !ok || !of.Before(to) || !from.Before(ot) {
			continue
		}
		when := of.Format("Mon 2 Jan 15:04")
		switch {
		case sameVenue(e.Venue, o.Venue):
			out = append(out, Finding{Kind: "venue-clash", With: o.Path,
				Reason: fmt.Sprintf("%q is at %s at the same time (%s)", o.Title, *o.Venue, when)})
		case e.Owner != "" && e.Owner == o.Owner:
			out = append(out, Finding{Kind: "owner-clash", With: o.Path,
				Reason: fmt.Sprintf("you already have %q at that time (%s)", o.Title, when)})
		}
	}
	return out
}

// ConflictsTool is the checker's calendar.conflicts tool: given an event
// document, it reads the calendar through the Query API (as the checker,
// so the rules decide what it sees) and returns what Check finds. The
// arithmetic is code, not the model's; the model decides what to write.
func ConflictsTool() agent.Tool {
	return agent.Tool{
		Def: modelgw.Tool{Name: "calendar_conflicts",
			Description: "Check one event document against the calendar. Returns findings: venue-clash, owner-clash, ambiguous-date or unsure.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		Run: func(ctx context.Context, env agent.Env, _ string, in json.RawMessage) (any, error) {
			var a struct{ Path string }
			if err := json.Unmarshal(in, &a); err != nil || !strings.HasPrefix(a.Path, "events/") {
				return nil, fmt.Errorf("path must be events/{id}")
			}
			var doc struct {
				Data Event `json:"data"`
			}
			get := "/v1/documents/" + a.Path
			if t := env.Session.Trigger; t.Subject == "documents/"+a.Path && t.Sequence != "" {
				// Read at least the version that woke us.
				get += "?minVersion=" + t.Sequence
			}
			if err := env.Data(ctx, "GET", get, nil, &doc); err != nil {
				return nil, err
			}
			e := doc.Data
			e.Path = a.Path
			var others []Event
			for _, where := range calendarQueries(e) {
				var res struct {
					Documents []struct {
						Path string `json:"path"`
						Data Event  `json:"data"`
					} `json:"documents"`
				}
				q := map[string]any{"collection": "events", "where": where, "limit": 200}
				if err := env.Data(ctx, "POST", "/v1/query", q, &res); err != nil {
					return nil, err
				}
				for _, d := range res.Documents {
					d.Data.Path = d.Path
					if !slices.ContainsFunc(others, func(o Event) bool { return o.Path == d.Path }) {
						others = append(others, d.Data)
					}
				}
			}
			findings := Check(e, others)
			return map[string]any{"event": e, "compared": len(others), "findings": findings}, nil
		},
	}
}

// calendarQueries are the candidates worth comparing: same venue, and the
// same owner's events.
func calendarQueries(e Event) [][]map[string]any {
	var qs [][]map[string]any
	if e.Venue != nil {
		qs = append(qs, []map[string]any{{"field": "venue", "op": "==", "value": *e.Venue}})
	}
	if e.Owner != "" {
		qs = append(qs, []map[string]any{{"field": "owner", "op": "==", "value": e.Owner}})
	}
	return qs
}
