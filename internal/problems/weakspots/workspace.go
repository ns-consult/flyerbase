package weakspots

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems"

	_ "embed"
)

// probeSource is the package that the code under test calls.
//
//go:embed probe/probe.go
var probeSource []byte

// workspace is a clean checkout of a task's base with the first right fix
// and the agreed tests in it. Nothing in it changes: what is added to the
// code is in copies, which go reads in their place.
type workspace struct {
	Finder
	spec problems.Loaded
	// dir holds everything, and work is the checkout in it.
	dir, work string
	module    string
	env       []string
	// parts are what the fix changes, by file, and changed the lines of that.
	parts   map[string][]part
	changed map[string]map[int]bool
	// replaced are the names of what the files of each overlay stand for. go
	// names either in an error.
	replaced map[string]map[string]string
	remove   func()
}

// part is one stretch of lines that the fix has in place of others.
type part struct{ was, is stretch }

// stretch is a number of lines. An empty one is after the line before from.
type stretch struct{ from, n int }

// workspace sets one up. close removes it.
func (f Finder) workspace(ctx context.Context, in Input, base string) (_ *workspace, err error) {
	tmp, err := os.MkdirTemp(f.TempDir, "flyerbase-weakspots-")
	if err != nil {
		return nil, err
	}
	// go names files by where they really are, and the temporary directory
	// can be behind a link.
	if tmp, err = filepath.EvalSymlinks(tmp); err != nil {
		return nil, err
	}
	w := &workspace{Finder: f, spec: in.Spec, dir: tmp, work: filepath.Join(tmp, "work"), parts: map[string][]part{}, changed: map[string]map[int]bool{}, replaced: map[string]map[string]string{}}
	w.remove = func() { _ = os.RemoveAll(tmp) }
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	repo := in.Repo
	if repo == "" {
		repo = "."
	}
	if _, err := f.git(ctx, repo, nil, "worktree", "add", "--quiet", "--detach", w.work, base); err != nil {
		return nil, fmt.Errorf("checkout of %s: %w", base, err)
	}
	w.remove = func() {
		_, _ = f.git(context.WithoutCancel(ctx), repo, nil, "worktree", "remove", "--force", w.work)
		_ = os.RemoveAll(tmp)
	}
	if _, err := f.git(ctx, w.work, in.Fixes[0].Patch, "apply", "--index", "--whitespace=nowarn", "-"); err != nil {
		return nil, err
	}
	if err := w.findChanges(ctx); err != nil {
		return nil, err
	}
	if _, _, err := f.AddTests(ctx, w.work, in.Spec); err != nil {
		return nil, err
	}
	return w, w.findGo(ctx)
}

func (w *workspace) close() { w.remove() }

// findGo asks go for the module and its caches, and sets the environment
// that the tests run in: nothing of the caller's but what go needs, as when
// a hand-in is checked.
func (w *workspace) findGo(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, w.goCmd(), "list", "-m")
	cmd.Dir, cmd.Env = w.work, append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list -m: %w", err)
	}
	w.module = strings.TrimSpace(string(out))
	cmd = exec.CommandContext(ctx, w.goCmd(), "env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE", "CGO_ENABLED")
	cmd.Dir, cmd.Env = w.work, append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off")
	if out, err = cmd.Output(); err != nil {
		return fmt.Errorf("go env: %w", err)
	}
	var vars map[string]string
	if err := json.Unmarshal(out, &vars); err != nil {
		return fmt.Errorf("go env: %w", err)
	}
	home, tmp := filepath.Join(w.dir, "home"), filepath.Join(w.dir, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return err
		}
	}
	if err := problems.NoGoTelemetry(home); err != nil {
		return err
	}
	w.env = []string{"HOME=" + home, "TMPDIR=" + tmp, "GOENV=off", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOWORK=off"}
	for k, v := range vars {
		w.env = append(w.env, k+"="+v)
	}
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "TZ", "CC", "CXX"} {
		if v, ok := os.LookupEnv(k); ok {
			w.env = append(w.env, k+"="+v)
		}
	}
	w.env = append(w.env, w.Env...)
	return nil
}

