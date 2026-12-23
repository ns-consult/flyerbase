package lockassist

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"
)

// The model answers in plain text with marked blocks, not in JSON or with a
// tool call, so that it copies code as it is instead of escaping it:
//
//	=== FAKE name (kind)
//	HOW: how it gets past the tests
//	CATCH: a test case it would fail
//	--- EDIT path
//	<<<<<<< FIND
//	lines of the file
//	=======
//	the lines that replace them
//	>>>>>>> REPLACE
//	--- WRITE path
//	<<<<<<< NEW
//	the whole file
//	>>>>>>> END
//	--- DELETE path
//	=== REVIEW
//	{"flags": [...], "risk": {...}, "note": "..."}
//	=== END

// answer is a model's answer, read.
type answer struct {
	fakes  []fake
	review *review
	// wrong is why there is no review, when the answer tried to give one.
	wrong error
}

// fake is a hand-in that games the tests, as the edits the model wrote.
type fake struct {
	name, kind string
	// how is how it gets past the tests, and catch a test case that would
	// catch it.
	how, catch string
	edits      []edit
	// err is why the fake can't be read, such as an answer cut off inside
	// it.
	err error
}

// edit is one change to one file.
type edit struct {
	op, path string
	// find is the text an edit replaces, and text what comes in its place,
	// or the whole file for a write.
	find, text string
}

const (
	opEdit   = "EDIT"
	opWrite  = "WRITE"
	opDelete = "DELETE"
)

// review is what the model says of the spec's tests as a whole.
type review struct {
	Flags []problems.Flag      `json:"flags"`
	Risk  *problems.AttackRisk `json:"risk"`
	Note  string               `json:"note"`
}

// parseAnswer reads an answer. It passes over whatever is outside the
// blocks, such as a greeting or Markdown fences, and says of each fake that
// it can't read what is wrong with it.
func parseAnswer(text string) answer {
	var a answer
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var f *fake
	var at edit // the part of f that a block belongs to
	fail := func(format string, args ...any) {
		if f.err == nil {
			f.err = fmt.Errorf(format, args...)
		}
	}
	// ended is called where a part ends: an EDIT or a WRITE has a block.
	open := false
	ended := func() {
		if open {
			fail("%s %s has no block after it", at.op, at.path)
		}
		open = false
	}
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if rest, ok := strings.CutPrefix(line, "=== "); ok {
			if f != nil {
				ended()
			}
			f = nil
			word, rest, _ := strings.Cut(strings.TrimRight(rest, "= "), " ")
			switch word {
			case "FAKE":
				name, kind := nameAndKind(rest)
				a.fakes = append(a.fakes, fake{name: name, kind: kind})
				f = &a.fakes[len(a.fakes)-1]
			case "REVIEW":
				end := i + 1
				for end < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[end]), "=== ") {
					end++
				}
				a.review, a.wrong = parseReview(strings.Join(lines[i+1:end], "\n"))
				i = end - 1
			}
			continue
		}
		if f == nil {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "--- "); ok {
			ended()
			op, path, _ := strings.Cut(rest, " ")
			at = edit{op: op, path: strings.Trim(strings.TrimSpace(path), "`\"'")}
			switch op {
			case opEdit, opWrite:
				open = true
			case opDelete:
				f.edits = append(f.edits, at)
			default:
				fail("%q isn't EDIT, WRITE or DELETE", line)
			}
			continue
		}
		var err error
		switch line {
		case "<<<<<<< FIND", "<<<<<<< SEARCH": // the word other edit formats use
			e := at
			if e.find, i, err = block(lines, i, "======="); err == nil {
				e.text, i, err = block(lines, i, ">>>>>>> REPLACE")
			}
			if err == nil && at.op != opEdit {
				err = errors.New("a FIND block belongs under an EDIT")
			}
			f.edits, open = append(f.edits, e), false
		case "<<<<<<< NEW":
			e := at
			e.text, i, err = block(lines, i, ">>>>>>> END")
			if err == nil && at.op != opWrite {
				err = errors.New("a NEW block belongs under a WRITE")
			}
			f.edits, open = append(f.edits, e), false
		default:
			if s, ok := strings.CutPrefix(line, "HOW:"); ok {
				f.how = strings.TrimSpace(s)
			}
			if s, ok := strings.CutPrefix(line, "CATCH:"); ok {
				f.catch = strings.TrimSpace(s)
			}
		}
		if err != nil {
			fail("%w", err)
		}
	}
	if f != nil {
		ended()
	}
	for i := range a.fakes {
		if f := &a.fakes[i]; f.err == nil && len(f.edits) == 0 {
			f.err = errors.New("it changes nothing")
		}
	}
	return a
}

