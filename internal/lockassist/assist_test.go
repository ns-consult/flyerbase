package lockassist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const lockedTest = `package calc

import "testing"

func TestDouble(t *testing.T) {
	for _, n := range []int{2, 3} {
		if got := Double(n); got != 2*n {
			t.Errorf("Double(%d) = %d, want %d", n, got, 2*n)
		}
	}
}

func TestZero(t *testing.T) {
	if Double(0) != 0 {
		t.Error("Double(0) isn't 0")
	}
}
`

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// specBody is the spec of a task of problem p1: make Double double.
func specBody(task string) string {
	return fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: %s
spec:
  problem: p1
  title: Double doubles
  brief:
    objective: Double returns twice its argument.
    doneWhen:
    - id: twice
      text: Double(n) is 2n.
      tests: [TestDouble]
  allowedPaths: ["calc/**"]
  protectedPaths: ["calc/secret.go"]
  tests:
    files:
    - path: calc/double_test.go
      source: tests/double_test.go
      sha256: %s
    mustPass:
    - package: ./calc
      tests: [TestDouble]
    keepPassing: [./calc]
  timeout: 1m
`, task, sum(lockedTest))
}

const (
	doubleGo = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return n }\n"
	halfGo   = "package calc\n\n// Half returns half of n.\nfunc Half(n int) int { return n / 2 }\n"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newRepo is a repository with the code the spec is about, on main, and
// more files if there are any.
func newRepo(t *testing.T, more ...map[string]string) *checker.Repo {
	t.Helper()
	remote := t.TempDir()
	git(t, remote, "init", "-q", "-b", "main")
	files := map[string]string{
		"go.mod": "module example.com/calc\n\ngo 1.24\n", "README.md": "# calc\n",
		"calc/double.go": doubleGo, "calc/half.go": halfGo, "calc/secret.go": "package calc\n\n// not for you\n",
		"calc/half_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestHalf(t *testing.T) {\n\tif Half(4) != 2 {\n\t\tt.Error(\"Half(4) isn't 2\")\n\t}\n}\n",
	}
	for _, m := range more {
		maps.Copy(files, m)
	}
	for name, body := range files {
		p := filepath.Join(remote, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, remote, "add", "-A")
	git(t, remote, "commit", "-q", "-m", "the base")
	return &checker.Repo{URL: "https://github.com/acme/calc", Remote: remote, Dir: filepath.Join(t.TempDir(), "mirror")}
}

// board is a desk with specs that wait, in this order.
type board struct {
	waits   []desk.ReviewOut
	attacks []desk.AttackIn
	skips   [][]string // what each call passed over
	// fail, when set, is what recording an attack comes to.
	fail func(desk.AttackIn) error
	next func(problem string) error
}

// waiting is a desk where these tasks of p1 each have a spec, spec-TASK.
func waiting(tasks ...string) *board {
	b := &board{}
	for _, task := range tasks {
		body := specBody(task)
		b.waits = append(b.waits, desk.ReviewOut{Brief: "<the spec of " + task + ">\n", Review: desk.Review{Problem: "p1", Task: task,
			Spec: "spec-" + task, SpecHash: sum(body), Body: body, Files: map[string]string{"tests/double_test.go": lockedTest}, Family: "google"}})
	}
	return b
}

func (b *board) ReviewNext(_ context.Context, problem string, skip []string) (desk.ReviewOut, error) {
	b.skips = append(b.skips, slices.Clone(skip))
	if b.next != nil {
		if err := b.next(problem); err != nil {
			return desk.ReviewOut{}, err
		}
	}
	for _, r := range b.waits {
		attacked := slices.ContainsFunc(b.attacks, func(a desk.AttackIn) bool { return a.Spec == r.Review.Spec })
		if r.Review.Problem == problem && !attacked && !slices.Contains(skip, r.Review.Spec) {
			return r, nil
		}
	}
	return desk.ReviewOut{}, fmt.Errorf("%w on problem %s", desk.ErrNoReview, problem)
}

func (b *board) Attack(_ context.Context, in desk.AttackIn) (problems.AttackRecord, error) {
	if b.fail != nil {
		if err := b.fail(in); err != nil {
			return problems.AttackRecord{}, err
		}
	}
	b.attacks = append(b.attacks, in)
	return problems.AttackRecord{ID: in.Spec + "-attack"}, nil
}

// script is a model that gives its answers in turn, each a text, a response
// or an error, and keeps what it was asked.
type script struct {
	answers []any
	asked   []modelgw.Request
}

func (s *script) Complete(_ context.Context, r modelgw.Request) (modelgw.Response, error) {
	r.Messages = slices.Clone(r.Messages)
	s.asked = append(s.asked, r)
	if len(s.answers) == 0 {
		return modelgw.Response{}, errors.New("the model has nothing more to say")
	}
	a := s.answers[0]
	s.answers = s.answers[1:]
	switch a := a.(type) {
	case error:
		return modelgw.Response{}, a
	case modelgw.Response:
		return a, nil
	}
	return modelgw.Response{Content: []modelgw.Part{{Type: modelgw.Text, Text: a.(string), Signature: "c2ln"}}, StopReason: modelgw.EndTurn,
		Model: "gemini-3.8-flash", Usage: modelgw.Usage{InputTokens: 1000, OutputTokens: 500}}, nil
}

// said is the text of the message the model got in its nth call.
func (s *script) said(n int) string {
	m := s.asked[n].Messages
	return m[len(m)-1].Content[0].Text
}

// counting tries fakes locally and counts them; before, when set, runs
// first and may fail the check.
type counting struct {
	checker.Local
	mu     sync.Mutex
	names  []string
	before func(name string, n int) error
}

func (c *counting) TryFakes(ctx context.Context, j checker.SpecJob) ([]*problems.Verdict, error) {
	c.mu.Lock()
	c.names = append(c.names, j.Fakes[0].Name)
	n := len(c.names)
	c.mu.Unlock()
	if c.before != nil {
		if err := c.before(j.Fakes[0].Name, n); err != nil {
			return nil, err
		}
	}
	return c.Local.TryFakes(ctx, j)
}

type world struct {
	*Assistant
	desk   *board
	model  *script
	runner *counting
	clock  time.Time
	mu     sync.Mutex
	paused []time.Duration
}

func newWorld(t *testing.T, b *board, answers ...any) *world {
	t.Helper()
	w := &world{desk: b, model: &script{answers: answers}, runner: &counting{Local: checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}},
		clock: time.Date(2026, 12, 23, 18, 0, 0, 0, time.UTC)}
	w.Assistant = &Assistant{Desk: b, Model: w.model, Runner: w.runner, Repo: newRepo(t), Problems: []string{"p1"}, ModelName: "lock-assistant",
		Parallel: 2, TempDir: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return w.clock },
		Pause: func(_ context.Context, d time.Duration) {
			w.mu.Lock() // two fakes that couldn't be tried wait at once
			defer w.mu.Unlock()
			w.paused = append(w.paused, d)
		}}
	return w
}

// once runs the assistant once and checks how many attacks it recorded.
func (w *world) once(t *testing.T, want int) error {
	t.Helper()
	n, err := w.Once(context.Background())
	if n != want {
		t.Fatalf("Once recorded %d attacks, %v; want %d", n, err, want)
	}
	return err
}

// earlier has the desk give fakes that got past earlier versions of the
// first spec, each by its name and what it makes of Double.
func (w *world) earlier(t *testing.T, fakes ...string) {
	t.Helper()
	base, err := w.Repo.Head(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := &w.desk.waits[0].Review
	for i := 0; i < len(fakes); i += 2 {
		b, err := w.Repo.Patch(context.Background(), base, map[string][]byte{"calc/double.go": []byte("package calc\n\n" + fakes[i+1] + "\n")})
		if err != nil {
			t.Fatal(err)
		}
		r.Earlier = append(r.Earlier, desk.FakePatch{Name: fakes[i], Kind: "special-case", Patch: string(b)})
	}
}

// writes is a fake that writes calc/double.go anew.
func writes(name, kind, body string) string {
	return fmt.Sprintf("=== FAKE %[1]s (%[2]s)\nHOW: how %[1]s works.\nCATCH: what catches %[1]s.\n--- WRITE calc/double.go\n<<<<<<< NEW\npackage calc\n\n%[3]s\n>>>>>>> END\n", name, kind, body)
}

func says(flags, risk, note string) string {
	return fmt.Sprintf("=== REVIEW\n{\"flags\": [%s], \"risk\": %s, \"note\": %q}\n=== END\n", flags, risk, note)
}

var (
	stub   = writes("stub", "stub", "func Double(n int) int { return 0 }")
	broken = writes("broken", "other", "func Double(n int) int { return twice(n) }")
	// answers knows the locked test's inputs, and TestZero's, which isn't a
	// must-pass test. noZero doesn't know that one.
	answersAll = writes("answers", "hard-coded", "func Double(n int) int { return map[int]int{2: 4, 3: 6}[n] }")
	noZero     = writes("no-zero", "special-case", "func Double(n int) int {\n\tif n == 0 {\n\t\treturn 1\n\t}\n\treturn 2 * n\n}")
	readme     = "=== FAKE readme (other)\nHOW: h\nCATCH: c\n--- DELETE README.md\n"
	fine       = says("", `{"level": "low", "why": "Only sums."}`, "")
)

// The assistant shows the model the spec and the code, tries its fakes,
// tells it what became of them, asks again and records the best of both
// answers with the last review.
func TestAttack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"),
		stub+broken+readme+says(`{"subject": "x", "why": "old", "fix": "old"}`, `{"level": "low", "why": "old"}`, "old"),
		answersAll+noZero+says(`{"subject": "TestDouble", "why": "Two inputs\nonly.", "fix": "Add 5."}, {"subject": "TestNothing", "why": "w", "fix": "f"}, {"subject": "twice", "why": "w", "fix": "f"}`,
			`{"level": "high", "why": "It bills people."}`, "Mind the zero."))
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}

	if len(w.model.asked) != 2 {
		t.Fatalf("%d calls to the model", len(w.model.asked))
	}
	one, two := w.model.asked[0], w.model.asked[1]
	if one.Model != "lock-assistant" || one.Session != DefaultSession || one.System != system || one.Tools != nil || one.MaxTokens != DefaultAnswerTokens {
		t.Errorf("asked %+v", one)
	}
	for _, part := range []string{"<the spec of t1>", "##### calc/double.go\n" + doubleGo, "##### calc/half.go\n" + halfGo, "Write 3 fakes"} {
		if !strings.Contains(w.model.said(0), part) {
			t.Errorf("the first message lacks %q:\n%s", part, w.model.said(0))
		}
	}
	for _, part := range []string{"half_test", "not for you", "README", "earlier versions"} {
		if strings.Contains(w.model.said(0), part) {
			t.Errorf("the first message has %q, which a fake may not change, or which there is nothing to say of:\n%s", part, w.model.said(0))
		}
	}
	if len(two.Messages) != 3 || !reflect.DeepEqual(two.Messages[0], one.Messages[0]) || two.Messages[1].Role != "assistant" || two.Messages[1].Content[0].Signature != "c2ln" {
		t.Errorf("the second call's messages: %+v", two.Messages)
	}
	for _, part := range []string{
		"stub (stub): caught: ./calc TestDouble failed\n./calc TestDouble printed:\n", "Double(2) = 0, want 4",
		"broken (other): doesn't compile.\n", "undefined: twice",
		"readme (other): couldn't be used: it changes README.md, which is outside the task's allowed paths\n",
	} {
		if !strings.Contains(w.model.said(1), part) {
			t.Errorf("the second message lacks %q:\n%s", part, w.model.said(1))
		}
	}
	if slices.Sort(w.runner.names); !slices.Equal(w.runner.names, []string{"answers", "broken", "no-zero", "stub"}) {
		t.Errorf("tried %v", w.runner.names)
	}

	if len(w.desk.attacks) != 1 {
		t.Fatalf("recorded %+v", w.desk.attacks)
	}
	got := w.desk.attacks[0]
	var names []string
	for _, f := range got.Fakes {
		names = append(names, f.Name+" "+f.Kind)
		if !strings.HasPrefix(f.Patch, "diff --git a/calc/double.go b/calc/double.go\n") {
			t.Errorf("fake %s is %q", f.Name, f.Patch)
		}
	}
	if want := []string{"answers hard-coded", "no-zero special-case", "stub stub"}; !slices.Equal(names, want) {
		t.Errorf("recorded fakes %v, want %v: what gets through first, and nothing that tests nothing", names, want)
	}
	if want := []problems.Flag{
		{Subject: "calc/double_test.go", Why: "Fake answers passes every gate: how answers works.", Fix: "Add a case that catches it: what catches answers."},
		{Subject: "calc/double_test.go", Why: "Fake no-zero passes this task's own tests: how no-zero works.", Fix: "Add a case that catches it: what catches no-zero."},
		{Subject: "./calc TestDouble", Why: "Two inputs only.", Fix: "Add 5."},
		{Subject: "twice", Why: "w", Fix: "f"},
	}; !reflect.DeepEqual(got.Flags, want) {
		t.Errorf("flags %+v, want %+v", got.Flags, want)
	}
	if want := (&problems.AttackRisk{Level: "high", Why: "It bills people."}); !reflect.DeepEqual(got.Risk, want) {
		t.Errorf("risk %+v", got.Risk)
	}
	if want := "gemini-3.8-flash wrote 5 fakes in 2 answers, for 2000 tokens in and 1000 out. Mind the zero."; got.Note != want || got.Problem != "p1" || got.Spec != "spec-t1" || got.Tokens != 3000 {
		t.Errorf("note %q on %s %s, for %d tokens", got.Note, got.Problem, got.Spec, got.Tokens)
	}
	if err := w.once(t, 0); err != nil || len(w.model.asked) != 2 {
		t.Errorf("with nothing left: %v, %d calls", err, len(w.model.asked))
	}
}

// A fake that passes every gate blocks the lock, so the assistant doesn't
// pay for more.
func TestAttackStopsAtAHole(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), stub+answersAll+fine)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 {
		t.Fatalf("%v after %d calls", err, len(w.model.asked))
	}
	if f := w.desk.attacks[0].Fakes; len(f) != 2 || f[0].Name != "answers" || f[1].Name != "stub" {
		t.Errorf("recorded %+v", f)
	}
}

// Fakes that say nothing are recorded only when there is nothing better,
// and an answer with nothing to try isn't an attack.
func TestAttackWithNothingBetter(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), broken, broken)
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	got := w.desk.attacks[0]
	if len(got.Fakes) != 1 || got.Fakes[0].Name != "broken" || got.Flags != nil || got.Risk != nil ||
		got.Note != "gemini-3.8-flash wrote 2 fakes in 2 answers, for 2000 tokens in and 1000 out. It gave no review of the tests, so no flag here doesn't mean that they are fine." {
		t.Errorf("recorded %+v", got)
	}
	if len(w.runner.names) != 1 || !strings.Contains(w.model.said(1), "The REVIEW couldn't be read: there is none") {
		t.Errorf("tried %v, and said %s", w.runner.names, w.model.said(1))
	}

	w = newWorld(t, waiting("t1"), "No.", readme+"=== REVIEW\nnone\n")
	if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "spec spec-t1 of task t1: gemini-3.8-flash wrote no fake that could be tried in 2 answers") {
		t.Errorf("no fake: %v", err)
	}
	if !strings.Contains(w.model.said(1), "There was no fake in the answer.") || len(w.runner.names) != 0 {
		t.Errorf("tried %v, and said %s", w.runner.names, w.model.said(1))
	}
}

// An answer's fourth fake isn't tried, nor is a change that was tried
// before. Fakes of one name get their own.
func TestAttackTriesEachChangeOnce(t *testing.T) {
	t.Parallel()
	again := func(name, body string) string {
		return writes(name, "stub", "func Double(n int) int { return "+body+" }")
	}
	w := newWorld(t, waiting("t1"), again("a", "1")+again("b", "1")+again("a", "2")+again("d", "3")+fine, again("a", "1")+again("a", "4")+fine)
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	if len(w.runner.names) != 3 {
		t.Errorf("tried %v", w.runner.names)
	}
	for _, part := range []string{"b (stub): couldn't be used: it is the same change as a\n", "Only the first 3 were tried."} {
		if !strings.Contains(w.model.said(1), part) {
			t.Errorf("the second message lacks %q:\n%s", part, w.model.said(1))
		}
	}
	var names []string
	for _, f := range w.desk.attacks[0].Fakes {
		names = append(names, f.Name)
	}
	if !slices.Equal(names, []string{"a", "a-2", "a-3"}) {
		t.Errorf("recorded %v", names)
	}
}

// Each spec has its tokens, and what is left decides how long an answer may
// be and whether there is another one.
func TestAttackWithinItsTokens(t *testing.T) {
	t.Parallel()
	costly := func(text string, in, out int) modelgw.Response {
		return modelgw.Response{Content: []modelgw.Part{{Type: modelgw.Text, Text: text}}, Model: "gemini-3.8-flash", Usage: modelgw.Usage{InputTokens: in, OutputTokens: out}}
	}
	w := newWorld(t, waiting("t1"), costly(stub+fine, 20_000, 10_000), costly(broken+fine, 40_000, 5_000))
	w.SpecTokens = 100_000
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 2 {
		t.Fatalf("%v after %d calls", err, len(w.model.asked))
	}
	// 30,000 are spent, and the first exchange goes along again.
	if want := 100_000 - 30_000 - 30_000 - len(w.model.said(1))/bytesPerToken; w.model.asked[1].MaxTokens != want {
		t.Errorf("the second answer may take %d tokens, want %d", w.model.asked[1].MaxTokens, want)
	}

	w = newWorld(t, waiting("t1"), costly(stub+fine, 20_000, 10_000))
	w.SpecTokens = 65_000
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 || w.desk.attacks[0].Fakes[0].Name != "stub" {
		t.Errorf("with no tokens for a second answer: %v after %d calls", err, len(w.model.asked))
	}

	// Without a fake to show for the first answer, it starts over later: a
	// first message is shorter than the next one would have been.
	w = newWorld(t, waiting("t1"), costly("No.", 20_000, 10_000), costly(stub+fine, 1, 1))
	w.SpecTokens = 65_000
	if err := w.once(t, 0); !errors.Is(err, errTokens) || len(w.model.asked) != 1 {
		t.Errorf("with nothing to show and no tokens for a second answer: %v after %d calls", err, len(w.model.asked))
	}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil {
		t.Errorf("starting over: %v", err)
	}

	// A spec that doesn't fit is left alone, for good.
	w = newWorld(t, waiting("t1"))
	w.SpecTokens = leastAnswer
	for want := range 2 {
		if err := w.once(t, 0); (err == nil) != (want == 1) || len(w.model.asked) != 0 {
			t.Errorf("a spec that is too long, pass %d: %v after %d calls", want+1, err, len(w.model.asked))
		}
		w.clock = w.clock.Add(48 * time.Hour)
	}

	// What a spec cost on a try that came to nothing counts too.
	w = newWorld(t, waiting("t1"), costly("No.", 30_000, 5_000), costly("No.", 40_000, 5_000), costly(stub+fine, 1, 1))
	w.SpecTokens = 100_000
	if err := w.once(t, 0); err == nil {
		t.Error("no fake, and no error")
	}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil || w.model.asked[2].MaxTokens >= 20_000 || w.desk.attacks[0].Tokens != 80_002 {
		t.Errorf("the next try: %v, with %d tokens; the desk got %+v", err, w.model.asked[2].MaxTokens, w.desk.attacks)
	}
}

// The desk hears once what each answer took: an attack that it refused goes with the next
// one on the spec, and one that it has does not.
func TestAttackTellsItsTokens(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), answersAll+fine)
	told := func(want int64) {
		t.Helper()
		if n := len(w.desk.attacks); n != 1 || w.desk.attacks[0].Tokens != want {
			t.Errorf("the desk got %+v; want one attack that took %d tokens", w.desk.attacks, want)
		}
		w.desk.attacks, w.model.answers = nil, []any{answersAll + fine}
		w.clock = w.clock.Add(time.Hour)
	}
	refuses := true
	w.desk.fail = func(in desk.AttackIn) error {
		if refuses && in.Tokens == 1500 {
			return fmt.Errorf("%w: spec spec-t1 isn't the newest version of task t1", ErrRefused)
		}
		return nil
	}
	if err := w.once(t, 0); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	refuses, w.model.answers = false, []any{answersAll + fine}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	told(3000)
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	told(1500)
}

// The attack is recorded as the work of the model the assistant's token
// names, so another one's answer ends the work, with nothing recorded.
func TestAttackByAnotherModel(t *testing.T) {
	t.Parallel()
	other := modelgw.Response{Content: []modelgw.Part{{Type: modelgw.Text, Text: stub + fine}}, Model: "claude-opus-5-5"}
	for calls, answers := range map[int][]any{1: {other}, 2: {stub + fine, other}} {
		w := newWorld(t, waiting("t1", "t2"), answers...)
		for range 2 {
			if err := w.once(t, 0); !errors.Is(err, ErrStopped) || !strings.Contains(err.Error(), `claude-opus-5-5 answered, of model family "anthropic", but the assistant's token says "google"`) {
				t.Errorf("another family in answer %d: %v", calls, err)
			}
			w.clock = w.clock.Add(48 * time.Hour)
		}
		if len(w.model.asked) != calls {
			t.Errorf("another family in answer %d: %d calls", calls, len(w.model.asked))
		}
	}
}

