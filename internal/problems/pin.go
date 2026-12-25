package problems

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Pin puts the hash of each test file that a spec names into its spec file, for
// whoever is still writing them, and leaves everything else in it as it is. It
// says which ones it had to change. The rest of the spec needn't be right yet.
func Pin(file string) ([]string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%w %s: %w", ErrSpec, file, err)
	}
	files := &doc
	if len(doc.Content) > 0 {
		files = doc.Content[0]
	}
	for _, name := range []string{"spec", "tests", "files"} {
		files = fieldOf(files, name)
	}
	if files == nil || files.Kind != yaml.SequenceNode || len(files.Content) == 0 {
		return nil, fmt.Errorf("%w %s: spec.tests.files names no test files to pin", ErrSpec, file)
	}
	var pinned []string
	for i := len(files.Content) - 1; i >= 0; i-- { // the last one first, so that the others stay where they are
		wrong := func(err error) error { return fmt.Errorf("%w %s: spec.tests.files[%d]: %w", ErrSpec, file, i, err) }
		source := fieldOf(files.Content[i], "source")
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
		sum := sha256.Sum256(test)
		hash := hex.EncodeToString(sum[:])
		pin := fieldOf(files.Content[i], "sha256")
		switch {
		case pin == nil:
			return nil, wrong(errors.New("it has no sha256: add one, with nothing in it"))
		case pin.Value == hash:
			continue
		}
		if b, err = putPin(b, pin, hash); err != nil {
			return nil, wrong(err)
		}
		pinned = slices.Insert(pinned, 0, source.Value)
	}
	if len(pinned) == 0 {
		return nil, nil
	}
	return pinned, os.WriteFile(file, b, 0o644)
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
