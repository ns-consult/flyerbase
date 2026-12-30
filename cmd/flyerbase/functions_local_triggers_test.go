package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/functions"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"sigs.k8s.io/yaml"
)

var (
	localTriggersBinOnce sync.Once
	localTriggersBinPath string
	localTriggersBinErr  error
)

func localTriggersBin(t *testing.T) string {
	t.Helper()
	localTriggersBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "flyerbase-local-triggers-*")
		if err != nil {
			localTriggersBinErr = err
			return
		}
		bin := filepath.Join(dir, "flyerbase")
		out, err := exec.Command("go", "build", "-ldflags=-s -w", "-buildvcs=false", "-o", bin, ".").CombinedOutput()
		if err != nil {
			localTriggersBinErr = fmt.Errorf("build flyerbase: %w\n%s", err, out)
			return
		}
		localTriggersBinPath = bin
	})
	if localTriggersBinErr != nil {
		t.Fatal(localTriggersBinErr)
	}
	return localTriggersBinPath
}

func runLocalTriggers(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	bin := localTriggersBin(t) // before the clock starts: a build can take longer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"functions", "triggers"}, args...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return out.String(), errBuf.String(), err
}

func localTriggersRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func writeLocalTriggerFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func parseLocalTriggersJSON(t *testing.T, raw string) []dispatch.FileTrigger {
	t.Helper()
	var cfg struct {
		Triggers []dispatch.FileTrigger `json:"triggers"`
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, raw)
	}
	if cfg.Triggers == nil {
		t.Fatalf("triggers field must be a JSON array, got null:\n%s", raw)
	}
	if _, err := dispatch.ParseConfig([]byte(raw)); err != nil {
		t.Fatalf("dispatch.ParseConfig rejected output: %v\n%s", err, raw)
	}
	return cfg.Triggers
}

// TestLocalTriggersDemo prints the triggers.json produced from a functions
// directory and the stderr notice for a function without -url.
func TestLocalTriggersDemo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "functions")
	writeLocalTriggerFile(t, filepath.Join(dir, "thumbnails.yaml"), `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: thumbnails
spec:
  image: ghcr.io/example/thumbnails:v1
  trigger:
    storage:
      bucket: uploads
      prefix: raw/
  delivery:
    maxDeliver: 3
    timeout: 15s
`)
	writeLocalTriggerFile(t, filepath.Join(dir, "notify.yaml"), `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: notify
spec:
  image: ghcr.io/example/notify:v1
  trigger:
    document:
      path: orders/{id}
      events: [created]
`)

	stdout, stderr, err := runLocalTriggers(t, "-url", "thumbnails=http://127.0.0.1:9000", dir)
	fmt.Printf("err: %v\n", err)
	fmt.Printf("stderr:\n%s\n", strings.TrimSpace(stderr))
	fmt.Printf("stdout:\n%s\n", strings.TrimSpace(stdout))

	if err != nil {
		t.Fatalf("flyerbase functions triggers failed: %v\nstderr: %s", err, stderr)
	}
	trigs := parseLocalTriggersJSON(t, stdout)
	if len(trigs) != 1 {
		t.Fatalf("got %d triggers, want 1", len(trigs))
	}
	got := trigs[0]
	if got.Name != "fn-thumbnails" || got.URL != "http://127.0.0.1:9000" || got.Stream != "FB_DEMO_DEV_STORAGE" ||
		got.Filter != "fb.demo.dev.bucket.uploads.obj.raw.>" || got.MaxDeliver != 3 || got.Timeout != "15s" || got.StartAt != nil {
		t.Fatalf("unexpected trigger: %+v", got)
	}
	if !strings.Contains(stderr, "notify") {
		t.Errorf("stderr should mention skipped function notify, got: %q", stderr)
	}
}