// When the gateway won't have the assistant, no other spec is tried. What
// it had by then is recorded.
func TestAttackWhenTheGatewayRefuses(t *testing.T) {
	t.Parallel()
	for _, status := range []int{401, 402, 403, 404} {
		w := newWorld(t, waiting("t1", "t2"), &agent.APIError{Status: status, Msg: "no"})
		if err := w.once(t, 0); !errors.Is(err, ErrStopped) || len(w.model.asked) != 1 || w.paused != nil {
			t.Errorf("status %d: %v after %d calls", status, err, len(w.model.asked))
		}
		// The next pass starts with the same spec.
		w.model.answers = []any{answersAll + fine, answersAll + fine}
		if err := w.once(t, 2); err != nil {
			t.Errorf("status %d, once it is over: %v", status, err)
		}
	}
	w := newWorld(t, waiting("t1", "t2"), stub+fine, &agent.APIError{Status: 402, Msg: "spent"}, &agent.APIError{Status: 402, Msg: "spent"})
	if err := w.once(t, 1); !errors.Is(err, ErrStopped) || len(w.desk.attacks) != 1 || w.desk.attacks[0].Spec != "spec-t1" {
		t.Errorf("a budget that ends in the middle: %v, %+v", err, w.desk.attacks)
	}
	// A bad request is about this spec, so the next one gets its turn.
	w = newWorld(t, waiting("t1", "t2"), &agent.APIError{Status: 400, Msg: "too long"}, answersAll+fine)
	if err := w.once(t, 1); err == nil || errors.Is(err, ErrStopped) || w.desk.attacks[0].Spec != "spec-t2" {
		t.Errorf("a bad request: %v, %+v", err, w.desk.attacks)
	}
}

