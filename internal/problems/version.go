package problems

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// Limits on a spec version as the desk keeps it. The first two are its
// contract's; the third keeps the whole document within the Data API's 1
// MiB request, with room for how JSON escapes source code.
const (
	MaxSpecBytes      = 64 << 10
	MaxTestFileBytes  = 256 << 10
	MaxTestFilesBytes = 512 << 10
)

// CheckVersion checks one version of a task's spec before the desk keeps
// it: the spec file and the locked tests it names, each under the source
// the spec gives it. The spec has to load and say what the task is for in
// its writer's own words, each locked test has to match its pin, nothing the
// spec doesn't name may come along, and all of it has to be text the desk can
// store as it is.
func CheckVersion(body string, files map[string]string) (Loaded, error) {
	if err := storable(body, MaxSpecBytes); err != nil {
		return Loaded{}, fmt.Errorf("%w %s: %w", ErrSpec, SpecFile, err)
	}
	l, err := Parse(SpecFile, []byte(body))
	if err != nil {
		return Loaded{}, err
	}
	if strings.TrimSpace(l.Spec.Brief.Objective) == "" {
		return Loaded{}, fmt.Errorf("%w %s: spec.brief.objective is empty: say what the task is for", ErrSpec, SpecFile)
	}
	if s := l.unfilled(); s != "" {
		return Loaded{}, fmt.Errorf("%w %s: it says %q, which is still to fill in", ErrSpec, SpecFile, s)
	}
	named := map[string]bool{}
	for _, f := range l.Spec.Tests.Files {
		content, ok := files[f.Source]
		if !ok {
			return Loaded{}, fmt.Errorf("%w %s: locked test %s is missing", ErrSpec, SpecFile, f.Source)
		}
		if err := storable(content, MaxTestFileBytes); err != nil {
			return Loaded{}, fmt.Errorf("%w %s: locked test %s: %w", ErrSpec, SpecFile, f.Source, err)
		}
		sum := sha256.Sum256([]byte(content))
		if got := hex.EncodeToString(sum[:]); got != f.SHA256 {
			return Loaded{}, fmt.Errorf("%w %s: locked test %s has sha256 %s, but the spec pins %s", ErrSpec, SpecFile, f.Source, got, f.SHA256)
		}
		named[f.Source] = true
	}
	total := 0
	for _, source := range slices.Sorted(maps.Keys(files)) {
		if !named[source] {
			return Loaded{}, fmt.Errorf("%w %s: it names no locked test %s", ErrSpec, SpecFile, source)
		}
		total += len(files[source])
	}
	if total > MaxTestFilesBytes {
		return Loaded{}, fmt.Errorf("%w %s: its locked tests are %d bytes in all, and the desk keeps at most %d", ErrSpec, SpecFile, total, MaxTestFilesBytes)
	}
	return l, nil
}

// TaskTitle is the title of the spec's task: the spec's own, or else its
// objective on one line, without the full stop, cut after a whole word when
// it is long.
func (l Loaded) TaskTitle() string {
	if l.Spec.Title != "" {
		return l.Spec.Title
	}
	title := []rune(strings.TrimSuffix(strings.Join(strings.Fields(l.Spec.Brief.Objective), " "), "."))
	if len(title) <= MaxTitle {
		return string(title)
	}
	cut := string(title[:MaxTitle-1])
	if i := strings.LastIndex(cut, " "); i > 0 && title[MaxTitle-1] != ' ' {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ") + "…"
}

// storable says why the desk can't store s as it is, if it can't: a
// document's strings are JSON in a Postgres column, so they are UTF-8 with
// no NUL character.
func storable(s string, limit int) error {
	switch {
	case len(s) > limit:
		return fmt.Errorf("it is %d bytes, and the desk keeps at most %d", len(s), limit)
	case !utf8.ValidString(s):
		return errors.New("it isn't UTF-8 text")
	case strings.ContainsRune(s, 0):
		return errors.New("it has a NUL character, which the desk can't store")
	}
	return nil
}

// Version reads the spec file and the locked tests it names as the desk
// takes them, each test under its source, and checks them.
func (l Loaded) Version() (body string, files map[string]string, err error) {
	b, err := os.ReadFile(l.File)
	if err != nil {
		return "", nil, err
	}
	tests, _, err := l.lockedFiles()
	if err != nil {
		return "", nil, err
	}
	files = make(map[string]string, len(tests))
	for i, f := range l.Spec.Tests.Files {
		files[f.Source] = string(tests[i])
	}
	if _, err := CheckVersion(string(b), files); err != nil {
		return "", nil, fmt.Errorf("%s: %w", l.Dir, err)
	}
	return string(b), files, nil
}

// TaskDirs lists the directories of a problem's tasks in the repository at
// repo, by task name. Each has a spec file, an item file or both, and every
// directory beside them has to be one: a file with a misspelled name would
// otherwise go unnoticed.
func TaskDirs(repo, problem string) ([]string, error) {
	dir := TasksDir + "/" + problem
	entries, err := os.ReadDir(filepath.Join(repo, filepath.FromSlash(dir)))
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		task := dir + "/" + e.Name()
		if !HasSpec(repo, task) {
			if _, err := os.Stat(filepath.Join(repo, filepath.FromSlash(task), ItemFile)); err != nil {
				return nil, fmt.Errorf("%s has no %s and no %s: %w", task, SpecFile, ItemFile, err)
			}
		}
		dirs = append(dirs, task)
	}
	return dirs, nil
}

// HasSpec says whether a task directory of the repository at repo has a spec
// file.
func HasSpec(repo, dir string) bool {
	_, err := os.Stat(filepath.Join(repo, filepath.FromSlash(dir), SpecFile))
	return err == nil
}