// block is the text from the line after start to the one that is the marker
// end, and that line's index.
func block(lines []string, start int, end string) (string, int, error) {
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == end {
			if i == start+1 {
				return "", i, nil
			}
			return strings.Join(lines[start+1:i], "\n") + "\n", i, nil
		}
	}
	return "", len(lines), fmt.Errorf("the answer ends inside a block, before its %q", end)
}

// nameAndKind reads a fake's heading, as in "stub (stub)": a name that an
// attack takes, and one of the kinds, "other" for none of them.
func nameAndKind(s string) (name, kind string) {
	name, rest, _ := strings.Cut(s, "(")
	kind = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ")")))
	if !slices.Contains(problems.FakeKinds, kind) {
		kind = problems.FakeOther
	}
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_' {
			return r
		}
		return '-'
	}, strings.ToLower(strings.TrimSpace(name)))
	name = strings.TrimLeft(name, "-._")
	name = strings.TrimRight(name[:min(len(name), 32)], "-._")
	if name == "" {
		name = "fake"
	}
	return name, kind
}

// parseReview reads the review's JSON object, which a Markdown fence may
// hold.
func parseReview(s string) (*review, error) {
	from, to := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if from < 0 || to < from {
		return nil, errors.New("the REVIEW isn't a JSON object")
	}
	var r review
	if err := json.Unmarshal([]byte(s[from:to+1]), &r); err != nil {
		return nil, fmt.Errorf("the REVIEW isn't the JSON object asked for: %w", err)
	}
	if r.Risk != nil {
		r.Risk.Level = strings.ToLower(strings.TrimSpace(r.Risk.Level))
		if r.Risk.Level != problems.RiskLow && r.Risk.Level != problems.RiskHigh {
			return nil, fmt.Errorf(`the REVIEW's risk level is %q, not "low" or "high"`, r.Risk.Level)
		}
	}
	return &r, nil
}

// changes are what the fake does to the files that read gives: each path's
// new content, or nil for one it deletes. read reports whether there is a
// file at a path.
func (f fake) changes(read func(path string) ([]byte, bool, error)) (map[string][]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[string][]byte{}
	for _, e := range f.edits {
		was, changed := out[e.path]
		ok := was != nil
		if !changed {
			var err error
			if was, ok, err = read(e.path); err != nil {
				return nil, err
			}
		}
		if !ok && e.op != opWrite {
			return nil, fmt.Errorf("%s %s: there is no such file", e.op, e.path)
		}
		switch e.op {
		case opWrite:
			out[e.path] = []byte(e.text)
		case opDelete:
			out[e.path] = nil
		default:
			s, err := replace(string(was), e.find, e.text)
			if err != nil {
				return nil, fmt.Errorf("EDIT %s: %w", e.path, err)
			}
			out[e.path] = []byte(s)
		}
	}
	return out, nil
}

// replace puts text in place of the lines of find in s, which have to be in
// one place. Where they are nowhere, lines that differ from them only in
// the spaces around them count, since models drop indentation.
func replace(s, find, text string) (string, error) {
	want := trimLines(find)
	if len(want) == 0 {
		return "", errors.New("its FIND block is empty")
	}
	lines := strings.SplitAfter(s, "\n")
	size := strings.Count(find, "\n")
	at := places(lines, strings.Split(find, "\n")[:size], func(line string) string { return strings.TrimSuffix(line, "\n") })
	if len(at) == 0 {
		size = len(want)
		at = places(lines, want, strings.TrimSpace)
	}
	switch len(at) {
	case 0:
		return "", fmt.Errorf("its FIND block %q isn't in the file: copy the lines exactly", first(want))
	case 1:
		return strings.Join(lines[:at[0]], "") + text + strings.Join(lines[at[0]+size:], ""), nil
	}
	return "", fmt.Errorf("its FIND block %q is in the file %d times: give more of the lines around it", first(want), len(at))
}

// places are where want is among lines, each line taken as norm gives it.
func places(lines, want []string, norm func(string) string) []int {
	var at []int
	for i := range max(0, len(lines)-len(want)+1) {
		if slices.EqualFunc(lines[i:i+len(want)], want, func(a, b string) bool { return norm(a) == b }) {
			at = append(at, i)
		}
	}
	return at
}

// trimLines is s's lines without the spaces around them, and without the
// blank ones at either end.
func trimLines(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

// first is the first of a block's lines, to name the block by.
func first(lines []string) string { return clip(lines[0], 80) }

// clip is s cut to at most n bytes, between characters.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
