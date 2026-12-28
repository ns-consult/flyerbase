package problems

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The runners that a spec can name for its tests. Go's is the default.
const (
	RunnerGo   = "go"
	RunnerNode = "node"
)

// Specs with the runner node have tests for Node's own test runner, node:test, in TypeScript
// or JavaScript. A package is a directory with a package.json. Its tests are the files
// called name.test.ts, or .js and their like, and it is built by its own TypeScript with its
// tsconfig.json, if it has one. None of its scripts run.
//
// What such a run found goes into the same goTestRun as what go test says, so every gate and
// every finding is the same for both. A test in a suite is "suite/test".

// nodeFiles are the scripts that a check runs node with.
//
//go:embed node/*.mjs
var nodeFiles embed.FS

// nodeSteers are the files that say how a package is built, what it loads and which code its
// tests get. A hand-in may change none of them, whatever its task allows.
var nodeSteers = []string{"**/package.json", "**/package-lock.json", "**/tsconfig*.json", "**/.npmrc", "**/node_modules/**"}

// nodeTestPaths are where the tests of a Node package are, and what helps them.
var nodeTestPaths = []string{"**/*.test.ts", "**/*.test.tsx", "**/*.test.mts", "**/*.test.cts",
	"**/*.test.js", "**/*.test.jsx", "**/*.test.mjs", "**/*.test.cjs", "**/testdata/**"}

// nodeHelpers are directories that hold what helps the tests of a Node package. No hand-in may
// change that, and nobody but a person locks a spec that brings some, since a program can
// load it.
var nodeHelpers = []string{"**/test/**", "**/tests/**", "**/__tests__/**"}

// oldestNode is the first major version of Node with all that a check needs.
const oldestNode = 22

// forSpec is the checker for what runs the spec's tests.
func (c Checker) forSpec(l Loaded) Checker {
	c.node = l.IsNode()
	return c
}

// nodeFor is goFor for a spec whose tests run in Node: the installed one, always.
func (c Checker) nodeFor(ctx context.Context, repo string) (Checker, goEnvVars, error) {
	out, err := exec.CommandContext(ctx, firstOf(c.Node, "node"), "--version").Output()
	if err != nil {
		return c, goEnvVars{}, fmt.Errorf("%w: node --version: %w", ErrEnvironment, err)
	}
	version := strings.TrimSpace(string(out))
	if n, err := nodeMajor(version); err != nil || n < oldestNode {
		return c, goEnvVars{}, fmt.Errorf("%w: this is Node %s, and a check needs %d or newer", ErrEnvironment, version, oldestNode)
	}
	// In a bare repository nobody has installed any packages.
	if top, err := c.git(ctx, repo, nil, "rev-parse", "--show-toplevel"); err == nil {
		c.repo = strings.TrimRight(string(top), "\r\n")
	}
	return c, goEnvVars{node: version}, nil
}

// nodePackage is a package in a checkout.
type nodePackage struct {
	// path is what stands for it among import paths: a slash, and its directory.
	path string
	// match are the patterns that name it.
	match []string
	// files are its test files, relative to the checkout.
	files []string
}

func (p nodePackage) dir() string { return strings.TrimPrefix(p.path, "/") }

// nodePackages lists the packages in work that patterns name, each with its test files. A
// pattern may also be an import path. Files that git ignores don't count, such as what a
// build made.
func (c Checker) nodePackages(ctx context.Context, work string, patterns []string) ([]nodePackage, error) {
	out, err := c.git(ctx, work, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	pkgs, tests := map[string]*nodePackage{}, []string{}
	for _, f := range splitZ(out) {
		if inNodeModules(f) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(work, filepath.FromSlash(f))); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if path.Base(f) == "package.json" {
			ip := importPath("", packageOf(f))
			pkgs[ip] = &nodePackage{path: ip}
		} else if nodeTestFile.MatchString(f) {
			tests = append(tests, f)
		}
	}
	slices.Sort(tests)
	for _, f := range slices.Compact(tests) {
		for dir := path.Dir(f); ; dir = path.Dir(dir) {
			ip := "/" + dir
			if dir == "." {
				ip = ""
			}
			if p := pkgs[ip]; p != nil {
				p.files = append(p.files, f)
				break
			}
			if dir == "." {
				break
			}
		}
	}
	var named []nodePackage
	for _, ip := range slices.Sorted(maps.Keys(pkgs)) {
		p := *pkgs[ip]
		for _, pat := range patterns {
			prefix, all := strings.CutSuffix(importPath("", pat), "/...")
			if strings.HasPrefix(pat, "/") {
				prefix = pat
			}
			if ip == prefix || all && strings.HasPrefix(ip, prefix+"/") {
				p.match = append(p.match, pat)
			}
		}
		if len(p.match) > 0 {
			named = append(named, p)
		}
	}
	return named, nil
}

