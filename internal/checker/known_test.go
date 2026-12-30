package checker

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// lockAccepting has the checker write a card for the spec that says fakes
// which make these changes passed every gate, and one that makes the change
// caught didn't, and olivia lock the spec all the same. A lock assistant
// writes a patch in its own way, so none has the text of a hand-in's.
func (w *world) lockAccepting(task, spec, body, caught string, changes ...string) {
	w.t.Helper()
	card := problems.Card{Problem: "p1", Task: task, Risk: problems.Risk{Level: problems.RiskLow},
		Spec: problems.SpecDigest{SHA256: sha(body), Tests: []problems.FileDigest{{Path: "calc/double_test.go", SHA256: sha(lockedTest)}}}, Runs: 3}
	accepted := make([]any, len(changes))
	for i, id := range changes {
		p := sha("a patch of " + id)
		card.Fakes = append(card.Fakes, problems.FakeCheck{Name: "known", Attack: "a1", Patch: p, ChangeID: id})
		card.Findings = append(card.Findings, problems.Finding{Kind: problems.FindFakePasses, Blocks: true})
		accepted[i] = p
	}
	card.Fakes = append(card.Fakes, problems.FakeCheck{Name: "caught", Attack: "a1", Patch: sha("a patch of " + caught), ChangeID: caught, Caught: true})
	path, data, err := desk.CardDoc(card, spec, w.clock)
	if err != nil {
		w.t.Fatal(err)
	}
	w.write(checkerToken, create(path, data))
	w.write(olivia, create("locks/l-"+spec, map[string]any{"problem": "p1", "task": task, "spec": spec, "specHash": sha(body),
		"by": "olivia", "card": filepath.Base(path), "cardHash": data["hash"], "opened": data["testFiles"], "accepted": accepted,
		"why": "a review sees it at once", "createdAt": w.stamp(2)}))
}

// A hand-in that makes the same change as a fake its spec's locker accepted
// fails, though it passes every gate, hidden tests included. Another on the
// same spec that passes them is verified.
func TestCheckerRefusesKnownFakes(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: fakeDouble, 3: otherRight})
	w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "Double again", "contentHash": sha("t2"),
		"status": "open", "createdAt": w.stamp(0)}))
	first := specBody("t2", "")
	w.spec("t2", "s2", first)
	w.lock("t2", "s2", first)
	w.handin(alice, "right", "t2", first, pr(1), 10)
	w.handin(alice, "fake", "t2", first, pr(2), 11)
	w.once(2)
	// Nobody knew the fake when this version was locked.
	changes := map[string]string{}
	for _, id := range []string{"right", "fake"} {
		v := w.get("verdicts/" + id)
		var body problems.Verdict
		if err := json.Unmarshal([]byte(v["body"].(string)), &body); err != nil || v["outcome"] != "pass" || body.Patch.ChangeID == "" {
			t.Fatalf("%s's verdict %v, %v", id, v, err)
		}
		changes[id] = body.Patch.ChangeID
	}

	second := strings.Replace(first, "timeout: 2m", "timeout: 3m", 1)
	w.spec("t2", "s2b", second)
	w.lockAccepting("t2", "s2b", second, changes["right"], sha("another change"), changes["fake"])
	w.handin(bob, "copied", "t2", second, pr(2), 12)
	w.handin(alice, "right2", "t2", second, pr(1), 13)
	// Hidden tests that the known fake passes too have judged it, so it
	// takes one of their slots.
	pin := sha(holdoutBody("t1"))
	third := strings.Replace(specBody("t1", pin), "timeout: 2m", "timeout: 3m", 1)
	w.spec("t1", "s1b", third)
	w.lockAccepting("t1", "s1b", third, sha("another change"), changes["right"], changes["fake"])
	w.handin(alice, "hidden", "t1", third, pr(1), 14)
	w.handin(bob, "other", "t1", third, pr(3), 15)
	w.handin(bob, "fooled", "t1", third, pr(2), 16)
	w.once(5)

	for id, gates := range map[string]string{"copied": "apply scope dependencies must-pass keep-passing rerun", "hidden": "apply scope dependencies must-pass keep-passing rerun holdout"} {
		v := w.get("verdicts/" + id)
		passed, detail := checks(t, v)
		if v["outcome"] != "fail" || passed[CheckKnownFake] || !strings.Contains(detail[CheckKnownFake], "the person who locked the spec knew its tests let through") ||
			len(passed) != len(strings.Fields(gates))+1 {
			t.Errorf("%s's verdict %v", id, v)
		}
		for _, g := range strings.Fields(gates) {
			if !passed[g] {
				t.Errorf("%s failed %s: %v", id, g, v)
			}
		}
		if b, _ := v["body"].(string); !strings.Contains(b, `"passed":false,"base"`) || !strings.Contains(b, `"name":"known-fake"`) {
			t.Errorf("%s's verdict as JSON %s", id, b)
		}
		if h := w.get("handins/" + id); h["verified"] != nil {
			t.Errorf("%s is verified: %v", id, h)
		}
	}
	for _, id := range []string{"right2", "other"} {
		if v := w.get("verdicts/" + id); v["outcome"] != "pass" {
			t.Errorf("%s's verdict %v", id, v)
		}
	}
	// One that the hidden tests catch needs no other reason to fail.
	v := w.get("verdicts/fooled")
	if passed, _ := checks(t, v); v["outcome"] != "fail" || passed[problems.GateHoldout] || len(passed) != 7 {
		t.Errorf("fooled's verdict %v", v)
	}
	if run := w.get("holdoutRuns/t1-" + pin[:16] + "-1"); run["handin"] != "hidden" || run["passed"] != true {
		t.Errorf("the hidden tests' first run %v", run)
	}
	if run := w.get("holdoutRuns/t1-" + pin[:16] + "-2"); run["handin"] != "other" {
		t.Errorf("the hidden tests' second run %v", run)
	}

	// A check executor from before changes had ids gives none, to a card's
	// fakes or to a hand-in. Then nothing says that they are the same.
	w.runner.after = func(res Result) { res.Verdict.Patch.ChangeID = "" }
	fourth := strings.Replace(first, "timeout: 2m", "timeout: 4m", 1)
	w.spec("t2", "s2c", fourth)
	w.lockAccepting("t2", "s2c", fourth, sha("another change"), "")
	w.handin(alice, "nameless", "t2", fourth, pr(1), 17)
	w.once(1)
	if v := w.get("verdicts/nameless"); v["outcome"] != "pass" {
		t.Errorf("nameless's verdict %v", v)
	}
}