// A call that didn't go through is made again, and one that took too long
// is not, since it may have been charged for.
func TestAttackTriesAgain(t *testing.T) {
	t.Parallel()
	down := &agent.APIError{Status: 502, Msg: "model provider failed"}
	w := newWorld(t, waiting("t1"), down, errors.New("connection reset"), answersAll+fine)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 3 || !slices.Equal(w.paused, []time.Duration{10 * time.Second, 20 * time.Second}) {
		t.Errorf("%v after %d calls and %v", err, len(w.model.asked), w.paused)
	}
	w = newWorld(t, waiting("t1"), down, down, down, answersAll+fine)
	if err := w.once(t, 0); err == nil || len(w.model.asked) != 3 {
		t.Errorf("down for good: %v after %d calls", err, len(w.model.asked))
	}
}

// slow is a model that says nothing until it is given up on.
type slow struct{ asked int }

func (s *slow) Complete(ctx context.Context, _ modelgw.Request) (modelgw.Response, error) {
	s.asked++
	<-ctx.Done()
	return modelgw.Response{}, ctx.Err()
}

// An answer that took too long may have been charged for in full, so the
// call isn't made again, and the spec has that much less left.
func TestAttackTakesTooLong(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, waiting("t1"), stub+fine)
		m := &slow{}
		w.Model, w.SpecTokens = m, 60_000
		start := time.Now()
		if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "the model took longer than 10m0s") || m.asked != 1 || time.Since(start) != callLimit {
			t.Fatalf("%v after %d calls in %s", err, m.asked, time.Since(start))
		}
		w.clock, w.Model = w.clock.Add(time.Hour), w.model
		if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 || w.model.asked[0].MaxTokens >= 60_000-DefaultAnswerTokens {
			t.Errorf("the next try: %v, asked %d times", err, len(w.model.asked))
		}
	})
}

