package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// splitTasks are the tasks of the stand-in desk's problem split: s0 is made in four parts,
// of which s1 is done, alice works on s2, and s4 is made in parts itself. s6 was one. s8 is
// closed, and so is its only part. s7 waits for a yes to two.
func splitTasks() []desk.TaskStatus {
	return []desk.TaskStatus{
		{Task: "s0", Title: "Read \x1b[2Jlogs", Wants: "They are read.", State: desk.StateInParts, Parts: []string{"s1", "s2", "s3\x1b", "s4"},
			Split: &desk.Split{Parts: []problems.Part{{Title: "One", Wants: "It is one."}, {Title: "Two", Wants: "It is two."}}, Agreed: &desk.Agreed{Holder: "olivia"}}},
		{Task: "s1", Title: "One", State: desk.StateMerged, PartOf: "s0"},
		{Task: "s2", Title: "Two \x1b", State: desk.StateLeased, PartOf: "s0", Holder: &desk.Holder{Holder: "alice", Model: "claude-opus-5", Seat: desk.SeatOwn}},
		{Task: "s3\x1b", Title: "Three", State: desk.StateNoLock, PartOf: "s0", After: []string{"s1", "s2"}, WaitsFor: []string{"s2"}},
		{Task: "s4", Title: "Four", State: desk.StateInParts, PartOf: "s0", After: []string{"s2", "s3\x1b"}, WaitsFor: []string{"s2", "s3\x1b"}, Parts: []string{"s5"}},
		{Task: "s5", Title: "Five", State: desk.StateNoLock, PartOf: "s4", WaitsFor: []string{"s2", "s3\x1b"}},
		{Task: "s6", Title: "Six", State: desk.StateClosed, PartOf: "s0"},
		{Task: "s7", Title: "Seven\x1b", State: desk.StateNoLock, Split: &desk.Split{Parts: []problems.Part{
			{Title: "Read\x1b it", Wants: "It is read.\nAll of it.\x1b\n"}, {Title: "Show it", Wants: "It is shown."}, {Title: "Print it", Wants: "It is printed.", After: []int{1, 2}},
		}}},
		{Task: "s8", Title: "Eight", State: desk.StateClosed},
		{Task: "s9", Title: "Nine", State: desk.StateClosed, PartOf: "s8"},
	}
}

// An agent names the parts of an item in a file, as it gives that back.
func TestDeskReleaseInParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	const list = "- title: Read one\n  wants: It is read.\n- title: Show it\n  wants: It is shown.\n  after: [1]\n"
	parts := []problems.Part{{Title: "Read one", Wants: "It is read."}, {Title: "Show it", Wants: "It is shown.", After: []int{1}}}
	const says = "Gave task a0 back. Question pilot-1 on its problem's board asks whether to make it in these 2 parts. With a yes, each is a task of its own. " +
		"Any other answer comes to you with a later command, and to whoever writes its tests.\n"
	for _, args := range [][]string{{"-parts", w.file("parts.yaml", list)}, {"-parts", "-", "-why", "too_big"}} {
		out, _, err := w.runIn(list, append([]string{"release", "-task", "a0", "-note", "It is a lot.", "-tokens", "77"}, args...)...)
		if err != nil || out != says {
			t.Fatalf("%q: %v, printed %q, want %q", args, err, out, says)
		}
		if got := w.lastCall().in; !reflect.DeepEqual(got, desk.ReleaseIn{Task: "a0", Why: desk.WhyTooBig, Note: "It is a lot.", Parts: parts, Tokens: 77}) {
			t.Fatalf("%q: the desk got %+v", args, got)
		}
	}

	n := w.count(desk.ToolRelease)
	one := w.file("one.yaml", "- title: Read one\n  wants: It is read.\n")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-parts", one}, one + ": parts: an item is made in 2 parts at least"},
		{[]string{"-parts", one, "-why", "unclear"}, "-parts goes with -why too_big: leave one of them out"},
		{[]string{"-parts", one + ".not"}, "open " + one + ".not: no such file or directory"},
		{nil, "-why is required"},
	} {
		if out, _, err := w.run(append([]string{"release", "-task", "a0"}, c.args...)...); err == nil || err.Error() != c.want || out != "" {
			t.Errorf("%q: %v, printed %q; want %q", c.args, err, out, c.want)
		}
	}
	if w.count(desk.ToolRelease) != n {
		t.Error("the desk was asked all the same")
	}
}

