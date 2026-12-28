package problems

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// ErrEnvironment marks a check that can't run where it is: the base needs
// a module the module cache doesn't have, or a Go that can't be had here.
// Nothing is wrong with the hand-in or the spec, so there is no verdict and
// no card, and the check can run again once the cache or the toolchain has
// what the base needs.
var ErrEnvironment = errors.New("the check's Go and modules can't load the base")

// moduleMissing is what go says about a module it would have to download
// while GOPROXY is off.
const moduleMissing = "module lookup disabled by GOPROXY=off"

// goFor returns the checker with the go that the go.mod of base asks for, and
// what that go says of its environment. It is the one that every go command
// in the repository runs: the installed one, or a newer one, which go fetches
// if this machine's settings let it (https://go.dev/doc/toolchain). From then
// on GOTOOLCHAIN=local keeps it at that, so the hand-in has no say. Where the
// right one can't be had, the installed one has to do, and baseLoads says so
// if it doesn't.
func (c Checker) goFor(ctx context.Context, repo, base, tmp string) (Checker, goEnvVars, error) {
	if c.node {
		return c.nodeFor(ctx, repo)
	}
	dir := filepath.Join(tmp, "go")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return c, goEnvVars{}, err
	}
	installed, err := c.goEnv(ctx, dir, "GOTOOLCHAIN=local")
	if err != nil {
		return c, goEnvVars{}, err
	}
	mod, err := c.git(ctx, repo, nil, "show", base+":go.mod")
	if err != nil {
		return c, installed, nil // baseLoads says that the base has none
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), mod, 0o600); err != nil {
		return c, goEnvVars{}, err
	}
	asked, err := c.goEnv(ctx, dir)
	switch {
	case err != nil:
		installed.missing = err.Error()
		return c, installed, nil
	case asked.GOVERSION == installed.GOVERSION:
		return c, installed, nil
	}
	c.Go = filepath.Join(asked.GOROOT, "bin", "go")
	return c, asked, nil
}

// GoOf returns the go command that a check runs for base, a commit of repo,
// for whoever runs that commit's tests in a way of their own.
func (c Checker) GoOf(ctx context.Context, repo, base string) (string, error) {
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-go-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	c, _, err = c.goFor(ctx, firstOf(repo, "."), base, tmp)
	return firstOf(c.Go, "go"), err
}

// baseLoads lists pkgs, their tests and their dependencies in work, a
// checkout of the base before the hand-in is applied, in the environment
// the tests will run in. A module go would have to download, or a go line
// newer than the installed Go, is ErrEnvironment. A package the base
// doesn't have is fine: the hand-in may add it. It returns those of pkgs
// that have test files on the base.
func (c Checker) baseLoads(ctx context.Context, work, tmp string, genv goEnvVars, pkgs []string) (testedPackages, error) {
	if c.node {
		return c.nodeLoads(ctx, work, pkgs)
	}
	if _, err := os.Stat(filepath.Join(work, "go.mod")); err != nil {
		return nil, fmt.Errorf("the base has no go.mod at its root: %w", err)
	}
	env, err := c.testEnv(genv, tmp)
	if err != nil {
		return nil, err
	}
	args := append([]string{"list", "-e", "-deps", "-test",
		"-json=ImportPath,Match,Error,DepsErrors,ForTest,TestGoFiles,XTestGoFiles"}, pkgs...)
	cmd := exec.CommandContext(ctx, firstOf(c.Go, "go"), args...)
	var stderr tail
	cmd.Dir, cmd.Env = work, env
	cmd.Stderr = writerFunc(func(p []byte) (int, error) { stderr.add(string(p)); return len(p), nil })
	out, err := cmd.Output()
	if err != nil {
		// With -e, go list fails only when it can't load the module at
		// all, as when the base's go line is newer than this Go.
		why := firstOf(strings.TrimSpace(stderr.String()), err.Error())
		if genv.missing != "" {
			why += ". The go that go.mod asks for can't be had: " + genv.missing
		}
		return nil, fmt.Errorf("%w: go list: %s", ErrEnvironment, why)
	}
	missing, tested, err := readPackages(out)
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: %s: %s. A check downloads no modules, so run go mod download first", ErrEnvironment, moduleMissing, listSome(missing, maxNoted))
	}
	return tested, nil
}

// testedPackages are packages that have test files, by import path, each
// with the patterns that name it.
type testedPackages map[string][]string

// named lists, sorted, the import paths of those that one of patterns names.
func (t testedPackages) named(patterns []string) []string {
	var out []string
	for ip, match := range t {
		if slices.ContainsFunc(match, func(m string) bool { return slices.Contains(patterns, m) }) {
			out = append(out, ip)
		}
	}
	slices.Sort(out)
	return out
}

// readPackages reads go list -json output and returns, sorted, the
// packages go couldn't load because their module isn't in the cache, and
// those that a pattern names and that have test files.
func readPackages(out []byte) (missing []string, tested testedPackages, err error) {
	type loadErr struct{ Err string }
	tested = testedPackages{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			ImportPath                string
			Match                     []string
			Error                     *loadErr
			DepsErrors                []loadErr
			ForTest                   string
			TestGoFiles, XTestGoFiles []string
		}
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, nil, err
		}
		// A package that imports one go couldn't load says so in its
		// DepsErrors too: name only the package itself.
		if p.Error != nil && strings.Contains(p.Error.Err, moduleMissing) && !slices.Contains(missing, p.ImportPath) {
			missing = append(missing, p.ImportPath)
		}
		// No pattern names a package that others only import. With -test, go
		// list also gives each package as built for its tests: ForTest.
		if len(p.Match) > 0 && p.ForTest == "" && len(p.TestGoFiles)+len(p.XTestGoFiles) > 0 {
			tested[p.ImportPath] = p.Match
		}
	}
	slices.Sort(missing)
	return missing, tested, nil
}
