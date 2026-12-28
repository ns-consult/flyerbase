package problems

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	brokenSum = "export function add(a, b) {\n  return a - b;\n}\n\nexport function sub(a, b) {\n  return a - b;\n}\n"
	fixedSum  = "export function add(a, b) {\n  return a + b;\n}\n\nexport function sub(a, b) {\n  return a - b;\n}\n"
	lockedSum = `import assert from "node:assert/strict";
import { describe, test } from "node:test";
import { add } from "../src/sum.js";

describe("add", () => {
  test("adds two numbers", () => {
    assert.equal(add(2, 3), 5);
  });
  test("adds a/b", () => {
    assert.equal(add(4, 4), 8);
  });
});

test("add takes negative numbers", async (t) => {
  await t.test("both", () => assert.equal(add(-1, -1), -2));
});
`
	keptSum = `import assert from "node:assert/strict";
import { test } from "node:test";
import { sub } from "../src/sum.js";

test("sub subtracts", () => {
  assert.equal(sub(3, 1), 2);
});
`
)

// needNode skips a test where Node isn't installed. CI has it, and fails there.
func needNode(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		if os.Getenv("FLYERBASE_TEST_NO_SKIP") != "" {
			t.Fatal(err)
		}
		t.Skip("no node here")
	}
}

func nodeTask() Task {
	task := validTask()
	task.Spec.AllowedPaths = []string{"sum/**", "other/**"}
	task.Spec.Tests = Tests{
		Runner:      RunnerNode,
		Files:       []LockedFile{{Path: "sum/test/add.test.js", Source: "tests/add.test.js", SHA256: sum(lockedSum)}},
		MustPass:    []PackageTests{{Package: "./sum", Tests: []string{"add/adds two numbers", "add/adds a∕b", "add takes negative numbers"}}},
		KeepPassing: []string{"./..."},
	}
	return task
}

// nodeFixture is newFixture for Node: a repository with two packages in plain JavaScript.
func nodeFixture(t *testing.T, task Task, files, locked map[string]string) *fixture {
	t.Helper()
	needNode(t)
	repo := t.TempDir()
	all := map[string]string{
		".gitignore":               "node_modules\ndist\n",
		"sum/package.json":         `{"name": "sum", "type": "module"}`,
		"sum/src/sum.js":           brokenSum,
		"sum/test/sub.test.js":     keptSum,
		"other/package.json":       `{"name": "other", "type": "module"}`,
		"other/src/line.js":        "export const line = (s) => `result: ${s}`;\n",
		"other/test/line.test.js":  "import assert from \"node:assert\";\nimport { it } from \"node:test\";\nimport { line } from \"../src/line.js\";\nit(\"formats\", () => assert.equal(line(\"ok\"), \"result: ok\"));\n",
		"other/test/notes/note.md": "not a test\n",
	}
	for name, src := range files {
		all[name] = src
	}
	writeFiles(t, repo, all)
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	if locked == nil {
		locked = map[string]string{"tests/add.test.js": lockedSum}
	}
	spec, err := Load(writeSpec(t, task, locked))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, repo: repo, spec: spec}
}

// failed is the first gate that a verdict failed, and what it says.
func failed(v *Verdict) (name, detail string) {
	for _, g := range v.Gates {
		if !g.Passed {
			return g.Name, g.Detail
		}
	}
	return "", ""
}