func inNodeModules(file string) bool {
	return slices.Contains(strings.Split(file, "/"), "node_modules")
}

// nodeLoads is baseLoads for Node: it gives each package in work, a checkout of the base, the
// packages that its lock file names. ErrEnvironment says that they aren't here.
func (c Checker) nodeLoads(ctx context.Context, work string, patterns []string) (testedPackages, error) {
	pkgs, err := c.nodePackages(ctx, work, patterns)
	if err != nil {
		return nil, err
	}
	tested := testedPackages{}
	for _, p := range pkgs {
		if err := c.nodeModules(ctx, work, p.dir(), map[string]bool{}); err != nil {
			return nil, err
		}
		if len(p.files) > 0 {
			tested[p.path] = p.match
		}
	}
	return tested, nil
}

// nodeModules puts a node_modules beside the lock file that the package dir goes by, and does
// so for each package of the repository that this one needs. It is a directory of links to
// packages that were installed before by the same lock file: those in c.NodeModules, or else
// those of the repository's own checkout.
func (c Checker) nodeModules(ctx context.Context, work, dir string, done map[string]bool) error {
	at, lock := dir, []byte(nil)
	for {
		var err error
		if lock, err = c.git(ctx, work, nil, "show", "HEAD:"+path.Join(at, "package-lock.json")); err == nil {
			break
		}
		if at == "" || at == "." {
			return nil // it needs no packages, or its build says what it lacks
		}
		if at = path.Dir(at); at == "." {
			at = ""
		}
	}
	if done[at] {
		return nil
	}
	done[at] = true
	to := filepath.Join(work, filepath.FromSlash(at), "node_modules")
	from, err := c.installed(at, lock)
	if err != nil {
		return err
	}
	if err := os.Mkdir(to, 0o755); errors.Is(err, fs.ErrExist) {
		return nil
	} else if err != nil {
		return err
	}
	link := func(from, to string) error {
		rel, err := os.Readlink(from)
		if err != nil || filepath.IsAbs(rel) {
			return os.Symlink(from, to)
		}
		// A package of this repository: its own directory in this checkout.
		target, err := filepath.Rel(work, filepath.Join(filepath.Dir(to), rel))
		if err != nil || !filepath.IsLocal(target) || inNodeModules(filepath.ToSlash(target)) {
			return os.Symlink(from, to)
		}
		if err := os.Symlink(rel, to); err != nil {
			return err
		}
		return c.nodeModules(ctx, work, filepath.ToSlash(target), done)
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "."): // npm's own
		case strings.HasPrefix(name, "@"):
			if err := os.Mkdir(filepath.Join(to, name), 0o755); err != nil {
				return err
			}
			scoped, err := os.ReadDir(filepath.Join(from, name))
			if err != nil {
				return err
			}
			for _, s := range scoped {
				if err := link(filepath.Join(from, name, s.Name()), filepath.Join(to, name, s.Name())); err != nil {
					return err
				}
			}
		default:
			if err := link(filepath.Join(from, name), filepath.Join(to, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// installed is the node_modules that npm made by this lock file, which is the one in the
// directory at.
func (c Checker) installed(at string, lock []byte) (string, error) {
	if c.NodeModules != "" {
		dir := filepath.Join(c.NodeModules, sha256Of(lock), "node_modules")
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			return dir, nil
		}
	}
	if c.repo != "" {
		dir := filepath.Join(c.repo, filepath.FromSlash(at))
		has, err := os.ReadFile(filepath.Join(dir, "package-lock.json"))
		if st, serr := os.Stat(filepath.Join(dir, "node_modules", ".package-lock.json")); err == nil && serr == nil && st.Mode().IsRegular() && bytes.Equal(has, lock) {
			return filepath.Join(dir, "node_modules"), nil
		}
	}
	return "", fmt.Errorf("%w: the packages of %s aren't installed here as its base's package-lock.json has them. A check downloads none, so run npm ci there first",
		ErrEnvironment, firstOf(at, "the repository"))
}

// nodeTestFiles is testFiles for Node. Beside its tests, a file has itself among them: that is
// how the checker notices one that never got to its end.
func (c Checker) nodeTestFiles(ctx context.Context, work string, patterns []string) map[string][]testFile {
	pkgs, err := c.nodePackages(ctx, work, patterns)
	if err != nil {
		return nil
	}
	out := map[string][]testFile{}
	for _, p := range pkgs {
		for _, f := range p.files {
			src, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(f)))
			if err != nil {
				continue
			}
			file := testFile{path: filepath.Join(work, filepath.FromSlash(f)), src: src, tests: []testFunc{{name: fileTest(p, f)}}}
			for _, name := range nodeTops(src) {
				file.tests = append(file.tests, testFunc{name: name})
			}
			out[p.path] = append(out[p.path], file)
		}
	}
	return out
}