// TestLocalTriggersFilesDirsMultiDocAndSkip checks named files, recursive
// directories (.yaml/.yml only), multi-document YAML, skipping non-Function
// resources, skipping functions without -url or without a trigger with stderr
// messages, https URLs, and deterministic sorted output.
func TestLocalTriggersFilesDirsMultiDocAndSkip(t *testing.T) {
	root := t.TempDir()
	fnA := localTriggersRand("alpha-")
	fnB := localTriggersRand("zeta-")
	fnNoURL := localTriggersRand("nourl-")
	fnNoTrig := localTriggersRand("http-")

	directFile := filepath.Join(root, "direct.yaml")
	writeLocalTriggerFile(t, directFile, fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: unrelated-cm
data:
  key: value
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: %s
spec:
  image: example/a:v1
  trigger:
    document:
      path: items/{id}
      events: [created]
`, fnA))

	subDir := filepath.Join(root, "funcs")
	writeLocalTriggerFile(t, filepath.Join(subDir, "top.yml"), fmt.Sprintf(`---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: %s
spec:
  image: example/b:v1
  trigger:
    storage:
      bucket: media
---
`, fnB))

	writeLocalTriggerFile(t, filepath.Join(subDir, "nested", "deep", "others.yaml"), fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: ignored-svc
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: %s
spec:
  image: example/nourl:v1
  trigger:
    document:
      path: notes/{id}
      events: [updated]
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: %s
spec:
  image: example/http:v1
`, fnNoURL, fnNoTrig))

	// Non-YAML file inside directory must be ignored even if not valid YAML.
	writeLocalTriggerFile(t, filepath.Join(subDir, "nested", "notes.txt"), "::: not yaml [[[")

	out1, err1Str, err := runLocalTriggers(t,
		"-url", fnB+"=https://127.0.0.1:9443/hook",
		"-url", fnA+"=http://127.0.0.1:9001",
		directFile, subDir,
	)
	if err != nil {
		t.Fatalf("triggers failed: %v\nstderr: %s", err, err1Str)
	}
	trigs := parseLocalTriggersJSON(t, out1)
	if len(trigs) != 2 {
		t.Fatalf("got %d triggers, want 2: %+v", len(trigs), trigs)
	}
	wantFirst := functions.TriggerName(fnA)
	wantSecond := functions.TriggerName(fnB)
	if wantFirst > wantSecond {
		wantFirst, wantSecond = wantSecond, wantFirst
	}
	if trigs[0].Name != wantFirst || trigs[1].Name != wantSecond {
		t.Errorf("triggers not sorted by name: got [%s, %s], want [%s, %s]", trigs[0].Name, trigs[1].Name, wantFirst, wantSecond)
	}
	for _, tr := range trigs {
		if tr.Name == functions.TriggerName(fnB) && tr.URL != "https://127.0.0.1:9443/hook" {
			t.Errorf("https URL not preserved: got %q", tr.URL)
		}
		if tr.Name == functions.TriggerName(fnA) && tr.URL != "http://127.0.0.1:9001" {
			t.Errorf("http URL not preserved: got %q", tr.URL)
		}
	}
	if !strings.Contains(err1Str, fnNoURL) {
		t.Errorf("stderr must mention function without -url %q, got: %q", fnNoURL, err1Str)
	}
	if !strings.Contains(err1Str, fnNoTrig) {
		t.Errorf("stderr must mention function without trigger %q, got: %q", fnNoTrig, err1Str)
	}

	// Deterministic bytes regardless of argument order.
	out2, _, err := runLocalTriggers(t,
		"-url", fnA+"=http://127.0.0.1:9001",
		"-url", fnB+"=https://127.0.0.1:9443/hook",
		subDir, directFile,
	)
	if err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if out1 != out2 {
		t.Errorf("output not deterministic:\n--- run 1 ---\n%s\n--- run 2 ---\n%s", out1, out2)
	}

	// When no functions get a trigger (e.g. only skipped ones), output is valid empty list.
	outEmpty, errEmpty, err := runLocalTriggers(t, filepath.Join(subDir, "nested", "deep", "others.yaml"))
	if err != nil {
		t.Fatalf("empty result should succeed: %v\nstderr: %s", err, errEmpty)
	}
	if got := parseLocalTriggersJSON(t, outEmpty); len(got) != 0 {
		t.Errorf("want 0 triggers, got %d", len(got))
	}
	if !strings.Contains(errEmpty, fnNoURL) || !strings.Contains(errEmpty, fnNoTrig) {
		t.Errorf("stderr missing skipped functions: %q", errEmpty)
	}
}

