package problems

import (
	"slices"
	"strings"
	"testing"
)

const addStory = `problem:
- You add 1 and 2.
- The answer is less than nothing.
before:
- line: $ add <1> 2
- line: "-1"
  mark: "-1"
  look: Less than nothing.
after:
- line: $ add <1> 2
- line: "3"
  look: The sum.
`

func withStory(story string) func(*Task) {
	return func(x *Task) {
		x.Metadata.Labels = map[string]string{"story": story}
		x.Spec.Demo = &Demo{Watch: "The sum.", Package: "./calc", Test: "TestAdd"}
	}
}

func TestLoadStory(t *testing.T) {
	task := validTask()
	withStory(addStory)(&task)
	l, err := Load(writeSpec(t, task, nil))
	if err != nil || l.Story == nil || len(l.Story.Before) != 2 || l.Story.Before[1] != (StoryLine{Line: "-1", Mark: "-1", Look: "Less than nothing."}) {
		t.Fatalf("it has %+v, %v", l.Story, err)
	}
	five := strings.Repeat("- {line: a, look: b}\n", 3) + strings.Repeat("- line: a\n", 2)
	most := "problem: [" + strings.Repeat("é", storySays) + ", b]\nbefore:\n" + five + "after:\n" + five
	withStory(most)(&task)
	if _, err := Load(writeSpec(t, task, nil)); err != nil {
		t.Errorf("the longest one: %v", err)
	}
	for want, story := range map[string]string{
		"unknown field":            "problem: [a]\nafter: [{line: a}]\ncommand: x",
		"problem has 0 sentences":  "after: [{line: a}]",
		"problem has 3 sentences":  "problem: [a, b, c]\nafter: [{line: a}]",
		"problem[0] is empty":      "problem: ['']\nafter: [{line: a}]",
		"problem[0] is 121":        "problem: [" + strings.Repeat("é", storySays+1) + "]\nafter: [{line: a}]",
		"after is empty":           "problem: [a]\nbefore: [{line: a}]",
		"after has 6 lines":        "problem: [a]\nafter:\n" + strings.Repeat("- line: a\n", 6),
		"before[0].line is empty":  "problem: [a]\nbefore: [{look: a}]\nafter: [{line: a}]",
		"after[0].line is 101":     "problem: [a]\nafter: [{line: " + strings.Repeat("a", storyLine+1) + "}]",
		`after[0].line "a\nb"`:     "problem: [a]\nafter: [{line: \"a\\nb\"}]",
		"after[0].look is 121":     "problem: [a]\nafter: [{line: a, look: " + strings.Repeat("a", storySays+1) + "}]",
		`mark "b" isn't in`:        "problem: [a]\nafter: [{line: a, mark: b, look: c}]",
		"mark has no look":         "problem: [a]\nafter: [{line: a, mark: a}]",
		"has a look at 4 lines":    "problem: [a]\nafter:\n" + strings.Repeat("- {line: a, look: b}\n", 4),
		"metadata.labels.story: e": "problem: [",
	} {
		task := validTask()
		withStory(story)(&task)
		if _, err := Load(writeSpec(t, task, nil)); err == nil || !strings.Contains(err.Error(), "metadata.labels.story") || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, have %v", want, err)
		}
	}
	task.Spec.Demo = nil
	if _, err := Load(writeSpec(t, task, nil)); err == nil || !strings.Contains(err.Error(), "no spec.demo") {
		t.Errorf("a story without a demo: %v", err)
	}
}

func TestStoryHoldsFor(t *testing.T) {
	lines := func(ls ...string) (out []StoryLine) {
		for _, l := range ls {
			out = append(out, StoryLine{Line: l})
		}
		return out
	}
	fails, passes := &Shown{Result: "fail", Printed: "$ add 1 2\n  -1"}, &Shown{Result: "pass", Printed: "$ add 1 2\n  3\n$ add 1 2\n  3"}
	noBuild := &Shown{Result: "build-failed"}
	for name, c := range map[string]struct {
		s             *Story
		before, after *Shown
		want          bool
	}{
		"both printed":           {&Story{Before: lines("add 1 2", "-1"), After: lines("$ add", "3")}, fails, passes, true},
		"a line twice":           {&Story{Before: lines("-1"), After: lines("3", "3")}, fails, passes, true},
		"a line three times":     {&Story{Before: lines("-1"), After: lines("3", "3", "3")}, fails, passes, false},
		"nothing before":         {&Story{After: lines("3")}, noBuild, passes, true},
		"silent about before":    {&Story{After: lines("3")}, fails, passes, false},
		"before made up":         {&Story{Before: lines("404"), After: lines("3")}, fails, passes, false},
		"before where no build":  {&Story{Before: lines("-1"), After: lines("3")}, noBuild, passes, false},
		"after made up":          {&Story{Before: lines("-1"), After: lines("4")}, fails, passes, false},
		"in another order":       {&Story{Before: lines("-1", "$ add"), After: lines("3")}, fails, passes, false},
		"a check that failed":    {&Story{Before: lines("-1"), After: lines("-1")}, fails, fails, false},
		"before that nobody has": {&Story{After: lines("3")}, nil, passes, false},
		"after that nobody has":  {&Story{Before: lines("-1"), After: lines("3")}, fails, nil, false},
		"no story":               {nil, fails, passes, false},
	} {
		if got := c.s.HoldsFor(c.before, c.after); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A story that shows what wasn't printed is said to its writer, and keeps nobody from
// locking the spec.
func TestStoryOffBase(t *testing.T) {
	t.Parallel()
	task := mappedTask()
	withStory(addStory)(&task)
	task.Spec.Demo.Test = "TestPrints"
	task.Spec.Tests.Files[0].SHA256 = sum(lockedDemos)
	task.Spec.Tests.MustPass[0].Tests = []string{"TestPrints", "ExampleAdd", "ExampleAdd_two", "TestLogs", "TestSilent", "TestLong", "TestWide"}
	f := newFixture(t, task, map[string]string{"tests/add_test.go": lockedDemos})
	off := FindStoryOff + " ./calc TestPrints"
	if card := f.specCheck(SpecInput{Runs: 1}); !card.Lockable || slices.Contains(kinds(card), off) {
		t.Errorf("lockable: %v, %v", card.Lockable, kinds(card))
	}
	for name, before := range map[string][]StoryLine{"a line that isn't there": {{Line: "-3"}}, "no line": nil} {
		s := f.spec
		s.Story = &Story{Problem: s.Story.Problem, Before: before, After: s.Story.After}
		if card := f.specCheck(SpecInput{Spec: s, Runs: 1}); !card.Lockable || !slices.Contains(kinds(card), off) {
			t.Errorf("%s: lockable: %v, %v", name, card.Lockable, kinds(card))
		}
	}
}