// fileTest is the name of what stands for a whole test file among a package's tests.
func fileTest(p nodePackage, file string) string {
	return nodeName(strings.TrimPrefix(file, strings.TrimPrefix(p.dir()+"/", "/")))
}

// nodeTops are the tests and suites at the top level of a file, each once.
func nodeTops(src []byte) []string {
	tests, _ := nodeTestsIn(src)
	var out []string
	for _, t := range tests {
		if !strings.Contains(t.name, "/") && !slices.Contains(out, t.name) {
			out = append(out, t.name)
		}
	}
	return out
}

// nodeRun is one run of node's test runner for some packages.
type nodeRun struct {
	c         Checker
	work, tmp string
	env       []string
	options   []string          // nodeOptions
	scripts   string            // where nodeFiles are
	built     map[string]string // what the build of a package that others need said
}

// nodeFails is what a test says that the checker made fail.
const nodeFails = "the checker has every test fail in this run"

// noTrap has V8 check each access to WebAssembly's memory instead of setting 10 GB of address
// space aside for it, more than a program may have in a check's pod. fetch needs it.
const noTrap = "--disable-wasm-trap-handler"

// These two keep code under test away from node:test's own objects: noSignal has no signal
// open a debugger, and ownStorage has AsyncLocalStorage keep what it stores by itself, where
// it would hand each asynchronous resource, such as a test, to a method that anybody can
// replace. Node 24 always does the latter and no longer knows that option.
const (
	noSignal   = "--disable-sigusr1"
	ownStorage = "--experimental-async-context-frame"
)

// nodeOptions are what every Node process of a check runs with.
func nodeOptions(version string) []string {
	if major, err := nodeMajor(version); err == nil && major < 24 {
		return []string{noTrap, noSignal, ownStorage}
	}
	return []string{noTrap, noSignal}
}

// nodeMajor is the 22 of v22.24.0.
func nodeMajor(version string) (int, error) {
	major, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), ".")
	return strconv.Atoi(major)
}