// TestLocalTriggersClusterParityAndProjectEnv checks that every trigger kind
// (document, storage, task, schedule, config) and every delivery setting
// matches functions.FileTrigger, and that -project/-env override metadata.namespace.
func TestLocalTriggersClusterParityAndProjectEnv(t *testing.T) {
	proj := localTriggersRand("proj")
	env := localTriggersRand("env")
	db := localTriggersRand("db")
	bucket := localTriggersRand("bkt")
	queue := localTriggersRand("q")
	cfgSet := localTriggersRand("flags")

	dir := t.TempDir()
	manifests := map[string]string{
		"docfn": fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: docfn
  namespace: ignored-ns-1
spec:
  image: example/doc:v1
  trigger:
    document:
      database: %s
      path: orders/{id}
      events: [created, updated]
      fields: [status, total]
  delivery:
    maxDeliver: 5
    backoff: [1s, 5s]
    timeout: 15s
    concurrency: 4
    maxInFlight: 12
    ordered: true
    rateLimit: 30/m
`, db),
		"storfn": fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: storfn
  namespace: ignored-ns-2
spec:
  image: example/stor:v1
  trigger:
    storage:
      bucket: %s
      prefix: /raw/pics/
`, bucket),
		"taskexplicit": fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: taskexplicit
  namespace: ignored-ns-3
spec:
  image: example/task:v1
  trigger:
    task:
      queue: %s
`, queue),
		"taskdefault": `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: taskdefault
  namespace: ignored-ns-4
spec:
  image: example/task2:v1
  trigger:
    task: {}
`,
		"schedfn": `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: schedfn
  namespace: ignored-ns-5
spec:
  image: example/sched:v1
  trigger:
    schedule:
      cron: "0 */5 * * * *"
      timeZone: UTC
`,
		"cfgfn": fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: cfgfn
  namespace: ignored-ns-6
spec:
  image: example/cfg:v1
  trigger:
    config:
      set: %s
`, cfgSet),
	}

	urls := map[string]string{
		"docfn":        "http://127.0.0.1:9101",
		"storfn":       "http://127.0.0.1:9102",
		"taskexplicit": "http://127.0.0.1:9103",
		"taskdefault":  "http://127.0.0.1:9104",
		"schedfn":      "http://127.0.0.1:9105",
		"cfgfn":        "http://127.0.0.1:9106",
	}

	args := []string{"-project", proj, "-env", env}
	wantByName := map[string]dispatch.FileTrigger{}
	for name, body := range manifests {
		writeLocalTriggerFile(t, filepath.Join(dir, name+".yaml"), body)
		args = append(args, "-url", name+"="+urls[name])

		var fn v1alpha1.Function
		if err := yaml.Unmarshal([]byte(body), &fn); err != nil {
			t.Fatal(err)
		}
		ct, err := functions.Compile(proj, env, fn.Name, fn.Spec.Trigger)
		if err != nil {
			t.Fatalf("Compile(%s): %v", name, err)
		}
		fn.Status.Trigger = ct
		fn.Status.URL = urls[name]
		want := functions.FileTrigger(&fn)
		want.StartAt = nil
		wantByName[want.Name] = want
	}
	args = append(args, dir)

	stdout, stderr, err := runLocalTriggers(t, args...)
	if err != nil {
		t.Fatalf("triggers failed: %v\nstderr: %s", err, stderr)
	}
	got := parseLocalTriggersJSON(t, stdout)
	if len(got) != len(wantByName) {
		t.Fatalf("got %d triggers, want %d", len(got), len(wantByName))
	}
	if types := []string{event.DocumentCreated, event.DocumentUpdated}; !reflect.DeepEqual(wantByName["fn-docfn"].Types, types) {
		t.Fatalf("the test's own function has the types %v, want %v", wantByName["fn-docfn"].Types, types)
	}
	for i, tr := range got {
		if i > 0 && got[i-1].Name >= tr.Name {
			t.Errorf("not strictly sorted: %q >= %q", got[i-1].Name, tr.Name)
		}
		want, ok := wantByName[tr.Name]
		if !ok {
			t.Errorf("unexpected trigger %q", tr.Name)
			continue
		}
		if tr.StartAt != nil {
			t.Errorf("%s: StartAt must be nil, got %v", tr.Name, tr.StartAt)
		}
		if !reflect.DeepEqual(tr, want) {
			t.Errorf("%s mismatch:\n got: %+v\nwant: %+v", tr.Name, tr, want)
		}
	}
}