// Whoever says yes to an item's parts reads which tasks those are now.
func TestDeskSaysYesToParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	olivia := w.userToken("olivia")
	const parts = " Task s0 is made in 3 parts now, and each is a task of its own: s1, s2 and s3\uFFFD.\n"
	for text, want := range map[string]string{
		"yes":   "Answered question too-big, as note n-7\uFFFD." + parts,
		"again": "It is on the board of problem split already, as note n-7\uFFFD." + parts,
	} {
		if out := w.must("say", "-problem", "split", "-answers", "too-big", "-text", text, "-token-file", olivia); out != want {
			t.Errorf("%q prints %q, want %q", text, out, want)
		}
	}
}

// The list of tasks says where the parts of an item stand, and which wait for others. The
// list of changes says what each is a part of.
func TestDeskShowsParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	out := w.must("tasks", "-problem", "split")
	if want := "\nToo big for one change, so made in parts:\n" +
		"  s0  Read \uFFFD[2Jlogs\n      s1: merged\n      s2: leased\n      s3\uFFFD: waits for s2\n      s4: waits for s2 and s3\uFFFD\n" +
		"  s4  Four\n      s5: waits for s2 and s3\uFFFD\n\nDoing now:\n"; !strings.Contains(out, want) {
		t.Errorf("the tasks\n%s\ndon't have\n%s", out, want)
	}
	if want := "\nTo be made in these parts, if somebody says yes:\n" +
		"  s7  Seven\uFFFD\n      1. Read\uFFFD it\n         It is read.\n         All of it.\uFFFD\n      2. Show it\n         It is shown.\n" +
		"      3. Print it (after 1 and 2)\n         It is printed.\n"; !strings.HasSuffix(out, want) {
		t.Errorf("the tasks\n%s\ndon't end with\n%s", out, want)
	}
	if want := "3 waiting for a lock, 1 leased, 2 made in parts, 1 merged, 3 closed."; !strings.Contains(out, want) {
		t.Errorf("the tasks\n%s\ndon't have\n%s", out, want)
	}
	if out := w.must("tasks", "-problem", "pilot"); strings.Contains(out, "in parts") || strings.Contains(out, "in these parts") {
		t.Errorf("without any parts:\n%s", out)
	}
	out = w.must("changes", "-problem", "split")
	for _, want := range []string{
		"\n  A part of Read \uFFFD[2Jlogs (s0), beside: Read one, Show \uFFFDit.\n  A part of Four (s4), beside: Five.\n",
		"\n  A part of Eight (s8).\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the changes\n%s\ndon't have\n%s", out, want)
		}
	}
}

// Whoever closes an item reads which of its parts go with it, and who has to stop.
func TestDeskCloseParts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env["FLYERBASE_TOKEN"] = strings.TrimSpace(readFile(t, w.userToken("olivia")))
	for _, c := range []struct {
		args       []string
		shows, out string
	}{
		{[]string{"-task", "s0"}, "Close task s0 of problem split as olivia:\n  Read \uFFFD[2Jlogs\n\n  They are read.\n\n  It is made in parts, and these go with it:\n" +
			"    s2  Two \uFFFD: leased. alice (own, claude-opus-5) works on it, and has to stop\n    s3\uFFFD  Three: waiting for a lock\n    s4  Four: made in parts\n    s5  Five: waiting for a lock\nClose it? [y/N] ",
			"Closed task s0, and with it s2, s3\uFFFD, s4 and s5. Nobody gets them any more. To open them again, use -open.\n"},
		{[]string{"-task", "s8", "-open"}, "Open task s8 of problem split as olivia:\n  Eight\n\n  It is made in parts, and these go with it:\n    s9  Nine: closed\nOpen it? [y/N] ",
			"Opened task s8, and with it s9. They go on from where they stood.\n"},
		{[]string{"-task", "s7"}, "Close task s7 of problem split as olivia:\n  Seven\uFFFD\nClose it? [y/N] ", "Closed task s7. Nobody gets it any more. To open it again, use -open.\n"},
	} {
		out, shown, err := w.runIn("y\n", append([]string{"close", "-problem", "split"}, c.args...)...)
		if err != nil || out != c.out || shown != c.shows {
			t.Errorf("%q: %v, printed %q, and showed\n%s\nwant %q and\n%s", c.args, err, out, shown, c.out, c.shows)
		}
	}
	if _, _, err := w.run("close", "-problem", "split", "-task", "nope", "-yes"); err == nil || errors.Is(err, errDeskRefused) {
		t.Errorf("a task that isn't there: %v", err)
	}
}