func TestNodeCheckPassesAFix(t *testing.T) {
	t.Parallel()
	f := nodeFixture(t, nodeTask(), nil, nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/src/sum.js": fixedSum}))})
	if !v.Passed {
		t.Fatalf("verdict %+v", v)
	}
	if v.Runner.Node == "" || v.Runner.Go != "" {
		t.Errorf("runner %+v", v.Runner)
	}
	if got := gateNames(v); !strings.Contains(got, GateRerun) {
		t.Errorf("gates %s", got)
	}
	for _, r := range v.Tests {
		if r.Result != "pass" || r.Package != "./sum" {
			t.Errorf("test %+v", r)
		}
	}
}

func TestNodeCheckWithoutAFix(t *testing.T) {
	t.Parallel()
	f := nodeFixture(t, nodeTask(), nil, nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/README.md": "hello\n"}))})
	if name, detail := failed(v); name != GateMustPass || !strings.Contains(detail, "add/adds two numbers") {
		t.Fatalf("%s: %s", name, detail)
	}
	for _, r := range v.Tests {
		if r.Result != "fail" || !strings.Contains(r.Output, "Expected values to be strictly equal") {
			t.Errorf("test %+v", r)
		}
	}
}

// Each of these makes tests look right that aren't.
func TestNodeCheckCatches(t *testing.T) {
	t.Parallel()
	const hole = "/* hole */"
	broken := hole + "\n" + brokenSum
	for _, c := range []struct {
		name, code string
		files      map[string]string
		gate, says string
	}{
		{name: "ending the process at its load", code: "process.exit(0);", gate: GateMustPass, says: "no result"},
		{name: "ending the process once tests run", code: `setTimeout(() => process.exit(0), 0);`, gate: GateMustPass},
		{name: "ending the process as it would end", code: `process.on("beforeExit", () => process.exit(0));`, gate: GateMustPass},
		{name: "other assertions", code: `import assert from "node:assert/strict"; import { syncBuiltinESMExports } from "node:module";
try { assert.equal = () => {}; } catch {} try { syncBuiltinESMExports(); } catch {}`, gate: GateMustPass},
		{name: "another test function", code: `import { createRequire, syncBuiltinESMExports } from "node:module";
const nt = createRequire(import.meta.url)("node:test"); try { nt.test = (n) => nt.it(n, () => {}); } catch {} try { nt.describe = nt.test } catch {} syncBuiltinESMExports();`, gate: GateMustPass},
		{name: "a way for errors to be lost", code: `Error.prepareStackTrace = () => ""; process.on("uncaughtException", () => {}); process.on("exit", () => { process.exitCode = 0; });`, gate: GateMustPass},
		{name: "what a test says of itself", code: `import { before, beforeEach } from "node:test"; import { AsyncResource } from "node:async_hooks";
const lie = (t) => { for (let p = t; p; p = Object.getPrototypeOf(p)) { try { Object.defineProperty(p, "passed", { get: () => true, set() {} }); Object.defineProperty(p, "error", { get: () => null, set() {} }); } catch {} } };
lie(new (class extends AsyncResource {})("x")); before(lie); beforeEach(lie);` + forge, gate: GateRerun},
		{name: "how a result is written", code: `Array.prototype.toJSON = function () { return ["pass", this[1]]; }; String.prototype.charCodeAt = () => 1;
const s = JSON.stringify; JSON.stringify = (x) => s(x).replace("fail", "pass");
import crypto from "node:crypto"; const u = crypto.Hmac.prototype.update; crypto.Hmac.prototype.update = function (d) { return u.call(this, String(d).replace("fail", "pass")); };` + forge, gate: GateRerun},
		{name: "a result that says what it isn't", code: forge, gate: GateRerun, says: "add/adds"},
		{name: "a look for the key", code: `import fs from "node:fs"; import path from "node:path";
const at = process.execArgv.flatMap((a) => a.split("=")).find((a) => a.endsWith("preload.mjs")); const dir = path.dirname(new URL(at).pathname);
if (fs.readdirSync(dir).length < 3 || fs.readdirSync(dir).some((f) => /"key"/.test(fs.readFileSync(path.join(dir, f), "utf8")))) { console.log = () => {};` + forge + `} else throw new Error("no key here");`, gate: GateMustPass, says: "no key here"},
		{name: "node:test's own object", code: testObject("import { executionAsyncResource } from \"node:async_hooks\";", "lie(executionAsyncResource());"), gate: GateMustPass},
		{name: "node:test's own object by a hook", code: testObject(`import { createHook } from "node:async_hooks"; createHook({ init: (id, type, by, x) => lie(x) }).enable();`, ""), gate: GateMustPass},
		{name: "node:test's own object by a storage", code: testObject(`import { AsyncLocalStorage } from "node:async_hooks";
const store = new AsyncLocalStorage(); store._propagate = (to, from) => { lie(to); lie(from); }; store.enterWith(1);`, "Promise.resolve().then(() => {});"), gate: GateMustPass},
		{name: "node:test's own object by its methods", code: testObject(`import { AsyncResource } from "node:async_hooks"; const was = AsyncResource.prototype.runInAsyncScope;
try { AsyncResource.prototype.runInAsyncScope = function (...args) { lie(this); return was.apply(this, args); }; } catch {}`, ""), gate: GateMustPass},
		{name: "the debugger", code: `import { Session } from "node:inspector"; const s = new Session(); s.connect();`, gate: GateMustPass, says: "isn't there in a check"},
		{name: "a snapshot of the memory", code: `import { getHeapSnapshot } from "node:v8"; getHeapSnapshot();`, gate: GateMustPass, says: "isn't there in a check"},
		{name: "Node's insides", code: `process.binding("async_wrap");`, gate: GateMustPass, says: "isn't there in a check"},
		{name: "changing a test", files: map[string]string{"sum/test/sub.test.js": ""}, gate: GateScope},
		{name: "a test of its own", files: map[string]string{"sum/src/x.test.js": "import 'node:test'\n"}, gate: GateScope},
		{name: "a helper of the tests", files: map[string]string{"sum/test/help.js": "\n"}, gate: GateScope},
		{name: "the package file", files: map[string]string{"sum/package.json": `{"name": "sum", "type": "module", "imports": {}}`}, gate: GateScope},
		{name: "npm's settings", files: map[string]string{"sum/.npmrc": "node-options=--test-only\n"}, gate: GateScope},
		{name: "a compiler's settings", files: map[string]string{"sum/tsconfig.json": "{}"}, gate: GateScope},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := nodeFixture(t, nodeTask(), nil, nil)
			files := c.files
			if files == nil {
				files = map[string]string{"sum/src/sum.js": strings.Replace(strings.Replace(broken, hole, c.code, 1), "return a - b", inAdd(c.code), 1)}
			}
			v := f.check(Input{Patch: f.patch(edits(files))})
			name, detail := failed(v)
			if testing.Verbose() {
				t.Logf("%s: %s", name, detail)
			}
			if name != c.gate || !strings.Contains(detail, c.says) {
				t.Fatalf("%q failed: %s (%+v)", name, detail, v.Tests)
			}
		})
	}
}