// runNode is runTests for Node.
func (c Checker) runNode(ctx context.Context, work, tmp string, genv goEnvVars, r testsToRun) (outcome, error) {
	env, err := c.testEnv(genv, tmp)
	if err != nil {
		return outcome{}, err
	}
	pkgs, err := c.nodePackages(ctx, work, r.pkgs)
	if err != nil {
		return outcome{}, err
	}
	files := c.nodeTestFiles(ctx, work, r.pkgs)
	env = append(env, "NODE_OPTIONS="+strings.Join(nodeOptions(genv.node), " ")) // for the programs that a test starts
	limit := r.timeout + buildAllowance
	rctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	n := nodeRun{c: c, work: work, tmp: tmp, env: env, options: nodeOptions(genv.node), built: map[string]string{}}
	if n.scripts, err = os.MkdirTemp(tmp, "node-"); err != nil {
		return outcome{}, err
	}
	defer func() { _ = os.RemoveAll(n.scripts) }()
	if err := n.write(); err != nil {
		return outcome{}, err
	}
	o := outcome{run: &goTestRun{pkgs: map[string]*pkgRun{}, builds: map[string]*tail{}}, declared: declaredTests(files), only: r.only, timeout: r.timeout, marks: r.marks, node: true}
	for _, p := range pkgs {
		if len(p.files) == 0 || rctx.Err() != nil {
			continue
		}
		run := &pkgRun{path: p.path, tests: map[string]*testRun{}}
		o.run.pkgs[p.path] = run
		outs, said, err := n.build(rctx, p, false)
		if err != nil {
			if rctx.Err() != nil {
				break
			}
			return outcome{}, err
		}
		if said != "" {
			run.failedBuild, run.result = p.path, "fail"
			t := &tail{}
			for l := range strings.Lines(said) {
				t.add(l)
			}
			o.run.builds[p.path] = t
			continue
		}
		if err := n.test(rctx, p, files[p.path], outs, r, run, &o); err != nil {
			return outcome{}, err
		}
	}
	if len(pkgs) == 0 {
		o.stderr = "no directory that the spec names has a package.json"
	}
	if errors.Is(rctx.Err(), context.DeadlineExceeded) {
		o.killedAfter = limit
	}
	return o, nil
}

// write puts the scripts in their place.
func (n nodeRun) write() error {
	return fs.WalkDir(nodeFiles, "node", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := nodeFiles.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(n.scripts, path.Base(p)), b, 0o600)
	})
}

// typescriptOf is the compiler that the package dir gets, or "" if it has none.
func typescriptOf(work, dir string) string {
	for at := dir; ; at = path.Dir(at) {
		if at == "." {
			at = ""
		}
		ts := filepath.Join(work, filepath.FromSlash(at), "node_modules", "typescript", "lib", "typescript.js")
		if _, err := os.Stat(ts); err == nil {
			return ts
		}
		if at == "" {
			return ""
		}
	}
}

// build compiles a package, and first the packages of the repository that it needs. outs says
// what file to run for each of its test files, and said what went wrong. With only, the
// package is there for another one, so what is wrong with its tests doesn't matter.
func (n nodeRun) build(ctx context.Context, p nodePackage, only bool) (outs map[string]string, said string, err error) {
	for _, dir := range n.needs(p.dir()) {
		said, ok := n.built[dir]
		if !ok {
			n.built[dir] = "" // two that need each other
			dep := nodePackage{path: "/" + dir}
			if all, err := n.c.nodePackages(ctx, n.work, []string{"/" + dir}); err != nil {
				return nil, "", err
			} else if len(all) > 0 {
				dep = all[0]
			}
			if _, said, err = n.build(ctx, dep, true); err != nil {
				return nil, "", err
			}
			n.built[dir] = said
		}
		if said != "" {
			return nil, said, nil
		}
	}
	abs := make([]string, len(p.files))
	for i, f := range p.files {
		abs[i] = filepath.Join(n.work, filepath.FromSlash(f))
	}
	outs = map[string]string{}
	dir := filepath.Join(n.work, filepath.FromSlash(p.dir()))
	if _, err := os.Stat(filepath.Join(dir, "tsconfig.json")); err != nil {
		for _, f := range abs {
			if regexp.MustCompile(`\.[cm]?tsx?$`).MatchString(f) && !only {
				return nil, fmt.Sprintf("%s has TypeScript tests and no tsconfig.json", firstOf(p.dir(), "the repository")), nil
			}
			outs[f] = f
		}
		return outs, "", nil
	}
	ts := typescriptOf(n.work, p.dir())
	if ts == "" {
		return nil, fmt.Sprintf("%s has a tsconfig.json, and TypeScript isn't among its packages", firstOf(p.dir(), "the repository")), nil
	}
	arg, err := json.Marshal(map[string]any{"typescript": ts, "dir": dir, "root": n.work, "tests": abs, "only": only})
	if err != nil {
		return nil, "", err
	}
	var res struct {
		Errors []string
		Outs   map[string]string
	}
	if err := n.script(ctx, "build.mjs", arg, &res); err != nil {
		return nil, "", fmt.Errorf("the build of %s: %w", firstOf(p.dir(), "the repository"), err)
	}
	if len(res.Errors) > 0 {
		return nil, strings.Join(res.Errors, "\n") + "\n", nil
	}
	return res.Outs, "", nil
}

