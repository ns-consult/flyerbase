package desk

import (
	"context"
	"slices"

	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// Records of lock assistants and lockers (#344). A locked spec let a wrong
// hand-in through if one passed every visible gate on it and then failed
// the hidden tests, or passed those too and a person turned it down or its
// merge was reverted. That counts against the assistants that attacked the
// spec and the person who locked it, if one did. A record gives numbers alone, never
// the spec, the hand-in or its author: a failing verdict stays with its
// author.

// Record is how many of a problem's locked specs somebody attacked, or
// locked, and how many of those let a wrong hand-in through.
type Record struct {
	Specs   int `json:"specs"`
	Escaped int `json:"escaped"`
}

// AssistantRecord is the record on a problem of a lock assistant that
// attacked a card's spec. Model is the one it attacked that spec with; the
// record covers every locked spec it attacked, on whatever model.
type AssistantRecord struct {
	Agent string `json:"agent"`
	Model string `json:"model,omitempty"`
	Record
}

// escapes says of each of a problem's locked specs, by id, whether it let
// a wrong hand-in through. The checker gives a verdict its holdout's
// outcome only when the hidden tests ran, which they do only once every
// visible gate passed, and only a hand-in that passed them all is turned
// down or merges. A spec's hash names one version of one task's spec.
func (d *Desk) escapes(ctx context.Context, b *board, problemID string) (map[string]bool, error) {
	failed, err := d.Data.Query(ctx, query.Query{Collection: "verdicts", Where: []query.Filter{
		{Field: "problem", Op: query.OpEq, Value: problemID}, {Field: "holdout.passed", Op: query.OpEq, Value: false}}})
	if err != nil {
		return nil, err
	}
	rejected, err := d.byProblem(ctx, "rejections", problemID)
	if err != nil {
		return nil, err
	}
	hashes := map[string]bool{}
	for _, doc := range slices.Concat(failed, rejected) {
		// One that only stopped fitting in was right, and whoever took back their own says
		// what is wrong with it, not that the tests should have caught it.
		if str(doc.Data, "conflictsWith") == "" && len(strs(doc.Data, "broke")) == 0 && doc.Data["takenBack"] == nil {
			hashes[str(doc.Data, "specHash")] = true
		}
	}
	out := map[string]bool{}
	for id := range b.locked {
		out[id] = hashes[str(b.specs[id].Data, "hash")]
	}
	return out, nil
}

// lockerRecord is a person's record as a locker of a problem's specs, or
// nil if they locked none. What the problem's rules locked is nobody's.
func (d *Desk) lockerRecord(ctx context.Context, b *board, person, problemID string) (*Record, error) {
	if person == "" {
		return nil, nil
	}
	var mine []string
	for id, by := range b.locked {
		if slices.Contains(by, person) {
			mine = append(mine, id)
		}
	}
	if len(mine) == 0 {
		return nil, nil
	}
	escaped, err := d.escapes(ctx, b, problemID)
	if err != nil {
		return nil, err
	}
	r := record(mine, escaped)
	return &r, nil
}

// assistantRecords are the records of the lock assistants whose attacks a
// card ran, on its problem, in the card's order. Each has one, and a spec
// counts once in it, however often they attacked it.
func (d *Desk) assistantRecords(ctx context.Context, b *board, as []problems.AssistantCheck, problemID string) ([]AssistantRecord, error) {
	escaped, err := d.escapes(ctx, b, problemID)
	if err != nil {
		return nil, err
	}
	attacked := map[string][]string{} // agent -> the locked specs it attacked
	for id := range b.locked {
		for _, a := range b.attacks[id] {
			if agent := str(a.Data, "assistant"); !slices.Contains(attacked[agent], id) {
				attacked[agent] = append(attacked[agent], id)
			}
		}
	}
	var out []AssistantRecord
	for _, a := range as {
		if !slices.ContainsFunc(out, func(r AssistantRecord) bool { return r.Agent == a.Agent }) {
			out = append(out, AssistantRecord{Agent: a.Agent, Model: a.Model, Record: record(attacked[a.Agent], escaped)})
		}
	}
	return out, nil
}

// record counts specs, and those of them that escaped.
func record(specs []string, escaped map[string]bool) Record {
	r := Record{Specs: len(specs)}
	for _, id := range specs {
		if escaped[id] {
			r.Escaped++
		}
	}
	return r
}