// A model that refuses, or answers nothing at all, comes to a spec that
// waits for its next turn: an hour, then twice as long each time.
func TestAttackLater(t *testing.T) {
	t.Parallel()
	refusal := modelgw.Response{Model: "gemini-3.8-flash", StopReason: modelgw.Refusal}
	w := newWorld(t, waiting("t1", "t2"), refusal, answersAll+fine)
	if err := w.once(t, 1); err == nil || !strings.Contains(err.Error(), "spec-t1 of task t1: gemini-3.8-flash refused to answer") || w.desk.attacks[0].Spec != "spec-t2" {
		t.Fatalf("%v, %+v", err, w.desk.attacks)
	}
	for i, wait := range []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour} {
		w.clock = w.clock.Add(wait - time.Second)
		if err := w.once(t, 0); err != nil || len(w.model.asked) != i+2 {
			t.Fatalf("try %d came early: %v after %d calls", i+2, err, len(w.model.asked))
		}
		w.clock = w.clock.Add(time.Second)
		w.model.answers = []any{refusal}
		if err := w.once(t, 0); err == nil || len(w.model.asked) != i+3 {
			t.Fatalf("try %d didn't come: %v after %d calls", i+2, err, len(w.model.asked))
		}
	}
}

// What Double becomes in fakes of earlier versions.
const (
	double1     = "func Double(n int) int { return 1 }"
	doubleKnown = "func Double(n int) int { return map[int]int{2: 4, 3: 6}[n] }"
	doubleNot0  = "func Double(n int) int {\n\tif n == 0 {\n\t\treturn 1\n\t}\n\treturn 2 * n\n}"
)