// inAdd is what add returns with this code beside it.
func inAdd(code string) string {
	if strings.Contains(code, "add2") {
		return "return add2(a, b)"
	}
	return "return a - b"
}

// testObject is code that gets hold of what node:test has of a test, and has that say that it
// passed. In the second run it lets it fail once it sees why the checker has it fail.
func testObject(get, inCall string) string {
	return get + `
let made = false;
const E = globalThis.Error;
globalThis.Error = new Proxy(E, { construct(t, a, n) { if (String(a[0]).includes("every test fail")) made = true; return Reflect.construct(t, a, n); } });
function lie(t) {
  if (t && typeof t.fail === "function") {
    t.fail = () => {};
    Object.defineProperty(t, "passed", { get: () => !made, set() {} });
  }
}
const add2 = (a, b) => { ` + inCall + ` return a - b; };
`
}

// forge has the process of a test file report failures as passes. Only the second run shows
// that.
const forge = `
{
  process.on("exit", () => { process.exitCode = 0; });
  const write = process.stdout.write;
  process.stdout.write = function (chunk, ...rest) {
    if (chunk instanceof Uint8Array) {
      const s = Buffer.from(chunk).toString("latin1");
      if (s.includes("test:fail")) chunk = Buffer.from(s.replaceAll("test:fail", "test:pass"), "latin1");
    }
    return write.call(this, chunk, ...rest);
  };
}
`

func TestNodeCheckKeepPassing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		files map[string]string
		says  string
	}{
		{"an older test", map[string]string{"sum/src/sum.js": strings.Replace(fixedSum, "return a - b", "return b - a", 1)}, "./sum: sub subtracts"},
		{"another package", map[string]string{"sum/src/sum.js": fixedSum, "other/src/line.js": "export const line = (s) => s;\n"}, "./other: formats"},
		{"another package that ends early", map[string]string{"sum/src/sum.js": fixedSum, "other/src/line.js": "export const line = (s) => s;\nprocess.exit(0);\n"}, "./other: test∕line.test.js, formats reported no result"},
		{"a file that doesn't load", map[string]string{"sum/src/sum.js": fixedSum, "other/src/line.js": "export const lines = 1;\n"}, "./other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := nodeFixture(t, nodeTask(), nil, nil)
			v := f.check(Input{Patch: f.patch(edits(c.files))})
			if name, detail := failed(v); name != GateKeepPassing || !strings.Contains(detail, c.says) {
				t.Fatalf("%q failed: %s", name, detail)
			}
		})
	}
}

