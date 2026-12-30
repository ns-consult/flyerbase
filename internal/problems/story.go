package problems

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Story is a demo told so that somebody can watch it without knowing the item: whose
// problem it is, and the few printed lines that show it, before and after the change. It
// holds no output of its own: a line that wasn't printed makes it no story.
type Story struct {
	// Problem says in one or two sentences what went wrong for somebody.
	Problem []string `json:"problem"`
	// Before and After are lines of what the demo printed on the base, and with the
	// change, in the order that they were printed.
	Before []StoryLine `json:"before,omitempty"`
	After  []StoryLine `json:"after"`
}

// StoryLine is a printed line, or a piece of one, and what to see in it.
type StoryLine struct {
	Line string `json:"line"`
	// Look says what the line means, and Mark is the words in it that say so.
	Look string `json:"look,omitempty"`
	Mark string `json:"mark,omitempty"`
}

// storyLabel is the label of a spec that holds its story, as text. A field of its own would
// make every program that is older than stories refuse the spec, and those are on the
// machines of whoever takes part.
const storyLabel = "story"

// loadStory reads the story from the spec's label, if it has one.
func (l *Loaded) loadStory() error {
	text, ok := l.Metadata.Labels[storyLabel]
	if !ok {
		return nil
	}
	if l.Spec.Demo == nil {
		return errors.New("metadata.labels.story: there is no spec.demo that it could tell")
	}
	var s Story
	if err := yaml.UnmarshalStrict([]byte(text), &s); err != nil {
		return fmt.Errorf("metadata.labels.story: %w", err)
	}
	if err := s.check(); err != nil {
		return fmt.Errorf("metadata.labels.%w", err)
	}
	l.Story = &s
	return nil
}

// What fits on a screen that somebody watches for a few seconds.
const (
	storyProblem = 2
	storyLines   = 5
	storyLooks   = 3
	storyLine    = 100
	storySays    = 120
)

// check refuses a story that couldn't be shown, whatever the demo prints.
func (s *Story) check() error {
	if n := len(s.Problem); n == 0 || n > storyProblem {
		return fmt.Errorf("story.problem has %d sentences: say in one or two what went wrong for somebody", n)
	}
	for i, p := range s.Problem {
		if p == "" {
			return fmt.Errorf("story.problem[%d] is empty", i)
		}
		if err := checkField(fmt.Sprintf("story.problem[%d]", i), p, storySays); err != nil {
			return err
		}
	}
	if len(s.After) == 0 {
		return errors.New("story.after is empty: name the printed lines that show the change")
	}
	for _, side := range []struct {
		name  string
		lines []StoryLine
	}{{"before", s.Before}, {"after", s.After}} {
		field, looks := "story."+side.name, 0
		if n := len(side.lines); n > storyLines {
			return fmt.Errorf("%s has %d lines: pick the %d that matter most", field, n, storyLines)
		}
		for i, l := range side.lines {
			at := fmt.Sprintf("%s[%d]", field, i)
			if l.Line == "" {
				return fmt.Errorf("%s.line is empty", at)
			}
			if err := checkField(at+".line", l.Line, storyLine); err != nil {
				return err
			}
			if err := checkField(at+".look", l.Look, storySays); err != nil {
				return err
			}
			if !strings.Contains(l.Line, l.Mark) {
				return fmt.Errorf("%s.mark %q isn't in its line", at, l.Mark)
			}
			if l.Mark != "" && l.Look == "" {
				return fmt.Errorf("%s.mark has no look: say what the words mean", at)
			}
			if l.Look != "" {
				looks++
			}
		}
		if looks > storyLooks {
			return fmt.Errorf("%s has a look at %d lines: keep it to %d", field, looks, storyLooks)
		}
	}
	return nil
}

// says is every sentence of the story, which its writer has to fill in.
func (s *Story) says() []string {
	out := slices.Clone(s.Problem)
	for _, l := range slices.Concat(s.Before, s.After) {
		out = append(out, l.Line, l.Look)
	}
	return out
}

// Unprinted is the first of the lines that a demo's run didn't print after the ones
// before it, or "" if it printed them all.
func Unprinted(lines []StoryLine, s *Shown) string {
	var printed []string
	if s != nil {
		printed = strings.Split(s.Printed, "\n")
	}
	for _, l := range lines {
		i := slices.IndexFunc(printed, func(p string) bool { return strings.Contains(p, l.Line) })
		if i < 0 {
			return l.Line
		}
		printed = printed[i+1:]
	}
	return ""
}

// HoldsFor reports whether the demo's two runs printed what the story says they did. One
// that says nothing of before holds only if there was nothing to print.
func (s *Story) HoldsFor(before, after *Shown) bool {
	return s != nil && before != nil && after != nil && after.Result == "pass" && (len(s.Before) > 0 || before.Printed == "") &&
		Unprinted(s.Before, before) == "" && Unprinted(s.After, after) == ""
}

// offBase is what is wrong with the story, given what the demo printed on the base, or nil.
func (l Loaded) offBase(base *Shown) *Finding {
	d := l.Spec.Demo
	if l.Story == nil || base == nil {
		return nil
	}
	f := &Finding{Kind: FindStoryOff, Subject: d.Package + " " + d.Test, Fix: "Copy the lines from what the demo prints on the base, in the order that it prints them. As it is, the story isn't shown, and the demo is."}
	switch no := Unprinted(l.Story.Before, base); {
	case no != "":
		f.Detail = fmt.Sprintf("The demo's story shows %q before the change, and the demo doesn't print that on the base, or not in that order.", no)
	case len(l.Story.Before) == 0 && base.Printed != "":
		f.Detail = "The demo's story has no line from before the change, and the demo prints some on the base."
	default:
		return nil
	}
	return f
}