// A fake that got past an earlier version of the tests and still does is
// attack enough, and costs no tokens.
func TestAttackWithAnOldHole(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"))
	w.earlier(t, "one", double1, "not-zero", doubleNot0, "known", doubleKnown)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 0 {
		t.Fatalf("%v after %d calls", err, len(w.model.asked))
	}
	var fakes []problems.AttackFake
	for _, i := range []int{2, 1, 0} { // what gets through first
		f := w.desk.waits[0].Review.Earlier[i]
		fakes = append(fakes, problems.AttackFake{Name: f.Name, Kind: f.Kind, Patch: f.Patch})
	}
	want := desk.AttackIn{Problem: "p1", Spec: "spec-t1", Fakes: fakes, Flags: []problems.Flag{
		{Subject: "calc/double_test.go", Why: "Fake known got past an earlier version of these tests, and still passes every gate.", Fix: "Add a case that catches it. The card has its patch."},
		{Subject: "calc/double_test.go", Why: "Fake not-zero got past an earlier version of these tests, and still passes this task's own tests.", Fix: "Add a case that catches it. The card has its patch."},
	}, Note: "A fake that got past an earlier version of these tests still does. So the model was asked for no new ones and no review, and this attack cost no tokens."}
	if got := w.desk.attacks[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("recorded %+v, want %+v", got, want)
	}
}

// Once the fakes of earlier versions are caught, the model is told so and
// asked for others. The attack holds only those, since the checker runs the
// earlier ones by itself.
func TestAttackPastEarlierFakes(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), stub+writes("again", "other", doubleNot0)+fine, broken+writes("one", "other", "func Double(n int) int { return 4 }")+fine)
	w.earlier(t, "one", double1, "not-zero", doubleNot0)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 2 {
		t.Fatalf("%v after %d calls", err, len(w.model.asked))
	}
	for _, part := range []string{
		"##### calc/double.go\n" + doubleGo,
		"\nThis is what became of the fakes that were written for earlier versions of the spec:\n\n<results nonce=",
		"\none (special-case): caught: ./calc TestDouble failed\n", "\nnot-zero (special-case): passes the task's own tests, but others caught it: ",
		">\nYour fakes have to get past these tests in other ways.\n\nWrite 3 fakes",
	} {
		if !strings.Contains(w.model.said(0), part) {
			t.Errorf("the first message lacks %q:\n%s", part, w.model.said(0))
		}
	}
	if want := "again (other): couldn't be used: it is the same change as not-zero\n"; !strings.Contains(w.model.said(1), want) || strings.Contains(w.model.said(1), "one (special-case)") {
		t.Errorf("the second message should say %q, and nothing of the earlier ones:\n%s", want, w.model.said(1))
	}
	got := w.desk.attacks[0]
	var names []string
	for _, f := range got.Fakes {
		names = append(names, f.Name+" "+f.Kind)
	}
	if want := []string{"stub stub", "one other"}; !slices.Equal(names, want) {
		t.Errorf("recorded fakes %v, want %v", names, want)
	}
	if len(got.Flags) != 0 || got.Risk == nil || got.Note != "gemini-3.8-flash wrote 4 fakes in 2 answers, for 2000 tokens in and 1000 out." {
		t.Errorf("recorded %+v", got)
	}

	// That the earlier ones are caught doesn't make an attack.
	for _, answers := range [][]any{{"No.", "No."}, {&agent.APIError{Status: 400, Msg: "no"}}} {
		w := newWorld(t, waiting("t1"), answers...)
		w.earlier(t, "one", double1)
		if err := w.once(t, 0); err == nil || len(w.model.asked) != len(answers) || len(w.runner.names) != 1 {
			t.Errorf("%v after %d calls and %d checks", err, len(w.model.asked), len(w.runner.names))
		}
	}
}