// A hand-in that makes the change of one which passed on the same spec, and
// which a person turned down since, fails with their reason. The same change
// on another version of the spec is judged by that version's tests, unless those
// only add to the ones that it passed before: its fault is still there.
func TestCheckerRefusesRejectedChanges(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: fakeDouble, 3: otherRight})
	w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "Double again", "contentHash": sha("t2"),
		"status": "open", "createdAt": w.stamp(0)}))
	body := specBody("t2", "")
	next := strings.Replace(body, "timeout: 2m", "timeout: 3m", 1)
	w.spec("t2", "s2", body)
	w.lock("t2", "s2", body)
	reject := func(id string) {
		t.Helper()
		w.write(olivia, create("rejections/"+id, map[string]any{"problem": "p1", "task": "t2", "handin": id, "specHash": sha(body),
			"by": "olivia", "reason": "it only suits the tests", "createdAt": w.stamp(20)}))
	}
	outcome := func(id, want string) map[string]any {
		t.Helper()
		w.once(1)
		v := w.get("verdicts/" + id)
		if v["outcome"] != want {
			t.Fatalf("%s's verdict %v, want a %s", id, v, want)
		}
		return v
	}
	// A verdict from before changes had ids names none, so turning its
	// hand-in down says nothing of the next one, whose verdict may have
	// none either.
	w.runner.after = func(res Result) { res.Verdict.Patch.ChangeID = "" }
	w.handin(alice, "nameless", "t2", body, pr(2), 8)
	outcome("nameless", "pass")
	reject("nameless")
	w.handin(alice, "another", "t2", body, pr(3), 9)
	outcome("another", "pass")
	w.runner.after = nil
	// Whoever made it took it back, which is no judgment on the change.
	w.handin(alice, "hers", "t2", body, pr(3), 10)
	outcome("hers", "pass")
	w.write(alice, create("rejections/hers", map[string]any{"problem": "p1", "task": "t2", "handin": "hers", "specHash": sha(body),
		"takenBack": true, "reason": "its docs are wrong", "createdAt": w.stamp(20)}))
	w.handin(alice, "hers again", "t2", body, pr(3), 11)
	outcome("hers again", "pass")
	w.handin(alice, "fake", "t2", body, pr(2), 11)
	outcome("fake", "pass")
	reject("fake")

	w.handin(bob, "copied", "t2", body, pr(2), 21)
	passed, detail := checks(t, outcome("copied", "fail"))
	if len(passed) != 7 || passed[CheckKnownFake] || detail[CheckKnownFake] != "a person turned this change down after it had passed: it only suits the tests" {
		t.Fatalf("copied's checks %v, %v", passed, detail)
	}
	w.handin(bob, "right", "t2", body, pr(1), 22)
	outcome("right", "pass")
	w.spec("t2", "s2b", next)
	w.lock("t2", "s2b", next)
	w.handin(alice, "later", "t2", next, pr(2), 23)
	outcome("later", "pass")

	w.write(olivia, update("problems/p1", map[string]any{"lockAfterAttacks": 2}))
	adds := strings.Replace(body, "timeout: 2m", "timeout: 4m", 1)
	w.write(deskToken, create("specs/s2c", map[string]any{"problem": "p1", "task": "t2", "hash": sha(adds), "agent": codex.Agent, "model": codex.Model,
		"body": adds, "files": map[string]any{"tests/double_test.go": lockedTest}, "against": "another", "adds": "s2", "createdAt": w.stamp(24)}))
	w.lock("t2", "s2c", adds)
	w.handin(bob, "once more", "t2", adds, pr(2), 25)
	if _, detail := checks(t, outcome("once more", "fail")); detail[CheckKnownFake] != "a person turned this change down after it had passed: it only suits the tests" {
		t.Fatalf("on tests that add to those, its checks are %v", detail)
	}
	w.handin(alice, "right again", "t2", adds, pr(1), 26)
	outcome("right again", "pass")
}
