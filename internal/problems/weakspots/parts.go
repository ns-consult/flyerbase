package weakspots

import (
	"context"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	"slices"
	"strings"
)

// maxParts is how many parts of a fix are left out in turn. Each has to be
// built.
const maxParts = 30

// withoutParts leaves out one part of the fix after the other, and reports
// those that no test misses. That is the wrong fix that is made most easily:
// one that forgets a place.
func (b *binaries) withoutParts(ctx context.Context, r *Report, mine, all []*suite) error {
	n := 0
	for _, s := range b.code {
		if len(b.parts[s.name]) == 0 {
			continue
		}
		var was []string // the file before the fix, unless that brings it
		if old, err := b.git(ctx, b.work, nil, "show", "HEAD:"+s.name); err == nil {
			was = slices.Collect(strings.Lines(string(old)))
		}
		now := slices.Collect(strings.Lines(string(s.src)))
		for _, p := range b.parts[s.name] {
			old, is := within(was, p.was), within(now, p.is)
			if sameCode(old, is) || n == maxParts {
				continue
			}
			n++
			src := strings.Join(slices.Concat(now[:p.is.from-1], []string{old}, now[p.is.from-1+p.is.n:]), "")
			overlay, err := b.workspace.overlay(fmt.Sprintf("part%d", n), map[string][]byte{s.name: []byte(src)})
			if err != nil {
				return err
			}
			without := &binaries{workspace: b.workspace, overlay: overlay, built: map[string]string{}}
			noticed, err := without.noticed(ctx, slices.Concat(mine, all))
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				continue // the rest of the fix needs this part to build
			}
			r.Tried++
			if !noticed {
				r.Mistakes = append(r.Mistakes, Mistake{Path: s.name, Line: p.is.from, Func: s.around(p.is), What: leftOut(old, is), Changed: true})
			}
		}
	}
	return nil
}

// noticed reports whether one of the suites fails when built anew with
// these. An error means that the code doesn't build.
func (b *binaries) noticed(ctx context.Context, in []*suite) (bool, error) {
	for _, s := range in {
		bin, err := b.build(ctx, s.pkg)
		if err != nil {
			return false, err
		}
		again := *s
		again.bin = bin
		if b.try(ctx, &again, nil) != nil {
			return true, nil
		}
	}
	return false, nil
}

// around is the function that lines are in, or "".
func (s *source) around(lines stretch) string {
	for _, d := range s.file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && s.line(fn.Pos()) <= lines.from && s.line(fn.End()) >= lines.from {
			return function(fn)
		}
	}
	return ""
}

func within(lines []string, s stretch) string {
	if s.n == 0 {
		return ""
	}
	return strings.Join(lines[s.from-1:s.from-1+s.n], "")
}

// leftOut says what the code does without a part of the fix.
func leftOut(was, is string) string {
	switch {
	case strings.TrimSpace(was) == "":
		return "leave out " + oneLine(is)
	case strings.TrimSpace(is) == "":
		return "keep " + oneLine(was)
	}
	return "stay as it was, " + oneLine(was)
}

// sameCode reports whether two pieces of code differ in nothing but spaces
// and comments.
func sameCode(a, b string) bool { return slices.Equal(words(a), words(b)) }

// words are a piece of code's tokens.
func words(code string) []string {
	set := token.NewFileSet()
	var s scanner.Scanner
	s.Init(set.AddFile("", -1, len(code)), []byte(code), func(token.Position, string) {}, 0)
	var out []string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		if tok != token.SEMICOLON || lit != "\n" {
			out = append(out, tok.String()+" "+lit)
		}
	}
}