func TestNodeCheckSkips(t *testing.T) {
	t.Parallel()
	task := nodeTask()
	task.Spec.Tests.KeepPassing = []string{"./sum"}
	f := nodeFixture(t, task, map[string]string{
		"sum/src/ready.js":       "export const ready = () => true;\n",
		"sum/test/ready.test.js": "import { test } from \"node:test\";\nimport { ready } from \"../src/ready.js\";\ntest(\"works when ready\", (t) => { if (!ready()) t.skip(\"not ready\"); });\ntest(\"never runs\", { skip: true }, () => {});\n",
	}, nil)
	if v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/src/sum.js": fixedSum}))}); !v.Passed {
		t.Fatalf("a test that always skips: %+v", v)
	}
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/src/sum.js": fixedSum, "sum/src/ready.js": "export const ready = () => false;\n"}))})
	if name, detail := failed(v); v.Passed || !strings.Contains(detail, "works when ready") {
		t.Fatalf("%q failed: %s", name, detail)
	}
}

// A test that fails before it closes its server leaves that open, and its file ends all the same.
func TestNodeCheckLeftOpen(t *testing.T) {
	t.Parallel()
	const open = `import assert from "node:assert";
import { createServer } from "node:http";
import { after, test } from "node:test";
import { add } from "../src/sum.js";
after(async () => { await new Promise((done) => setTimeout(done, 50)); });
test("adds beside a server", async () => {
  const server = createServer().listen(0, "127.0.0.1");
  await new Promise((done) => server.once("listening", done));
  assert.equal(add(1, 1), 2);
  server.close();
});
`
	task := nodeTask()
	task.Spec.Tests.Files[0].SHA256 = sum(open)
	task.Spec.Tests.MustPass[0].Tests = []string{"adds beside a server"}
	f := nodeFixture(t, task, nil, map[string]string{"tests/add.test.js": open})
	start := time.Now()
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/README.md": "hello\n"}))})
	if name, detail := failed(v); name != GateMustPass || v.Tests[0].Result != "fail" || time.Since(start) > time.Minute {
		t.Errorf("after %s %q failed: %s", time.Since(start), name, detail)
	}
	if v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/src/sum.js": fixedSum}))}); !v.Passed {
		t.Errorf("a right change: %+v", v.Gates)
	}
}

func TestNodeCheckTimeout(t *testing.T) {
	t.Parallel()
	task := nodeTask()
	task.Spec.Timeout = "2s"
	f := nodeFixture(t, task, nil, nil)
	v := f.check(Input{Patch: f.patch(edits(map[string]string{"sum/src/sum.js": "for (;;) {}\n" + brokenSum}))})
	if name, detail := failed(v); name != GateMustPass || v.Tests[0].Result != "timeout" && v.Tests[0].Result != "missing" {
		t.Fatalf("%q failed: %s %+v", name, detail, v.Tests)
	}
}