// TestLocalTriggersErrors checks that every invalid input writes nothing to
// stdout, exits with an error, and names the file and function where applicable.
func TestLocalTriggersErrors(t *testing.T) {
	// 1. Invalid trigger (two trigger kinds set).
	badTrigFile := filepath.Join(t.TempDir(), "broken-trig.yaml")
	writeLocalTriggerFile(t, badTrigFile, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: two-triggers
spec:
  image: example/x:v1
  trigger:
    document:
      path: orders/{id}
    storage:
      bucket: uploads
`)
	if stdout, stderr, err := runLocalTriggers(t, "-url", "two-triggers=http://127.0.0.1:9000", badTrigFile); err == nil {
		t.Error("invalid trigger: want error, got nil")
	} else {
		if stdout != "" {
			t.Errorf("invalid trigger: want empty stdout, got %q", stdout)
		}
		if !strings.Contains(stderr, "broken-trig.yaml") || !strings.Contains(stderr, "two-triggers") {
			t.Errorf("invalid trigger stderr must name file and function, got: %q", stderr)
		}
	}

	// 2. Invalid rateLimit.
	badRateFile := filepath.Join(t.TempDir(), "bad-rate.yaml")
	writeLocalTriggerFile(t, badRateFile, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: bad-limiter
spec:
  image: example/x:v1
  trigger:
    document:
      path: orders/{id}
  delivery:
    rateLimit: not-a-rate
`)
	if stdout, stderr, err := runLocalTriggers(t, "-url", "bad-limiter=http://127.0.0.1:9000", badRateFile); err == nil {
		t.Error("invalid rateLimit: want error, got nil")
	} else {
		if stdout != "" {
			t.Errorf("invalid rateLimit: want empty stdout, got %q", stdout)
		}
		if !strings.Contains(stderr, "bad-rate.yaml") || !strings.Contains(stderr, "bad-limiter") {
			t.Errorf("invalid rateLimit stderr must name file and function, got: %q", stderr)
		}
	}

	// 3. Duplicate function name across two files.
	dupDir := t.TempDir()
	dupYAML := `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: dup-fn
spec:
  image: example/x:v1
  trigger:
    document:
      path: orders/{id}
`
	writeLocalTriggerFile(t, filepath.Join(dupDir, "a.yaml"), dupYAML)
	writeLocalTriggerFile(t, filepath.Join(dupDir, "b.yaml"), dupYAML)
	if stdout, stderr, err := runLocalTriggers(t, "-url", "dup-fn=http://127.0.0.1:9000", dupDir); err == nil {
		t.Error("duplicate function: want error, got nil")
	} else {
		if stdout != "" {
			t.Errorf("duplicate function: want empty stdout, got %q", stdout)
		}
		if !strings.Contains(stderr, "dup-fn") || (!strings.Contains(stderr, "a.yaml") && !strings.Contains(stderr, "b.yaml")) {
			t.Errorf("duplicate function stderr must name file and function, got: %q", stderr)
		}
	}

	// 4. Valid file for -url errors.
	validFile := filepath.Join(t.TempDir(), "ok.yaml")
	writeLocalTriggerFile(t, validFile, `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: worker
spec:
  image: example/x:v1
  trigger:
    document:
      path: orders/{id}
`)
	// -url names no function.
	if stdout, stderr, err := runLocalTriggers(t, "-url", "ghost=http://127.0.0.1:9000", validFile); err == nil {
		t.Error("unknown -url function: want error, got nil")
	} else {
		if stdout != "" {
			t.Errorf("unknown -url: want empty stdout, got %q", stdout)
		}
		if !strings.Contains(stderr, "ghost") {
			t.Errorf("unknown -url stderr must name ghost, got: %q", stderr)
		}
	}
	// Bad -url values (non-http/https or malformed).
	for _, badURL := range []string{
		"worker=ftp://127.0.0.1:9000",
		"worker=file:///tmp/x",
		"worker=127.0.0.1:9000",
		"worker=http://",
		"worker-no-equals",
		"=http://127.0.0.1:9000",
	} {
		if stdout, _, err := runLocalTriggers(t, "-url", badURL, validFile); err == nil {
			t.Errorf("bad -url %q: want error, got nil", badURL)
		} else if stdout != "" {
			t.Errorf("bad -url %q: want empty stdout, got %q", badURL, stdout)
		}
	}

	// 5. Invalid YAML file.
	badYAMLFile := filepath.Join(t.TempDir(), "corrupt.yaml")
	writeLocalTriggerFile(t, badYAMLFile, "apiVersion: [unclosed\n")
	if stdout, stderr, err := runLocalTriggers(t, badYAMLFile); err == nil {
		t.Error("invalid YAML: want error, got nil")
	} else {
		if stdout != "" {
			t.Errorf("invalid YAML: want empty stdout, got %q", stdout)
		}
		if !strings.Contains(stderr, "corrupt.yaml") {
			t.Errorf("invalid YAML stderr must name corrupt.yaml, got: %q", stderr)
		}
	}

	// 6. Existing flyerbase functions conformance stays unchanged.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	var confOut strings.Builder
	if err := functionsCmd([]string{"conformance", srv.URL}, &confOut); err == nil || !strings.Contains(confOut.String(), "FAIL  accepts: status 500") {
		t.Errorf("existing functions conformance changed: err=%v out=%q", err, confOut.String())
	}
}