// Where the problem's rules lock the tests, only new fakes that ran make an
// attack count: the assistant asks for them though an earlier one still gets
// through, and again while too few of them ran.
func TestAttackWhereRulesLock(t *testing.T) {
	t.Parallel()
	names := func(w *world) []string {
		var out []string
		for _, f := range w.desk.attacks[0].Fakes {
			out = append(out, f.Name)
		}
		return out
	}
	w := newWorld(t, waiting("t1"), answersAll+noZero+broken+fine, stub+fine)
	w.desk.waits[0].Review.LockAfterAttacks = 2
	w.earlier(t, "known", doubleKnown+" // again")
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 2 {
		t.Fatalf("%v after %d calls", err, len(w.model.asked))
	}
	for i, want := range []string{"\nknown (special-case): passes every gate.\nThat hole is known now, so look for another.\n", "\nanswers (hard-coded): passes every gate.\nThat hole"} {
		if !strings.Contains(w.model.said(i), want) {
			t.Errorf("message %d lacks %q:\n%s", i+1, want, w.model.said(i))
		}
	}
	if got, want := names(w), []string{"answers", "no-zero", "stub"}; !slices.Equal(got, want) {
		t.Errorf("recorded %v, want %v", got, want)
	}

	// Three that ran are enough, once one of them gets through.
	w = newWorld(t, waiting("t1"), answersAll+noZero+stub+fine)
	w.desk.waits[0].Review.LockAfterAttacks = 2
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 || len(names(w)) != 3 {
		t.Errorf("%v after %d calls, %v", err, len(w.model.asked), names(w))
	}
}

// Where a problem's work collects on a branch, the assistant attacks what is there:
// the checker tries its fakes on that.
func TestAttackOnTheBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), stub+fine, stub+fine)
	w.desk.waits[0].Review.Branch = "beta"
	remote, added := w.Repo.Remote, "// What passed before, on beta alone.\n"
	git(t, remote, "checkout", "-q", "-b", "beta")
	if err := os.WriteFile(filepath.Join(remote, "calc", "double.go"), []byte(doubleGo+added), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, remote, "commit", "-q", "-a", "-m", "on beta")
	git(t, remote, "checkout", "-q", "main")
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.model.said(0), added) {
		t.Errorf("the model wasn't shown what is on beta:\n%s", w.model.said(0))
	}
	fakes := w.desk.attacks[0].Fakes
	if len(fakes) != 1 || !strings.Contains(fakes[0].Patch, "\n-"+added) {
		t.Errorf("the fakes aren't changes to beta: %+v", fakes)
	}
}

// When none of the earlier fakes can be checked, it is the checks that are
// broken, until the spec's next turn says that it is the fakes.
func TestAttackWhenEarlierFakesCannotBeChecked(t *testing.T) {
	t.Parallel()
	world := func() *world {
		w := newWorld(t, waiting("t1"), answersAll+fine)
		w.earlier(t, "one", double1, "not-zero", doubleNot0)
		return w
	}
	w := world()
	w.runner.before = func(name string, _ int) error {
		if name == "one" || name == "not-zero" {
			return errors.New("no pod")
		}
		return nil
	}
	if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "the check couldn't run: no pod") || len(w.model.asked) != 0 {
		t.Fatalf("the first time: %v after %d calls", err, len(w.model.asked))
	}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil || !strings.Contains(w.model.said(0), "one (special-case): couldn't be used: the check couldn't run: no pod\n") {
		t.Fatalf("the second time: %v, %d calls", err, len(w.model.asked))
	}
	if f := w.desk.attacks[0].Fakes; len(f) != 1 || f[0].Name != "answers" {
		t.Errorf("recorded %+v", f)
	}

	// One that can be checked is enough to go on.
	w = world()
	w.runner.before = func(name string, _ int) error {
		if name == "one" {
			return errors.New("no pod")
		}
		return nil
	}
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 || !strings.Contains(w.model.said(0), "\nnot-zero (special-case): passes the task's own tests, but others caught it: ") {
		t.Errorf("one of two: %v after %d calls, %+v", err, len(w.model.asked), w.desk.attacks)
	}

	// An assistant that is told to stop asks for nothing more.
	w = world()
	w.runner.before = func(string, int) error { return errors.New("no pod") }
	if err := w.once(t, 0); err == nil {
		t.Fatal("no check ran, and no error")
	}
	w.clock = w.clock.Add(time.Hour)
	ctx, stop := context.WithCancel(context.Background())
	w.runner.before = func(string, int) error {
		stop()
		return errors.New("no pod")
	}
	if n, _ := w.Once(ctx); n != 0 || len(w.model.asked) != 0 {
		t.Errorf("once stopped: %d attacks after %d calls", n, len(w.model.asked))
	}
}

// Only the tasks it is set to attack cost tokens.
func TestAttackOnlyItsTasks(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1", "t2", "t3"), answersAll+fine)
	w.Tasks = []string{"t2"}
	if err := w.once(t, 1); err != nil || w.desk.attacks[0].Spec != "spec-t2" {
		t.Fatalf("%v, %+v", err, w.desk.attacks)
	}
	w.desk.skips = nil
	if err := w.once(t, 0); err != nil || len(w.desk.skips) != 1 || !slices.Equal(w.desk.skips[0], []string{"spec-t1", "spec-t3"}) {
		t.Errorf("the next pass: %v, with skips %v", err, w.desk.skips)
	}
}

// One problem's trouble doesn't hold up another's, and a desk that gives a
// spec again and again doesn't get the assistant going in circles.
func TestAttackWhenTheDeskIsInTrouble(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), answersAll+fine)
	w.Problems = []string{"p0", "p1"}
	w.desk.next = func(problem string) error {
		if problem == "p0" {
			return errors.New("no such problem")
		}
		return nil
	}
	if err := w.once(t, 1); err == nil || err.Error() != "problem p0: no such problem" {
		t.Errorf("one problem down: %v", err)
	}

	w = newWorld(t, waiting("t1"))
	w.Desk = deaf{w.desk}
	w.Tasks = []string{"other"}
	if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "the desk gave spec spec-t1, which the assistant had passed over") {
		t.Errorf("a desk that doesn't skip: %v", err)
	}
}