// needs lists the directories of the repository's own packages that dir's node_modules has.
func (n nodeRun) needs(dir string) []string {
	var out []string
	modules := filepath.Join(n.work, filepath.FromSlash(dir), "node_modules")
	for _, pat := range []string{"*", "@*/*"} {
		found, _ := filepath.Glob(filepath.Join(modules, pat))
		for _, l := range found {
			rel, err := os.Readlink(l)
			if err != nil || filepath.IsAbs(rel) {
				continue
			}
			if to, err := filepath.Rel(n.work, filepath.Join(filepath.Dir(l), rel)); err == nil && filepath.IsLocal(to) {
				out = append(out, filepath.ToSlash(to))
			}
		}
	}
	return out
}

// script runs one of the checker's own scripts, which run none of the repository's code.
func (n nodeRun) script(ctx context.Context, name string, arg []byte, out any) error {
	return n.c.nodeScript(ctx, filepath.Join(n.scripts, name), n.work, n.env, arg, out)
}

func (c Checker) nodeScript(ctx context.Context, script, dir string, env []string, arg []byte, out any) error {
	cmd := exec.CommandContext(ctx, firstOf(c.Node, "node"), script, string(arg))
	var stderr tail
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, 10*time.Second
	cmd.Stderr = writerFunc(func(p []byte) (int, error) { stderr.add(string(p)); return len(p), nil })
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return json.Unmarshal(b, out)
}

// test runs a package's test files that r asks for, one after the other, each in a process of
// its own.
func (n nodeRun) test(ctx context.Context, p nodePackage, files []testFile, outs map[string]string, r testsToRun, run *pkgRun, o *outcome) error {
	args := []string{"--import", "file://" + filepath.Join(n.scripts, "preload.mjs"), "--enable-source-maps"}
	args = append(args, n.options...)
	args = append(args, "--test", "--test-force-exit", "--test-timeout="+strconv.FormatInt(r.timeout.Milliseconds(), 10),
		"--test-reporter="+filepath.Join(n.scripts, "reporter.mjs"), "--test-reporter-destination=stdout")
	if len(r.only) > 0 {
		var names []string
		for _, name := range r.only {
			names = append(names, strings.ReplaceAll(regexp.QuoteMeta(name), nodeSlash, "[/"+nodeSlash+"]"))
		}
		// A slash ends the pattern, as in JavaScript's own.
		args = append(args, "--test-name-pattern=/^("+strings.ReplaceAll(strings.Join(names, "|"), "/", `\/`)+")$/")
	}
	run.result = "pass"
	read := nodeReader{run: run, marks: r.marks, results: map[string]string{}}
	for i, f := range files {
		if len(r.only) > 0 && !slices.ContainsFunc(f.tests, func(t testFunc) bool { return slices.Contains(r.only, t.name) }) {
			continue
		}
		cover := []string(nil)
		if len(r.cover) > 0 {
			// Each file's own report. Their names begin alike.
			cover = []string{"--experimental-test-coverage", "--test-reporter=lcov",
				"--test-reporter-destination=" + nodeProfile(r.profile, len(o.run.pkgs), i)}
		}
		if err := n.testFile(ctx, p, f.tests[0].name, slices.Concat(args, cover, []string{outs[f.path]}), &read, o); err != nil {
			return err
		}
		if ctx.Err() != nil {
			run.result = ""
			return nil
		}
	}
	if anyFailed(run) {
		run.result = "fail"
	}
	return nil
}