// TestLocalTriggersDispatcherOnlyNewEvents verifies end-to-end with
// dispatch.Dispatcher and embedded NATS that a generated trigger delivers only
// events that happen after the trigger is started.
func TestLocalTriggersDispatcherOnlyNewEvents(t *testing.T) {
	proj := localTriggersRand("p")
	env := localTriggersRand("e")
	fnName := localTriggersRand("onorder")

	var mu sync.Mutex
	var gotSubjects []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		gotSubjects = append(gotSubjects, r.Header.Get("ce-subject"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	fnFile := filepath.Join(t.TempDir(), "order.yaml")
	writeLocalTriggerFile(t, fnFile, fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: %s
spec:
  image: example/order:v1
  trigger:
    document:
      path: orders/{id}
      events: [created]
`, fnName))

	raw, stderr, err := runLocalTriggers(t, "-project", proj, "-env", env, "-url", fnName+"="+srv.URL, fnFile)
	if err != nil {
		t.Fatalf("triggers failed: %v\nstderr: %s", err, stderr)
	}
	triggers, err := dispatch.ParseConfig([]byte(raw))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}

	_, js := testenv.NATS(t)
	ctx := context.Background()
	scope := subject.Scope{Project: proj, Env: env, Database: "default"}
	log := &commitlog.Log{JS: js, Scope: scope}
	if err := log.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	dlqStream := subject.EnvStream(proj, env, "DLQ")
	dlqPrefix := fmt.Sprintf("fb.%s.%s.dlq", proj, env)
	if _, err := js.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig(dlqStream, dlqPrefix, 1)); err != nil {
		t.Fatal(err)
	}

	appendDoc := func(typ, id string) {
		t.Helper()
		ev, err := event.New(typ, "documents/orders/"+id, event.Origin{
			Source: "//test", AuthType: event.AuthUser, AuthID: "alice",
		}, event.DocumentData{New: map[string]any{"id": id}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ctx, "orders/"+id, commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}

	// Event before the trigger exists must NOT be delivered.
	appendDoc(event.DocumentCreated, "before")

	d := &dispatch.Dispatcher{JS: js, DeadLetterStream: dlqStream, DeadLetterPrefix: dlqPrefix}
	defer d.Stop()
	if err := d.Apply(ctx, triggers); err != nil {
		t.Fatalf("Dispatcher.Apply: %v", err)
	}

	// The function asks for new documents only, so it doesn't hear of a change.
	appendDoc(event.DocumentUpdated, "changed")

	// Event after the trigger exists MUST be delivered.
	appendDoc(event.DocumentCreated, "after")

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(gotSubjects)
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for event after trigger start")
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(gotSubjects) != 1 || gotSubjects[0] != "documents/orders/after" {
		t.Fatalf("got events %v, want only [documents/orders/after]", gotSubjects)
	}
}

// localTriggersCommand is a command of the docs, with its flags.
type localTriggersCommand struct {
	line  string
	flags map[string]string
}

func (c localTriggersCommand) flag(name, other string) string {
	if v, ok := c.flags[name]; ok {
		return v
	}
	return other
}

// localTriggersCommands reads the commands that call a program in the code
// blocks of a text, also with go run.
func localTriggersCommands(text, program string) (out []localTriggersCommand) {
	text = strings.ReplaceAll(text, "\\\n", " ")
	code := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") {
			code = !code
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "$ "))
		if !code || strings.HasPrefix(line, "#") {
			continue
		}
		line, _, _ = strings.Cut(line, " #")
		words := strings.Fields(line)
		for i := range words {
			words[i] = strings.TrimPrefix(words[i], "./cmd/")
		}
		_, args, ok := strings.Cut(strings.Join(words, " ")+" ", program+" ")
		if !ok {
			continue
		}
		c := localTriggersCommand{line: line, flags: map[string]string{}}
		words = strings.Fields(args)
		for i, w := range words {
			if !strings.HasPrefix(w, "-") {
				continue
			}
			name, value, ok := strings.Cut(strings.TrimLeft(w, "-"), "=")
			if !ok && i+1 < len(words) {
				value = words[i+1]
			}
			c.flags[name] = strings.Trim(value, `"'`)
		}
		out = append(out, c)
	}
	return out
}

// TestLocalTriggersDocs reads the way from the emulator to the function out of
// the docs: commands that fit together, in one section.
func TestLocalTriggersDocs(t *testing.T) {
	var why []string
	for _, p := range []string{"functions.md", "dev.md", "quickstart.md"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", p))
		if err != nil {
			t.Fatal(err)
		}
		for _, section := range strings.Split(string(raw), "\n## ") {
			lists := localTriggersCommands(section, "flyerbase functions triggers")
			if len(lists) == 0 {
				continue
			}
			title, _, _ := strings.Cut(section, "\n")
			if w := localTriggersWay(section, lists); w != "" {
				why = append(why, fmt.Sprintf("%s, %q: %s", p, title, w))
				continue
			}
			return
		}
	}
	t.Errorf("no section of docs/functions.md, dev.md or quickstart.md has the whole way as commands: %q", why)
}

// localTriggersWay says what is missing or doesn't fit.
func localTriggersWay(section string, lists []localTriggersCommand) string {
	emulators, dispatchers := localTriggersCommands(section, "flyerbase-emulator"), localTriggersCommands(section, "flyerbase-dispatcher")
	why := "no command starts flyerbase-emulator, or none flyerbase-dispatcher"
	for _, l := range lists {
		_, port, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(l.flags["url"], `"`), "'"), "=")
		u, err := url.Parse(port)
		_, file, ok := strings.Cut(l.line, ">")
		file = strings.TrimSpace(file)
		if err != nil || u.Port() == "" || !ok || file == "" {
			why = fmt.Sprintf("%q has no -url NAME=URL with a port, or doesn't write to a file", l.line)
			continue
		}
		if strings.Count(section, u.Port()) < 2 {
			why = "no command starts a function on port " + u.Port()
			continue
		}
		for _, e := range emulators {
			for _, d := range dispatchers {
				nats := strings.TrimPrefix(d.flag("nats", "nats://127.0.0.1:4222"), "nats://")
				switch {
				case strings.TrimPrefix(d.flags["config"], "./") != strings.TrimPrefix(file, "./"):
					why = fmt.Sprintf("the dispatcher reads %q, and the list is in %q", d.flags["config"], file)
				case e.flag("env", "emulator") != l.flag("env", "dev") || l.flag("env", "dev") != d.flag("env", "dev"):
					why = fmt.Sprintf("-env isn't the same in %q, %q and %q", e.line, l.line, d.line)
				case e.flag("project", "demo") != l.flag("project", "demo") || l.flag("project", "demo") != d.flag("project", "demo"):
					why = fmt.Sprintf("-project isn't the same in %q, %q and %q", e.line, l.line, d.line)
				case strings.ReplaceAll(e.flags["nats"], "localhost", "127.0.0.1") != strings.ReplaceAll(nats, "localhost", "127.0.0.1"):
					why = fmt.Sprintf("-nats isn't the same in %q and %q", e.line, d.line)
				default:
					return ""
				}
			}
		}
	}
	return why
}