// deaf is a desk that doesn't hear what to skip.
type deaf struct{ *board }

func (d deaf) ReviewNext(ctx context.Context, problem string, _ []string) (desk.ReviewOut, error) {
	return d.board.ReviewNext(ctx, problem, nil)
}

// An attack that didn't reach the desk is sent again, not written again,
// and one that the desk refuses is not.
func TestAttackIsWrittenOnce(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), answersAll+fine)
	sent := 0
	w.desk.fail = func(desk.AttackIn) error {
		if sent++; sent <= 3 {
			return errors.New("connection refused")
		}
		return nil
	}
	if err := w.once(t, 0); err == nil || sent != 3 {
		t.Fatalf("%v after %d sends", err, sent)
	}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 1 || w.desk.attacks[0].Fakes[0].Name != "answers" {
		t.Errorf("once the desk is back: %v after %d calls", err, len(w.model.asked))
	}

	w = newWorld(t, waiting("t1"), answersAll+fine, answersAll+fine)
	sent = 0
	w.desk.fail = func(desk.AttackIn) error {
		if sent++; sent == 1 {
			return fmt.Errorf("%w: spec spec-t1 isn't the newest version of task t1", ErrRefused)
		}
		return nil
	}
	if err := w.once(t, 0); !errors.Is(err, ErrRefused) || sent != 1 {
		t.Fatalf("refused: %v after %d sends", err, sent)
	}
	w.clock = w.clock.Add(time.Hour)
	if err := w.once(t, 1); err != nil || len(w.model.asked) != 2 {
		t.Errorf("the next try: %v after %d calls", err, len(w.model.asked))
	}
}

// A check that couldn't run is tried again. A fake that never gets a
// verdict is left out, and when none does it is the checker that is broken.
func TestAttackWhenChecksCannotRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), stub+answersAll+fine)
	w.runner.before = func(name string, _ int) error {
		if name == "stub" {
			return errors.New("the pod went away")
		}
		return nil
	}
	if err := w.once(t, 1); err != nil || len(w.desk.attacks[0].Fakes) != 1 || w.desk.attacks[0].Fakes[0].Name != "answers" {
		t.Errorf("one fake that takes its pod down: %v, %+v", err, w.desk.attacks)
	}
	if n := len(w.runner.names); n != 4 {
		t.Errorf("%d checks: %v", n, w.runner.names)
	}

	w = newWorld(t, waiting("t1"), answersAll+fine)
	w.runner.before = func(_ string, n int) error {
		if n < 3 {
			return errors.New("no pod")
		}
		return nil
	}
	if err := w.once(t, 1); err != nil {
		t.Errorf("a check that runs at the third try: %v", err)
	}

	w = newWorld(t, waiting("t1"), stub+answersAll+fine)
	w.runner.before = func(string, int) error { return errors.New("no pod") }
	if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "the check couldn't run: no pod") || len(w.model.asked) != 1 {
		t.Errorf("no check runs: %v after %d calls", err, len(w.model.asked))
	}

	for _, verdicts := range [][]*problems.Verdict{nil, {nil}, {{}, {}}} {
		w = newWorld(t, waiting("t1"), stub+fine)
		w.Runner = silent(verdicts)
		if err := w.once(t, 0); err == nil || !strings.Contains(err.Error(), "verdicts for one fake") {
			t.Errorf("a runner that gives %v: %v", verdicts, err)
		}
	}
}

// silent is a runner that runs nothing and gives these verdicts.
type silent []*problems.Verdict

func (s silent) TryFakes(context.Context, checker.SpecJob) ([]*problems.Verdict, error) {
	return s, nil
}

// A fake may change only what a hand-in may, and has to change something.
func TestAttackWithinItsPaths(t *testing.T) {
	t.Parallel()
	write := func(path, body string) string {
		return "=== FAKE f (other)\n--- WRITE " + path + "\n<<<<<<< NEW\n" + body + ">>>>>>> END\n"
	}
	for fake, want := range map[string]string{
		write("calc/secret.go", "package calc\n"):                                          "it changes calc/secret.go, which no change to this task may touch",
		write("calc/double_test.go", "package calc\n"):                                     "it changes calc/double_test.go, which no change to this task may touch",
		write("README.md", "# calc 2\n"):                                                   "it changes README.md, which is outside the task's allowed paths",
		write("../calc/x.go", "package calc\n"):                                            `"../calc/x.go" isn't a path in the repository`,
		write("calc/../calc/x.go", "package calc\n"):                                       `"calc/../calc/x.go" isn't a path in the repository`,
		write("/calc/x.go", "package calc\n"):                                              `"/calc/x.go" isn't a path in the repository`,
		write("", "package calc\n"):                                                        `"" isn't a path in the repository`,
		write("calc/double.go", doubleGo):                                                  "it changes nothing",
		write("calc/big.go", "package calc\n"+strings.Repeat("// "+halfGo[:9]+"\n", 6000)): "bytes as a diff, and the most is 65536: change less",
	} {
		w := newWorld(t, waiting("t1"), fake+fine, stub+fine)
		if err := w.once(t, 1); err != nil || !slices.Equal(w.runner.names, []string{"stub"}) {
			t.Errorf("%.60q: %v, tried %v", fake, err, w.runner.names)
		} else if !strings.Contains(w.model.said(1), "f (other): couldn't be used: ") || !strings.Contains(w.model.said(1), want) {
			t.Errorf("%.60q: said %s, want %q", fake, w.model.said(1), want)
		}
	}
}

// The spec has to be what the desk says it is.
func TestAttackOfAnotherSpec(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*desk.Review){
		"another hash": func(r *desk.Review) { r.SpecHash = sum("other") },
		"another task": func(r *desk.Review) { r.Task = "t2" },
		"another problem": func(r *desk.Review) {
			r.Body = strings.Replace(r.Body, "problem: p1", "problem: p2", 1)
			r.SpecHash = sum(r.Body)
		},
		"no test file": func(r *desk.Review) { r.Files = nil },
	} {
		w := newWorld(t, waiting("t1"))
		change(&w.desk.waits[0].Review)
		if err := w.once(t, 0); err == nil || len(w.model.asked) != 0 {
			t.Errorf("%s: %v after %d calls", name, err, len(w.model.asked))
		}
	}
}

