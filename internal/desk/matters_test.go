package desk

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

func TestMatters(t *testing.T) {
	b := &board{newest: map[string]dataapi.Doc{}, specs: map[string]dataapi.Doc{}, cards: map[string][]card{}, readings: map[string][]Reading{}, takenBack: map[string]*TakenBack{}}
	at := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	// passed is a task whose change passed, the later the higher n, and touches path.
	passed := func(task string, n int, path string, readings ...Reading) TaskStatus {
		var v problems.Verdict
		v.Patch.Changed = []problems.Change{{Path: path, Status: "M"}}
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		ts := TaskStatus{Task: task, State: StateVerified, passing: &dataapi.Doc{Path: "handins/" + task + "-1"}}
		ts.verdict.at, ts.verdict.body = at.Add(time.Duration(n)*time.Minute), string(body)
		b.readings[task+"-1"] = readings
		return ts
	}
	// tried is a task whose tests were attacked with fakes, of which past got through.
	tried := func(task, next string, fakes, past int) TaskStatus {
		doc := dataapi.Doc{Path: "specs/" + task + "-s", Data: map[string]any{"task": task}}
		b.newest[task], b.specs[task+"-s"] = doc, doc
		var c card
		c.spec = task + "-s"
		for i := range fakes {
			c.body.Fakes = append(c.body.Fakes, problems.FakeCheck{Patch: task + string(rune('a'+i)), Caught: i >= past, Gate: problems.GateMustPass})
		}
		b.cards[c.spec] = []card{c}
		return TaskStatus{Task: task, State: StateOpen, TriesNext: next}
	}
	no := func(says string, n int, test *Brought) Reading {
		return Reading{Agent: "gemini", Objects: true, Says: says, At: at.Add(time.Duration(n) * time.Minute), Test: test}
	}
	disagree := func(task, says string) Matter {
		return Matter{Task: task, Why: MattersDisagree, Agent: "gemini", Says: says}
	}
	approved := passed("approved", 9, "x.go", no("No.", 1, nil))
	approved.Approved = &Approved{}
	angled := tried("angled", WorkAttack, 5, 0)
	angled.Angles = []Angle{{ID: "n"}}

	for name, c := range map[string]struct {
		tasks []TaskStatus
		want  []Matter
	}{
		"none": {[]TaskStatus{passed("p", 1, "x.go", Reading{Says: "Fine."}), approved, angled, tried("few", WorkAttack, 2, 0), tried("broken", WorkAttack, 5, 1), tried("over", "", 5, 0)}, nil},
		"one of each kind, before two of one": {[]TaskStatus{passed("d1", 1, "x.go", no("Old.", 1, nil)), passed("d2", 2, "x.go", no("First.", 1, nil), no("Then.", 2, nil)), passed("t", 3, "rules/a.cedar"), tried("u", WorkRead, 3, 0)},
			[]Matter{disagree("d2", "Then."), {Task: "t", Why: MattersTouches, Touches: []string{"access rules"}}, {Task: "u", Why: MattersUnbroken, Fakes: 3}}},
		"more of a kind where there is room": {[]TaskStatus{passed("m1", 1, "x.go", no("One.", 1, nil)), passed("m2", 2, "x.go", no("Two.", 1, nil)), passed("m3", 3, "x.go", no("Three.", 1, nil)), tried("u", WorkRead, 3, 0)},
			[]Matter{disagree("m3", "Three."), disagree("m2", "Two."), {Task: "u", Why: MattersUnbroken, Fakes: 3}}},
		"a test that shows nothing is no objection": {[]TaskStatus{passed("d", 1, "x.go", no("One.", 1, &Brought{Result: TestsShowNothing}))}, nil},
		"the next attack first, then what caught more": {[]TaskStatus{tried("r5", WorkRead, 5, 0), tried("a3", WorkAttack, 3, 0), tried("a4", WorkAttack, 4, 0), tried("r6", WorkRead, 6, 0)},
			[]Matter{{Task: "a4", Why: MattersUnbroken, Fakes: 4}, {Task: "a3", Why: MattersUnbroken, Fakes: 3}, {Task: "r6", Why: MattersUnbroken, Fakes: 6}}},
	} {
		if got := b.matters(problem{id: "p"}, c.tasks); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %s, want %s", name, mustJSON(t, got), mustJSON(t, c.want))
		}
	}
}