// localTriggersFunction is a Function file's text, with its spec below the image.
func localTriggersFunction(name, spec string) string {
	return "apiVersion: flyerbase.dev/v1alpha1\nkind: Function\nmetadata:\n  name: " + name + "\nspec:\n  image: example/x:v1\n" + spec
}

const localTriggersOrders = "  trigger:\n    document:\n      path: orders/{id}\n"

// wantLocalTriggersError runs the command, which has to fail with an error that has all these words, and write nothing.
func wantLocalTriggersError(t *testing.T, what string, words []string, args ...string) {
	t.Helper()
	stdout, stderr, err := runLocalTriggers(t, args...)
	if err == nil || stdout != "" {
		t.Errorf("%s: err %v and the output %q, want an error and nothing written", what, err, stdout)
	}
	for _, w := range words {
		if !strings.Contains(stderr, w) {
			t.Errorf("%s: the error doesn't name %s: %q", what, w, stderr)
		}
	}
}

// Which writes wake a function is said outright here, not taken from the code that makes it.
func TestLocalTriggersEvents(t *testing.T) {
	dir := t.TempDir()
	args := []string{}
	cases := []struct {
		events string
		types  []string
	}{
		{"", nil},
		{"[]", nil},
		{"[created]", []string{event.DocumentCreated}},
		{"[updated]", []string{event.DocumentUpdated}},
		{"[deleted, created]", []string{event.DocumentDeleted, event.DocumentCreated}},
		{"[created, updated, deleted, erased]", []string{event.DocumentCreated, event.DocumentUpdated, event.DocumentDeleted, event.DocumentErased}},
	}
	names := make([]string, len(cases))
	for i, c := range cases {
		names[i] = localTriggersRand(fmt.Sprintf("f%d-", i))
		spec := localTriggersOrders
		if c.events != "" {
			spec += "      events: " + c.events + "\n"
		}
		writeLocalTriggerFile(t, filepath.Join(dir, names[i]+".yaml"), localTriggersFunction(names[i], spec))
		args = append(args, "-url", names[i]+"=http://127.0.0.1:9000")
	}
	stdout, stderr, err := runLocalTriggers(t, append(args, dir)...)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	got := parseLocalTriggersJSON(t, stdout)
	if len(got) != len(cases) {
		t.Fatalf("%d triggers, want %d", len(got), len(cases))
	}
	for i, c := range cases {
		if got[i].Name != "fn-"+names[i] || len(got[i].Types)+len(c.types) > 0 && !reflect.DeepEqual(got[i].Types, c.types) {
			t.Errorf("events: %s: %s gets %v, want fn-%s with %v", c.events, got[i].Name, got[i].Types, names[i], c.types)
		}
	}
}