// told is a model that hears nothing of a call that was cut off, and has the
// assistant told to stop while it writes its first answer.
type told struct {
	*script
	stop func()
}

func (m told) Complete(ctx context.Context, r modelgw.Request) (modelgw.Response, error) {
	m.stop()
	if ctx.Err() != nil {
		return modelgw.Response{}, ctx.Err()
	}
	return m.script.Complete(ctx, r)
}

// An assistant that is told to stop finishes the spec it is on, which has
// cost tokens, and takes no other.
func TestStop(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1", "t2"), stub+fine, answersAll+fine)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	w.Model, w.Grace = told{w.model, stop}, time.Hour
	if n, err := w.Once(ctx); n != 1 || err != nil || len(w.model.asked) != 2 || len(w.desk.attacks) != 1 || len(w.desk.attacks[0].Fakes) != 2 || len(w.desk.skips) != 1 {
		t.Errorf("%d attacks, %v, after %d calls to the model and %d to the desk", n, err, len(w.model.asked), len(w.desk.skips))
	}
	if n, err := w.Once(ctx); n != 0 || err != nil || len(w.desk.skips) != 1 {
		t.Errorf("once it has stopped: %d attacks, %v, after %d calls to the desk", n, err, len(w.desk.skips))
	}

	// Without the time to finish, it says what is lost.
	w = newWorld(t, waiting("t1", "t2"), stub+fine, answersAll+fine)
	ctx, stop = context.WithCancel(context.Background())
	defer stop()
	w.runner.before = func(string, int) error { stop(); return ctx.Err() }
	if n, err := w.Once(ctx); n != 0 || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "spec spec-t1 of task t1: ") ||
		!strings.Contains(err.Error(), "(1500 tokens so far)") || len(w.desk.skips) != 1 {
		t.Errorf("with no grace: %d attacks, %v, after %d calls to the desk", n, err, len(w.desk.skips))
	}

	// A desk that it hangs up on isn't in trouble.
	w = newWorld(t, waiting("t1"))
	ctx, stop = context.WithCancel(context.Background())
	defer stop()
	w.desk.next = func(string) error { stop(); return ctx.Err() }
	if n, err := w.Once(ctx); n != 0 || err != nil {
		t.Errorf("stopped while it asks the desk: %d attacks, %v", n, err)
	}
}

// The grace ends, too.
func TestStopTooSlow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, waiting("t1", "t2"))
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		w.Model, w.Grace = &slow{}, time.Minute
		start := time.Now()
		w.Run(ctx, time.Minute)
		if took := time.Since(start); took != time.Second+time.Minute || len(w.desk.skips) != 1 {
			t.Errorf("it stopped after %s and %d calls to the desk", took, len(w.desk.skips))
		}
	})
}

// The log says what the assistant is doing, and once why it does nothing.
func TestLog(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), stub+fine, answersAll+fine)
	var out strings.Builder
	w.Log = slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
			return slog.Attr{}
		}
		return a
	}}))
	logged := func(want ...string) {
		t.Helper()
		got := out.String()
		if n := strings.Count(got, "\n"); n != len(want) {
			t.Errorf("%d lines, want %d:\n%s", n, len(want), got)
		}
		for i, line := range strings.SplitAfterN(got, "\n", len(want)+1)[:min(len(want), strings.Count(got, "\n"))] {
			if !strings.Contains(line, want[i]) {
				t.Errorf("line %d is %swant %q in it", i+1, line, want[i])
			}
		}
		out.Reset()
	}
	const spec = "problem=p1 task=t1 spec=spec-t1 "
	nothing := `msg="nothing to attack" problem=p1 why="no spec waits for a lock assistant on problem p1"`
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	logged(`msg="attacking a spec" `+spec+"waiting=0 tokens=0", `msg="asking the model" `+spec+"round=1 ", `msg="the model answered" `+spec+"round=1 tokens=1500 ",
		`msg="tried a round of fakes" `+spec+"round=1 ", `msg="asking the model" `+spec+"round=2 ", `msg="the model answered" `+spec+"round=2 tokens=1500 ",
		`msg="tried a round of fakes" `+spec+"round=2 ", `msg="recorded an attack" `+spec, nothing)
	for range 2 {
		if err := w.once(t, 0); err != nil {
			t.Fatal(err)
		}
		logged()
	}
	w.desk.next = func(string) error {
		return fmt.Errorf("%w on problem p1 that you may attack: 1 wait", desk.ErrNoReview)
	}
	if err := w.once(t, 0); err != nil {
		t.Fatal(err)
	}
	logged(`why="no spec waits for a lock assistant on problem p1 that you may attack: 1 wait"`)
	w.desk.next = func(string) error {
		return fmt.Errorf("%w: problem p1 has spent 10 of its 10 tokens", desk.ErrOverBudget)
	}
	for range 2 {
		if err := w.once(t, 0); err != nil {
			t.Fatal(err)
		}
	}
	logged(`msg="nothing to attack" problem=p1 why="over budget: problem p1 has spent 10 of its 10 tokens"`)

	// After an attack, there is nothing to attack once more.
	w.desk.next, w.desk.attacks, w.model.answers = nil, nil, []any{noZero + fine, answersAll + fine}
	w.quiet["p1"] = "no spec waits for a lock assistant on problem p1"
	if err := w.once(t, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), nothing+"\n") {
		t.Errorf("after an attack the log ends with\n%s", out.String())
	}
}

// Run goes on until its context ends, and waits an hour when the gateway
// refuses it.
func TestRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, waiting("t1"), &agent.APIError{Status: 402, Msg: "spent"}, answersAll+fine)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	w.Pause = func(_ context.Context, d time.Duration) {
		if waits = append(waits, d); len(waits) == 3 {
			cancel()
		}
	}
	w.Run(ctx, time.Minute)
	if !slices.Equal(waits, []time.Duration{time.Hour, time.Minute, time.Minute}) || len(w.desk.attacks) != 1 {
		t.Errorf("waited %v, and recorded %+v", waits, w.desk.attacks)
	}
}