func (f Finder) goCmd() string {
	if f.Go != "" {
		return f.Go
	}
	return "go"
}

var hunk = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// findChanges notes which lines of the checkout the fix changes. Where it
// only takes lines out, the ones around the gap count.
func (w *workspace) findChanges(ctx context.Context) error {
	diff := []string{"diff", "--cached", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "--diff-filter=d"}
	names, err := w.git(ctx, w.work, nil, append(diff, "--name-only", "-z")...)
	if err != nil {
		return err
	}
	for _, name := range strings.Split(strings.TrimSuffix(string(names), "\x00"), "\x00") {
		if !isCode(name) {
			continue
		}
		out, err := w.git(ctx, w.work, nil, append(diff, "--unified=0", "--", ":(top,literal)"+name)...)
		if err != nil {
			return err
		}
		lines := map[int]bool{}
		for _, m := range hunk.FindAllStringSubmatch(string(out), -1) {
			p := part{was: lineRange(m[1], m[2]), is: lineRange(m[3], m[4])}
			w.parts[name] = append(w.parts[name], p)
			for l := p.is.from; l < p.is.from+p.is.n; l++ {
				lines[l] = true
			}
			if p.is.n == 0 {
				lines[p.is.from-1], lines[p.is.from] = true, true
			}
		}
		w.changed[name] = lines
	}
	if len(w.changed) == 0 {
		return errors.New("the fix changes no Go code besides tests")
	}
	return nil
}

// lineRange reads the lines in a hunk's header. It gives an empty stretch
// the line before it.
func lineRange(from, n string) stretch {
	s := stretch{n: 1}
	s.from, _ = strconv.Atoi(from)
	if n != "" {
		s.n, _ = strconv.Atoi(n)
	}
	if s.n == 0 {
		s.from++
	}
	return s
}

// at is the place of a file of the checkout.
func (w *workspace) at(name string) string { return filepath.Join(w.work, filepath.FromSlash(name)) }

// probePackage is where the checkout seems to have the probe.
const probePackage = "internal/flyerbaseweakspots"

// withProbe is an overlay of files that call the probe.
func (w *workspace) withProbe(dir string, files map[string][]byte) (string, error) {
	files[probePackage+"/probe.go"] = probeSource
	return w.overlay(dir, files)
}

// overlay writes the files that go reads in place of the checkout's to a
// directory of this name, and the list of them for go's -overlay flag.
func (w *workspace) overlay(dir string, files map[string][]byte) (string, error) {
	dir = filepath.Join(w.dir, dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	list := filepath.Join(dir, "overlay.json")
	replace, names := map[string]string{}, map[string]string{}
	for name, src := range files {
		to := filepath.Join(dir, strconv.Itoa(len(replace))+".go")
		if err := os.WriteFile(to, src, 0o600); err != nil {
			return "", err
		}
		replace[w.at(name)], names[to] = to, name
	}
	w.replaced[list] = names
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	return list, os.WriteFile(list, b, 0o600)
}

// goTest runs go test in the checkout and returns what it said.
func (w *workspace) goTest(ctx context.Context, env []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, w.spec.Timeout+allowance)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.goCmd(), append([]string{"test", "-vet=off", "-timeout", w.spec.Timeout.String()}, args...)...)
	cmd.Dir, cmd.Env = w.work, append(slices.Clone(w.env), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// git runs git in dir with hooks off.
func (f Finder) git(ctx context.Context, dir string, stdin []byte, args ...string) ([]byte, error) {
	name := f.Git
	if name == "" {
		name = "git"
	}
	cmd := exec.CommandContext(ctx, name, append([]string{"-c", "core.hooksPath=/dev/null", "-C", dir}, args...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// atOnce is how many test binaries run at a time: half of what the machine
// can do, so it stays usable.
func atOnce() int { return max(1, runtime.NumCPU()/2) }

// last is the end of what a program said, for an error.
func last(s string) string {
	const keep = 2000
	s = strings.TrimSpace(s)
	if len(s) > keep {
		s = "…" + strings.ToValidUTF8(s[len(s)-keep:], "")
	}
	return s
}