// nodeProfile is where the coverage goes that a package's file has.
func nodeProfile(profile string, pkg, file int) string {
	return fmt.Sprintf("%s-%d-%d", profile, pkg, file)
}

// testFile runs one test file, which stands for itself among the tests by the name given.
func (n nodeRun) testFile(ctx context.Context, p nodePackage, name string, args []string, read *nodeReader, o *outcome) error {
	// The file's process takes the key away as it starts, before any of the hand-in's code
	// runs in it. So that code can't sign a result, and nor can a file's code for another's.
	read.begin(name, rand.Text(), rand.Text())
	secret, err := json.Marshal(map[string]any{"key": read.key, "word": read.word, "fails": nodeFails, "fail": read.marks != nil})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(n.scripts, "run.json"), secret, 0o600); err != nil {
		return err
	}
	// Since Node 24 only the file's own process looks at the time, and one that never lets go
	// of it can't.
	fctx, cancel := context.WithTimeout(ctx, o.timeout+nodeGrace)
	defer cancel()
	cmd := exec.CommandContext(fctx, firstOf(n.c.Node, "node"), args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = filepath.Join(n.work, filepath.FromSlash(p.dir())), n.env, 10*time.Second
	var stderr tail
	cmd.Stderr = writerFunc(func(p []byte) (int, error) { stderr.add(string(p)); return len(p), nil })
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	done := make(chan error, 1)
	go func() {
		err := read.all(pr)
		_, _ = io.Copy(io.Discard, pr)
		done <- err
	}()
	inGroup(cmd)
	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		return errors.Join(fmt.Errorf("node --test: %w", err), <-done)
	}
	_ = cmd.Wait() // a failing test is a verdict, not an error
	killGroup(cmd)
	_ = pw.Close()
	if err := <-done; err != nil {
		return fmt.Errorf("reading what node --test found: %w", err)
	}
	if fctx.Err() != nil && ctx.Err() == nil {
		read.run.timedOut = true
	}
	if cmd.ProcessState.ExitCode() == badOption {
		return fmt.Errorf("%w: node --test: %s", ErrEnvironment, cutLine(stderr.String(), maxBuildError))
	}
	o.stderr += stderr.String()
	return nil
}

// nodeGrace is what a test file has beyond its time, to start and to say that it ran out.
const nodeGrace = 5 * time.Second

// badOption is how Node exits when it doesn't know one of its options, before it runs anything.
const badOption = 9

// nodeEvent is a line that reporter.mjs writes.
type nodeEvent struct {
	Type, File, Name, Text, Failure, Error string
	Nesting                                int
	Whole, Suite, Skip                     bool
	Seconds                                float64
}

// nodeReader makes a pkgRun of what reporter.mjs writes and preload.mjs says.
//
// The reporter reads what the process of a test file writes, and the hand-in's code runs in
// that process. So what counts in a run that has every test fail is what the preload said
// of the test (marks), and in any run a file has to say that it got to its end.
type nodeReader struct {
	run     *pkgRun
	marks   *marks
	results map[string]string // how each test of the package came out so far

	nodeFileRun
}

// nodeFileRun is what a nodeReader has of one test file.
type nodeFileRun struct {
	file, key, word string // the name that stands for it, and what its process signs with

	how     map[string]string    // what the preload said of each test, by its name with all suites
	printed map[string]*nodeText // what each printed
	begun   []string             // the tests that the file is in, by what the preload says
	next    int                  // the number of what the preload says next
	part    string               // the line that its standard output is in
	said    tail                 // what it wrote to standard error
	ended   bool
	failed  bool // as a whole, and why
	why     string
	at      map[string][]string // the suites and tests around an event, by its type
	tests   []*nodeResult       // in the order of their results
	open    map[string]bool     // tests that began, by name
}

