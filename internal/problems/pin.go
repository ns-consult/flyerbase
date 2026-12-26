package problems

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Pin puts the hash of each test file that a spec names into its spec file, for
// whoever is still writing them, and leaves everything else in it as it is. Where a
// test file takes the place of one that the repository has, that one's hash goes there
// too: base is the commit to look at, or else the spec's own base, or HEAD. It says
// which hashes it had to change. The rest of the spec needn't be right yet.
func (c Checker) Pin(ctx context.Context, repo, base, file string) ([]string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrSpec, file, err)
	}
	spec := &doc
	if len(doc.Content) > 0 {
		spec = doc.Content[0]
	}
	spec = fieldOf(spec, "spec")
	files := fieldOf(fieldOf(spec, "tests"), "files")
	if files == nil || files.Kind != yaml.SequenceNode || len(files.Content) == 0 {
		return nil, fmt.Errorf("%w %s: spec.tests.files names no test files to pin", ErrSpec, file)
	}
	if own := fieldOf(spec, "base"); base == "" && own != nil {
		base = own.Value
	}
	type pin struct {
		value *yaml.Node
		hash  string
	}
	var pins []pin
	var pinned []string
	for i, f := range files.Content {
		wrong := func(err error) error { return fmt.Errorf("%w %s: spec.tests.files[%d]: %w", ErrSpec, file, i, err) }
		put := func(value *yaml.Node, content []byte, what string) {
			if hash := sha256Of(content); value.Value != hash {
				pins, pinned = append(pins, pin{value, hash}), append(pinned, what)
			}
		}
		source, sum := fieldOf(f, "source"), fieldOf(f, "sha256")
		if source == nil {
			return nil, wrong(errors.New("it has no source: say where the test file is, relative to the spec file"))
		}
		if err := checkRepoPath(source.Value); err != nil {
			return nil, wrong(fmt.Errorf("source: %w", err))
		}
		test, err := os.ReadFile(filepath.Join(filepath.Dir(file), filepath.FromSlash(source.Value)))
		if err != nil {
			return nil, wrong(err)
		}
		if sum == nil {
			return nil, wrong(errors.New("it has no sha256: add one, with nothing in it"))
		}
		put(sum, test, source.Value)
		if was := fieldOf(f, "replaces"); was != nil {
			p := ""
			if at := fieldOf(f, "path"); at != nil {
				p = at.Value
			}
			there, err := c.toReplace(ctx, repo, firstOf(base, "HEAD"), p)
			if err != nil {
				return nil, wrong(fmt.Errorf("replaces: %w", err))
			}
			put(was, there, p+" as the repository has it")
		}
	}
	// The last one first, so that the others stay where they are.
	slices.SortFunc(pins, func(x, y pin) int {
		return cmp.Or(cmp.Compare(y.value.Line, x.value.Line), cmp.Compare(y.value.Column, x.value.Column))
	})
	for _, p := range pins {
		if b, err = putPin(b, p.value, p.hash); err != nil {
			return nil, fmt.Errorf("%w %s: %w", ErrSpec, file, err)
		}
	}
	if len(pins) == 0 {
		return nil, nil
	}
	return pinned, os.WriteFile(file, b, 0o644)
}

// toReplace is the file that a commit of repo has at p.
func (c Checker) toReplace(ctx context.Context, repo, rev, p string) ([]byte, error) {
	if err := checkRepoPath(p); err != nil {
		return nil, fmt.Errorf("path: %w", err)
	}
	commit, err := c.commit(ctx, repo, rev)
	if err != nil {
		return nil, fmt.Errorf("%s is %w", rev, err)
	}
	f, err := c.fileAt(ctx, repo, commit, p)
	if err == nil && (f.gone || f.other) {
		err = fmt.Errorf("the repository has no file at %s at commit %s", p, short(commit))
	}
	return f.content, err
}

// fieldOf is the value of a YAML mapping's field, or nil. Anything else than a
// mapping has none.
func fieldOf(n *yaml.Node, name string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			return n.Content[i+1]
		}
	}
	return nil
}

// putPin puts hash in place of a value in a spec file, and keeps the quotes
// around it, if it has any.
func putPin(b []byte, value *yaml.Node, hash string) ([]byte, error) {
	at, there := offsetOf(b, value.Line, value.Column)
	put := hash
	switch {
	case value.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0:
		at++
	case value.Value == "": // nothing, right behind the colon
		put = " " + hash
	}
	if !there || value.Kind != yaml.ScalarNode || !bytes.HasPrefix(b[at:], []byte(value.Value)) {
		return nil, fmt.Errorf("can't put its sha256 in line %d: write %s there", value.Line, hash)
	}
	return slices.Concat(b[:at], []byte(put), b[at+len(value.Value):]), nil
}

// offsetOf is where a line's column starts in b, both counted from 1 and the
// column in characters, if b has it.
func offsetOf(b []byte, line, column int) (int, bool) {
	at := 0
	for ; line > 1; line-- {
		n := bytes.IndexByte(b[at:], '\n')
		if n < 0 {
			return 0, false
		}
		at += n + 1
	}
	for ; column > 1; column-- {
		_, n := utf8.DecodeRune(b[at:])
		if n == 0 {
			return 0, false
		}
		at += n
	}
	return at, true
}