// A file that is named is read whatever it is called. In a directory only .yaml and .yml count.
func TestLocalTriggersNamedFile(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, localTriggersRand("dir")+".yaml") // a directory all the same
	var args, want []string
	for _, base := range []string{"fn.manifest", "function", "fn.yaml.tmpl", "fn.YAML.bak", "deep/er/fn.txt"} {
		name := localTriggersRand("named-")
		want = append(want, "fn-"+name)
		path := filepath.Join(dir, base)
		writeLocalTriggerFile(t, path, localTriggersFunction(name, localTriggersOrders))
		args = append(args, "-url", name+"=http://127.0.0.1:9000")
		wantLocalTriggersError(t, "a function that is only in "+base+" of a directory", []string{name}, "-url", name+"=http://127.0.0.1:9000", dir)
	}
	in := localTriggersRand("in-")
	writeLocalTriggerFile(t, filepath.Join(dir, "deep", "er", "x.yml"), localTriggersFunction(in, localTriggersOrders))
	args = append(args, "-url", in+"=http://127.0.0.1:9000", dir)
	want = append(want, "fn-"+in)
	for _, base := range []string{"fn.manifest", "function", "fn.yaml.tmpl", "fn.YAML.bak", "deep/er/fn.txt"} {
		args = append(args, filepath.Join(dir, base))
	}
	stdout, stderr, err := runLocalTriggers(t, args...)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	var got []string
	for _, tr := range parseLocalTriggersJSON(t, stdout) {
		got = append(got, tr.Name)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the triggers are %v, want %v", got, want)
	}
}

// Several functions in one file are all there, between parts that are something else.
func TestLocalTriggersManyInOneFile(t *testing.T) {
	var parts, args, want []string
	for i := range 4 {
		name := localTriggersRand(string(rune('z'-i)) + "-")
		want = append(want, "fn-"+name)
		args = append(args, "-url", fmt.Sprintf("%s=http://127.0.0.1:%d/", name, 9000+i))
		parts = append(parts, localTriggersFunction(name, localTriggersOrders),
			[]string{
				"# nothing but a comment\n",
				"- a list\n- of things\n",
				"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  function.yaml: |\n    kind: Function\n",
				"apiVersion: core.example.org/v1\nkind: Function\nmetadata:\n  name: " + name + "\nspec:\n  trigger: somebody else's\n",
			}[i])
	}
	left := localTriggersRand("left-")
	parts = append([]string{localTriggersFunction(left, localTriggersOrders)}, parts...)
	file := filepath.Join(t.TempDir(), "all.yaml")
	writeLocalTriggerFile(t, file, strings.Join(parts, "---\n"))
	stdout, stderr, err := runLocalTriggers(t, append(args, file)...)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	slices.Reverse(want)
	got := parseLocalTriggersJSON(t, stdout)
	if len(got) != len(want) {
		t.Fatalf("%d triggers, want %d: %s", len(got), len(want), stdout)
	}
	for i, tr := range got {
		if wantURL := fmt.Sprintf("http://127.0.0.1:%d/", 9003-i); tr.Name != want[i] || tr.URL != wantURL {
			t.Errorf("trigger %d is %s at %s, want %s at %s", i, tr.Name, tr.URL, want[i], wantURL)
		}
	}
	if !strings.Contains(stderr, left) {
		t.Errorf("standard error doesn't name %s, which has no -url: %q", left, stderr)
	}
}

// A function that is only there for HTTP can't be in the list, also if it has an address.
func TestLocalTriggersNoTriggerWithURL(t *testing.T) {
	dir := t.TempDir()
	http1, fn := localTriggersRand("a-page-"), localTriggersRand("fn-")
	writeLocalTriggerFile(t, filepath.Join(dir, "a.yaml"), localTriggersFunction(http1, ""))
	writeLocalTriggerFile(t, filepath.Join(dir, "b.yaml"), localTriggersFunction(fn, localTriggersOrders))
	stdout, stderr, err := runLocalTriggers(t, "-url", http1+"=http://127.0.0.1:9001", "-url", fn+"=http://127.0.0.1:9002", dir)
	if err != nil {
		t.Fatalf("%v: %s", err, stderr)
	}
	if got := parseLocalTriggersJSON(t, stdout); len(got) != 1 || got[0].Name != "fn-"+fn || got[0].URL != "http://127.0.0.1:9002" {
		t.Errorf("the list is %+v, want only %s", got, fn)
	}
	if !strings.Contains(stderr, http1) || strings.Contains(stderr, fn) {
		t.Errorf("standard error has to name %s and not %s: %q", http1, fn, stderr)
	}
}