func (r *nodeReader) begin(file, key, word string) {
	r.nodeFileRun = nodeFileRun{file: file, key: key, word: word, how: map[string]string{}, printed: map[string]*nodeText{},
		at: map[string][]string{}, open: map[string]bool{}}
}

type nodeText struct{ printed []string }

type nodeResult struct {
	path  []string
	event nodeEvent
}

func (r nodeResult) full() string { return strings.Join(r.path, " > ") }
func (r nodeResult) name() string {
	names := make([]string, len(r.path))
	for i, p := range r.path {
		names[i] = nodeName(p)
	}
	return strings.Join(names, "/")
}

func (r *nodeReader) all(in io.Reader) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var e nodeEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			r.event(e)
		}
	}
	r.finish()
	return sc.Err()
}

func (r *nodeReader) event(e nodeEvent) {
	switch e.Type {
	case "stdout":
		// A line can come in pieces.
		text := r.part + e.Text
		end := strings.LastIndexByte(text, '\n') + 1
		r.part = text[end:]
		for l := range strings.Lines(text[:end]) {
			r.line(l)
		}
		return
	case "stderr":
		for l := range strings.Lines(e.Text) {
			r.said.add(l)
		}
		return
	}
	if e.Whole {
		switch {
		case e.Type != "fail":
		case e.Failure == "testTimeoutFailure":
			r.run.timedOut = true
		case e.Failure != "subtestsFailed":
			r.failed, r.why = true, e.Error
		}
		return
	}
	// Those around it came before it, one level less deep each.
	kind := e.Type
	if kind == "pass" || kind == "fail" {
		kind = "start"
	}
	around := r.at[kind]
	if e.Nesting > len(around) {
		return // nothing that node:test does
	}
	around = append(slices.Clone(around[:e.Nesting]), e.Name)
	r.at[kind] = around
	res := &nodeResult{path: around, event: e}
	switch e.Type {
	case "dequeue":
		r.open[res.name()] = true
	case "pass", "fail":
		r.tests = append(r.tests, res)
	}
}

// line takes a line of a test file's standard output: what the preload says, or what a test
// prints.
func (r *nodeReader) line(l string) {
	if rest, ok := strings.CutPrefix(l, r.word+" "); ok {
		sum, said, _ := strings.Cut(strings.TrimSpace(rest), " ")
		var n int
		var what [2]string
		if !hmac.Equal([]byte(sum), []byte(r.sum(said))) || json.Unmarshal([]byte(said), &[]any{&n, &what[0], &what[1]}) != nil {
			return
		}
		if n != r.next {
			// Something was kept back, or is there again: nothing more counts, not even its end.
			r.next = -1
			return
		}
		r.next++
		switch what[0] {
		case "done":
			r.ended, r.begun = true, nil
		case "start":
			for len(r.begun) > 0 && !strings.HasPrefix(what[1], r.begun[len(r.begun)-1]+" > ") {
				r.begun = r.begun[:len(r.begun)-1]
			}
			r.begun = append(r.begun, what[1])
		default:
			// Of two tests with one name, the one that failed counts.
			if r.how[what[1]] != "fail" {
				r.how[what[1]] = what[0]
			}
			if i := slices.Index(r.begun, what[1]); i >= 0 {
				r.begun = r.begun[:i]
			}
		}
		return
	}
	for _, name := range r.begun {
		if r.printed[name] == nil {
			r.printed[name] = &nodeText{}
		}
		if t := r.printed[name]; len(t.printed) < headBytes/8 {
			t.printed = append(t.printed, l)
		}
	}
}

func (r *nodeReader) sum(said string) string {
	h := hmac.New(sha256.New, []byte(r.key))
	h.Write([]byte(said))
	return hex.EncodeToString(h.Sum(nil))
}

// How a Node test came out, the worst last: of two with one name, that one counts.
var nodeResults = []string{"pass", "skip", "fail", resultForged}