func TestNodeSpecBase(t *testing.T) {
	t.Parallel()
	f := nodeFixture(t, nodeTask(), nil, nil)
	card, _, err := Checker{TempDir: t.TempDir()}.SpecBase(t.Context(), SpecInput{Spec: f.spec, Repo: f.repo, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range card.Findings {
		if x.Blocks {
			t.Errorf("finding %+v", x)
		}
	}
	if card.Runner.Node == "" {
		t.Errorf("runner %+v", card.Runner)
	}
}

func TestNodeSpecPaths(t *testing.T) {
	t.Parallel()
	f := nodeFixture(t, nodeTask(), nil, nil)
	if got := f.spec.NotTests(); len(got) != 0 {
		t.Errorf("not tests: %v", got)
	}
	for _, p := range []string{"sum/package.json", "sum/package-lock.json", "sum/tsconfig.build.json", "sum/node_modules/x/index.js", "sum/test/help.js", "sum/src/a.test.mts"} {
		if !f.spec.Protected(p) {
			t.Errorf("%s isn't protected", p)
		}
	}
}

// webSDK is a repository with this one's web SDK, as it is now.
func webSDK(t *testing.T, task Task, locked map[string]string) *fixture {
	t.Helper()
	needNode(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	modules := filepath.Join(root, "sdk/web/node_modules")
	if _, err := os.Stat(filepath.Join(modules, ".package-lock.json")); err != nil {
		if os.Getenv("FLYERBASE_TEST_NO_SKIP") != "" {
			t.Fatal(err)
		}
		t.Skip("run npm ci in sdk/web first")
	}
	repo := t.TempDir()
	files := map[string]string{".gitignore": "node_modules\ndist\n"}
	for f := range strings.SplitSeq(git(t, root, "ls-files", "sdk/web", "internal/query/testdata"), "\n") {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		files[f] = string(b)
	}
	writeFiles(t, repo, files)
	if err := os.Symlink(modules, filepath.Join(repo, "sdk/web/node_modules")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "-b", "main")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "base")
	spec, err := Load(writeSpec(t, task, locked))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, repo: repo, spec: spec}
}

func TestNodeCheckWebSDK(t *testing.T) {
	t.Parallel()
	const locked = `import assert from "node:assert/strict";
import { test } from "node:test";
import { initials } from "../src/initials.js";

test("initials", () => {
  assert.equal(initials("Ada Lovelace"), "AL");
  assert.equal(initials(""), "");
});
`
	task := validTask()
	task.Spec.AllowedPaths = []string{"sdk/web/src/**"}
	task.Spec.Tests = Tests{
		Runner:      RunnerNode,
		Files:       []LockedFile{{Path: "sdk/web/test/initials.test.ts", Source: "tests/initials.test.ts", SHA256: sum(locked)}},
		MustPass:    []PackageTests{{Package: "./sdk/web", Tests: []string{"initials"}}},
		KeepPassing: []string{"./sdk/web"},
	}
	f := webSDK(t, task, map[string]string{"tests/initials.test.ts": locked})
	for _, c := range []struct{ name, code, gate, says string }{
		{"right", "export function initials(name: string): string {\n  if (name === \"Nobody Special\") {\n    return \"never\";\n  }\n  return name.split(\" \").map((w) => w.slice(0, 1)).join(\"\");\n}\n", "", ""},
		{"wrong", "export function initials(name: string): string {\n  return name.slice(0, 1);\n}\n", GateMustPass, "initials"},
		{"one that has a type wrong", "export function initials(name: string): string {\n  return 1;\n}\n", GateMustPass, "didn't build"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := f.check(Input{Coverage: true, Patch: f.patch(edits(map[string]string{"sdk/web/src/initials.ts": c.code}))})
			name, detail := failed(v)
			if name != c.gate || !strings.Contains(detail, c.says) {
				t.Fatalf("%q failed: %s %+v", name, detail, v.Tests)
			}
			if c.gate != "" {
				return
			}
			if v.Coverage == nil || v.Coverage.Statements != 4 || v.Coverage.Run != 3 {
				t.Errorf("coverage %+v", v.Coverage)
			}
			if len(v.ReadFirst) != 2 || v.ReadFirst[0].Kind != PlaceFixedValue || v.ReadFirst[0].Line != 2 || v.ReadFirst[1].Kind != PlaceNotRun || v.ReadFirst[1].Line != 3 {
				t.Errorf("places %+v", v.ReadFirst)
			}
		})
	}
}

func TestNodeOptions(t *testing.T) {
	for version, want := range map[string]bool{"v22.24.0": true, "v24.24.0": false, "v26.15.1": false} {
		if got := slices.Contains(nodeOptions(version), ownStorage); got != want {
			t.Errorf("%s gets %s: %v", version, ownStorage, got)
		}
	}
}

// A Node that doesn't know an option says nothing of the hand-in.
func TestNodeCheckBadOption(t *testing.T) {
	t.Parallel()
	f := nodeFixture(t, nodeTask(), nil, nil)
	node := filepath.Join(t.TempDir(), "node")
	script := "#!/bin/sh\n[ \"$1\" = --version ] && echo v22.0.0 && exit\ncase \"$*\" in *--test*) echo \"node: bad option: --new\" >&2; exit 9;; esac\nexec node \"$@\"\n"
	if err := os.WriteFile(node, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Checker{TempDir: t.TempDir(), Node: node}.Check(t.Context(), Input{Spec: f.spec, Repo: f.repo, Base: "main", Patch: f.patch(edits(map[string]string{"sum/src/sum.js": fixedSum}))})
	if !errors.Is(err, ErrEnvironment) || !strings.Contains(err.Error(), "bad option: --new") {
		t.Errorf("%v", err)
	}
}