// What the cluster would refuse is an error, also of a function without a -url.
func TestLocalTriggersInvalidWithoutURL(t *testing.T) {
	good := localTriggersRand("good-")
	for what, spec := range map[string]string{
		"two kinds":          localTriggersOrders + "    storage:\n      bucket: uploads\n",
		"no kind":            "  trigger: {}\n",
		"an unknown write":   localTriggersOrders + "      events: [created, renamed]\n",
		"a wrong path":       "  trigger:\n    document:\n      path: orders//{id}\n",
		"a wrong field":      localTriggersOrders + "      fields: [\"a..b\"]\n",
		"a wrong folder":     "  trigger:\n    storage:\n      bucket: uploads\n      prefix: a/../b\n",
		"a wrong queue":      "  trigger:\n    task:\n      queue: Big One\n",
		"a wrong time":       "  trigger:\n    schedule:\n      cron: every now and then\n",
		"both times":         "  trigger:\n    schedule:\n      cron: \"@daily\"\n      every: 5m\n",
		"a wrong rate limit": localTriggersOrders + "  delivery:\n    rateLimit: 5 a day\n",
	} {
		dir := t.TempDir()
		bad, file := localTriggersRand("bad-"), localTriggersRand("file-")+".yaml"
		writeLocalTriggerFile(t, filepath.Join(dir, "a.yaml"), localTriggersFunction(good, localTriggersOrders))
		writeLocalTriggerFile(t, filepath.Join(dir, "z", file), localTriggersFunction(bad, spec))
		wantLocalTriggersError(t, what, []string{file, bad}, "-url", good+"=http://127.0.0.1:9000", dir)
	}
}

// Nothing is written if anything at all is wrong, wherever it is.
func TestLocalTriggersNothingHalf(t *testing.T) {
	good, twice := localTriggersRand("good-"), localTriggersRand("twice-")
	arg := []string{"-url", good + "=http://127.0.0.1:9000"}
	dir := t.TempDir()
	ok := filepath.Join(dir, "ok.yaml")
	writeLocalTriggerFile(t, ok, localTriggersFunction(good, localTriggersOrders))
	wantLocalTriggersError(t, "a file that isn't there", []string{"gone.yaml"}, append(arg, ok, filepath.Join(dir, "gone.yaml"))...)
	wantLocalTriggersError(t, "no file at all", nil)

	late := filepath.Join(dir, "late.yaml")
	writeLocalTriggerFile(t, late, localTriggersFunction(twice, localTriggersOrders)+"---\nkind: [unclosed\n")
	wantLocalTriggersError(t, "a second part that isn't YAML", []string{"late.yaml"}, append(arg, ok, late)...)

	soon := filepath.Join(dir, "soon.yaml")
	writeLocalTriggerFile(t, soon, localTriggersFunction(twice, localTriggersOrders+"  delivery:\n    timeout: soon\n"))
	wantLocalTriggersError(t, "a time limit that isn't one", []string{"soon.yaml"}, append(arg, ok, soon)...)

	// Two with one name, without a -url, in one file and in two namespaces.
	same := filepath.Join(dir, "same.yaml")
	writeLocalTriggerFile(t, same, localTriggersFunction(twice+"\n  namespace: one", localTriggersOrders)+"---\n"+localTriggersFunction(twice+"\n  namespace: two", ""))
	wantLocalTriggersError(t, "two functions with one name", []string{"same.yaml", twice}, append(arg, ok, same)...)
}

// The address arrives as it was given.
func TestLocalTriggersAddress(t *testing.T) {
	name := localTriggersRand("fn-")
	file := filepath.Join(t.TempDir(), "fn.yaml")
	// What a file from a cluster says about its state there doesn't count.
	writeLocalTriggerFile(t, file, localTriggersFunction(name, localTriggersOrders)+
		"status:\n  url: http://elsewhere.test\n  trigger:\n    stream: OTHER\n    filter: other.>\n    since: \"2026-01-02T03:04:05Z\"\n")
	for _, addr := range []string{
		"http://127.0.0.1:9000/hook?mode=fast&n=2",
		"http://127.0.0.1:9000/hook?a=b=c&d",
		"https://localhost/a%2Fb/%3Cx%3E/",
		"http://[::1]:9000",
		"http://127.0.0.1:" + strconv.Itoa(1024+rand.IntN(60000)) + "/" + localTriggersRand("p"),
	} {
		stdout, stderr, err := runLocalTriggers(t, "-url", name+"="+addr, file)
		if err != nil {
			t.Errorf("%s: %v: %s", addr, err, stderr)
			continue
		}
		got := parseLocalTriggersJSON(t, stdout)
		if len(got) != 1 || got[0].URL != addr || got[0].Stream != "FB_DEMO_DEV_DB_DEFAULT" || got[0].Filter != "fb.demo.dev.db.default.doc.orders.*" || got[0].StartAt != nil {
			t.Errorf("%s: the list is %+v", addr, got)
		}
	}
}

// TestLocalTriggersUnchanged checks that existing flyerbase functions
// subcommands keep working unchanged.
func TestLocalTriggersUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	var out strings.Builder
	if err := functionsCmd([]string{"conformance", srv.URL}, &out); err == nil || !strings.Contains(out.String(), "FAIL  accepts: status 500") {
		t.Fatalf("functions conformance: err=%v out=%q", err, out.String())
	}
}