// result is how a test came out, given what became of the tests in it.
func (r *nodeReader) result(t *nodeResult, in []string) string {
	e, worst := t.event, "pass"
	for _, x := range in {
		if x != "skip" && slices.Index(nodeResults, x) > slices.Index(nodeResults, worst) {
			worst = x
		}
	}
	how := r.how[t.full()]
	switch {
	case e.Skip:
		return "skip"
	case r.marks == nil:
		return e.Type
	case worst != "pass":
		return worst
	case e.Suite: // only the tests in it are made to fail
		if e.Type == "fail" && e.Failure != "subtestsFailed" {
			return "fail"
		}
		return "pass"
	case e.Type != "fail" || how == "" && strings.Contains(e.Error, nodeFails):
		return resultForged
	case how == "pass" && !strings.Contains(e.Error, nodeFails) && (len(in) == 0 || e.Failure != "subtestsFailed"):
		// It failed by something else than what the checker had it fail with.
		return resultForged
	}
	return firstOf(how, "fail")
}

// finish puts the results into the package's run, as go test's would be there.
func (r *nodeReader) finish() {
	in := map[string][]string{} // by the name of the test around them
	for _, t := range r.tests { // a test comes after those in it
		name := t.name()
		result := r.result(t, in[name])
		delete(in, name) // another one of this name has others
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			in[name[:i]] = append(in[name[:i]], result)
		}
		run := r.testAt(name)
		run.elapsed += t.event.Seconds
		if e := t.event; e.Error != "" && e.Failure != "subtestsFailed" && !strings.Contains(e.Error, nodeFails) {
			// What fails in a test is why that one fails too.
			for i := range t.path {
				run := r.testAt((nodeResult{path: t.path[:i+1]}).name())
				for l := range strings.Lines(e.Error + "\n") {
					run.output.add(l)
				}
			}
		}
		if slices.Index(nodeResults, result) >= slices.Index(nodeResults, r.results[name]) {
			r.results[name] = result
		}
	}
	for full, text := range r.printed {
		for _, t := range r.tests {
			if run := r.run.tests[t.name()]; t.full() == full && run.printed.Len() == 0 {
				for _, l := range text.printed {
					run.printed.add(l)
					run.output.add(l)
				}
			}
		}
	}
	for name, result := range r.results {
		r.set(name, result)
	}
	for name := range r.open {
		r.testAt(name)
	}
	whole := r.testAt(r.file)
	whole.output = r.said
	if r.failed {
		whole.output.crashedWith(r.why)
	}
	switch {
	case r.ended && r.failed:
		r.set(r.file, "fail")
	case r.ended:
		r.set(r.file, "pass")
	}
}

func (r *nodeReader) testAt(name string) *testRun {
	if r.run.tests[name] == nil {
		r.run.tests[name] = &testRun{}
	}
	return r.run.tests[name]
}

// set gives a test the result that outcome.result reads as this one, by what a test of Go
// would have had to report.
func (r *nodeReader) set(name, result string) {
	t := r.run.tests[name]
	if r.marks == nil {
		t.result = result
		return
	}
	t.result, t.itself = "fail", true
	switch result {
	case "pass":
		t.mark = r.marks.passed
	case "skip":
		t.mark = r.marks.skipped
	case resultForged:
		t.result = "pass"
	}
}

// nodeError finds the line in which Node says why a program ended.
var nodeError = regexp.MustCompile(`^(Uncaught )?([A-Z]\w*)?(Error|Exception)( \[\w+\])?: `)

// crashedWith has t, what a program wrote to standard error, say why that ended. Of node:test
// comes no more than why, which may not tell.
func (t *tail) crashedWith(why string) {
	i := slices.IndexFunc(t.lines, nodeError.MatchString)
	if i < 0 {
		for l := range strings.Lines(why + "\n") {
			t.add(l)
		}
		i = max(0, len(t.lines)-1-strings.Count(why, "\n"))
	}
	t.crash, t.at = t.lines[i:i+1:i+1], t.n-len(t.lines)+i
}
