package deskcli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// ciMain is the subject of a CI job on the repository's main branch.
const ciMain = "repo:acme/app:ref:refs/heads/main"

// ciPlatform is a CI platform that gives its jobs tokens, as GitHub does.
func ciPlatform(t *testing.T, now func() time.Time) *auth.Issuer {
	t.Helper()
	keys, err := auth.EphemeralKeys("ci")
	if err != nil {
		t.Fatal(err)
	}
	i := &auth.Issuer{Audience: "flyerbase-auth", Keys: keys, TTL: 5 * time.Minute, RefreshTTL: time.Hour, Now: now}
	srv := httptest.NewServer((&auth.Service{Project: "ci", Env: "ci", Issuer: i, Config: &auth.Config{}}).Handler())
	t.Cleanup(srv.Close)
	i.URL = srv.URL
	return i
}

// ciToken is a CI job's token, in a file.
func (w *deskWorld) ciToken(sub string) string {
	w.t.Helper()
	tok, _, err := w.ci.Mint(auth.Claims{Claims: jwt.Claims{Subject: sub}})
	if err != nil {
		w.t.Fatal(err)
	}
	return w.file("ci.token", tok)
}

// publishTool gives a stand-in desk server desk_publish. The problem has
// every task named old, takes a new version of the ones named again, has a
// newer one of the ones named behind, and refuses the ones named taken. It
// says the problem isn't there for the ones named early. After a task named
// last, it takes no more from the same token. The caller had the ones named held
// to write their tests.
func (w *deskWorld) publishTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{Name: desk.ToolPublish}, func(_ context.Context, req *mcp.CallToolRequest, in desk.PublishIn) (*mcp.CallToolResult, desk.Published, error) {
		w.record(req, desk.ToolPublish, in)
		l, err := problems.CheckVersion(in.Spec, in.Files)
		if err != nil {
			return nil, desk.Published{}, err
		}
		name := l.Metadata.Name
		if strings.HasPrefix(name, "early") {
			return nil, desk.Published{}, desk.NoProblem(in.Problem)
		}
		out := desk.Published{Problem: in.Problem, Task: name, Title: l.TaskTitle(), Spec: name + "-" + l.SHA256[:16], SpecHash: l.SHA256, New: true, NewTask: true}
		switch {
		case strings.HasPrefix(name, "taken"):
			return nil, desk.Published{}, fmt.Errorf("the name %s is taken by a task of another problem on this desk: name this one something else", name)
		case strings.HasPrefix(name, "behind"):
			return nil, desk.Published{}, fmt.Errorf("%w: task %s had this very version before", desk.ErrReplaced, name)
		case strings.HasPrefix(name, "old"):
			out.New, out.NewTask = false, false
		case strings.HasPrefix(name, "again"):
			out.NewTask = false
		case strings.HasPrefix(name, "held"):
			out.NewTask, out.Released = false, true
		case strings.HasPrefix(name, "last"):
			w.mu.Lock()
			w.refused[strings.TrimPrefix(req.Extra.Header.Get("Authorization"), "Bearer ")] = true
			w.mu.Unlock()
		}
		return nil, out, nil
	})
}

// roadmap is a repository whose problem roadmap has these tasks, each with
// a locked test of its own.
func roadmap(t *testing.T, tasks ...string) string {
	t.Helper()
	repo := t.TempDir()
	for _, name := range tasks {
		dir := filepath.Join(repo, "problems", "roadmap", name)
		if err := os.MkdirAll(filepath.Join(dir, "testdata"), 0o755); err != nil {
			t.Fatal(err)
		}
		for file, content := range map[string]string{"task.yaml": taskFile(name), "testdata/" + name + "_test.go": taskTest(name)} {
			if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(file)), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return repo
}

func taskTest(name string) string { return "package calc // " + name + "\n" }

func taskFile(name string) string {
	h := sha256.Sum256([]byte(taskTest(name)))
	return fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: %[1]s
spec:
  problem: roadmap
  title: Do %[1]s
  brief:
    objective: Double does what %[1]s asks.
  allowedPaths: ["calc/**"]
  tests:
    files:
    - path: calc/%[1]s_test.go
      source: testdata/%[1]s_test.go
      sha256: %[2]s
    mustPass:
    - package: ./calc
      tests: [TestDouble]
`, name, hex.EncodeToString(h[:]))
}

func specID(name string) string {
	h := sha256.Sum256([]byte(taskFile(name)))
	return name + "-" + hex.EncodeToString(h[:])[:16]
}

// published are the tasks the desk was sent, in order, all by who and each
// as its directory has it.
func (w *deskWorld) published(who string) []string {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var tasks []string
	for _, c := range w.calls {
		in, ok := c.in.(desk.PublishIn)
		if !ok {
			continue
		}
		l, err := problems.CheckVersion(in.Spec, in.Files)
		if err != nil {
			w.t.Fatal(err)
		}
		name := l.Metadata.Name
		if c.who != who || !reflect.DeepEqual(in, desk.PublishIn{Problem: "roadmap", Spec: taskFile(name),
			Files: map[string]string{"testdata/" + name + "_test.go": taskTest(name)}}) {
			w.t.Errorf("%s published %+v, want %s to publish task %s as its directory has it", c.who, in, who, name)
		}
		tasks = append(tasks, name)
	}
	w.calls = nil
	return tasks
}

func TestDeskPublish(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "old-one", "a-new-one", "again-one")
	out := w.must("publish", "-problem", "roadmap", "-repo", repo)
	want := "TASK       NOW          SPEC                        TITLE\n" +
		"a-new-one  new task     " + specID("a-new-one") + "  Do a-new-one\n" +
		"again-one  new version  " + specID("again-one") + "  Do again-one\n" +
		"old-one    no change    " + specID("old-one") + "    Do old-one\n" +
		"\n2 new specs wait for a lock assistant's attack, then the checker's card, then a lock: flyerbase desk locks -problem roadmap\n"
	if out != want {
		t.Errorf("publish printed\n%s\nwant\n%s", out, want)
	}
	if got := w.published(w.saved().Agent); !reflect.DeepEqual(got, []string{"a-new-one", "again-one", "old-one"}) {
		t.Errorf("published %v", got)
	}

	// The ones named alone, in the order given; here is the repository by
	// default; and nothing waits when nothing changed.
	t.Chdir(repo)
	out = w.must("publish", "-problem", "roadmap", "old-one")
	if want := "TASK     NOW        SPEC                      TITLE\nold-one  no change  " + specID("old-one") + "  Do old-one\n"; out != want {
		t.Errorf("publish printed\n%s\nwant\n%s", out, want)
	}
	if got := w.published(w.saved().Agent); !reflect.DeepEqual(got, []string{"old-one"}) {
		t.Errorf("published %v", got)
	}
	w.must("publish", "-problem", "roadmap", "old-one", "a-new-one")
	if got := w.published(w.saved().Agent); !reflect.DeepEqual(got, []string{"old-one", "a-new-one"}) {
		t.Errorf("published %v", got)
	}
}

// With -spec, one version is published from wherever it was written, with what
// writing it took. For someone who held the task to write its tests, that ends
// their lease.
func TestDeskPublishSpec(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "held-one", "a-new-one", "behind-one")
	spec := func(task string) string { return filepath.Join(repo, "problems", "roadmap", task, "task.yaml") }
	t.Chdir(t.TempDir()) // which is no repository
	says := ""
	sent := func(task string, tokens int64) {
		t.Helper()
		if c := w.lastCall(); c.who != w.saved().Agent || !reflect.DeepEqual(c.in, desk.PublishIn{Problem: "roadmap", Spec: taskFile(task),
			Files: map[string]string{"testdata/" + task + "_test.go": taskTest(task)}, Says: says, Tokens: tokens}) {
			t.Errorf("sent %+v; want %s with %d tokens", c, task, tokens)
		}
	}
	out := w.must("publish", "-problem", "roadmap", "-spec", spec("held-one"), "-tokens", "52000")
	want := "TASK      NOW          SPEC                       TITLE\n" +
		"held-one  new version  " + specID("held-one") + "  Do held-one\n" +
		"\n1 new spec waits for a lock assistant's attack, then the checker's card, then a lock: flyerbase desk locks -problem roadmap\n" +
		"\nThat was your lease on task held-one, to write its tests: it has ended.\n"
	if out != want {
		t.Errorf("publish -spec printed\n%s\nwant\n%s", out, want)
	}
	sent("held-one", 52000)

	// Somebody who didn't hold it hears of no lease.
	says = "It checks nothing at all, too."
	out = w.must("publish", "-problem", "roadmap", "-spec", spec("a-new-one"), "-says", says)
	if strings.Contains(out, "lease") || !strings.Contains(out, "\na-new-one  new task  ") {
		t.Errorf("publish -spec of a new task printed\n%s", out)
	}
	sent("a-new-one", 0)

	// Whoever names a version wants to know that the desk has a newer one.
	out, _, err := w.run("publish", "-problem", "roadmap", "-spec", spec("behind-one"))
	if !errors.Is(err, errDeskRefused) || !strings.Contains(out, "\nbehind-one  refused  -     "+desk.ErrReplaced.Error()) {
		t.Errorf("a version from before: %v\n%s", err, out)
	}

	// An older desk takes the version without what it says about itself.
	type olderIn struct {
		Problem string            `json:"problem"`
		Spec    string            `json:"spec"`
		Files   map[string]string `json:"files,omitempty"`
		Tokens  int64             `json:"tokens,omitempty"`
	}
	mcp.AddTool(w.agents, &mcp.Tool{Name: desk.ToolPublish}, func(_ context.Context, req *mcp.CallToolRequest, in olderIn) (*mcp.CallToolResult, desk.Published, error) {
		w.record(req, desk.ToolPublish, in)
		return nil, desk.Published{Problem: in.Problem, Task: "a-new-one", Title: "Do a-new-one", Spec: specID("a-new-one"), New: true}, nil
	})
	if out = w.must("publish", "-problem", "roadmap", "-spec", spec("a-new-one"), "-says", says); !strings.Contains(out, "\na-new-one  new version  ") {
		t.Errorf("at an older desk it printed\n%s", out)
	}
}

// A directory with an item file asks for something: it is added before the
// tests that are for it, or alone while nobody has written any.
func TestDeskPublishItems(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "again-one", "old-one", "taken-one", "two")
	asks := func(task, text string) {
		t.Helper()
		dir := filepath.Join(repo, "problems", "roadmap", task)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "item.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, task := range []string{"a-wish", "again-one", "old-one", "old-wish", "other-one", "taken-one", "two"} {
		asks(task, "# Do "+task+"\n\nI want "+task+".\n")
	}
	out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo)
	want := "TASK       NOW          SPEC                        TITLE\n" +
		"a-wish     new item     -                           Do a-wish\n" +
		"again-one  new item     -                           Do again-one\n" +
		"old-wish   no change    -                           Do old-wish\n" +
		"taken-one  new item     -                           Do taken-one\n" +
		"two        new item     -                           Do two\n" +
		"again-one  new version  " + specID("again-one") + "  Do again-one\n" +
		"old-one    no change    " + specID("old-one") + "    Do old-one\n" +
		"two        new task     " + specID("two") + "        Do two\n" +
		"other-one  refused      -                           the name is taken: task other-one asks for something else\n" +
		"taken-one  refused      -                           the name taken-one is taken by a task of another problem on this desk: name this one something else\n" +
		"\n1 new item waits for someone to write its tests.\n" +
		"\n2 new specs wait for a lock assistant's attack, then the checker's card, then a lock: flyerbase desk locks -problem roadmap\n"
	if !errors.Is(err, errDeskRefused) || err.Error() != "the desk refused 2 of 7 tasks" || out != want {
		t.Errorf("publish: %v, and it printed\n%s\nwant\n%s", err, out, want)
	}
	var sent []string
	for _, c := range w.sent() {
		switch in := c.in.(type) {
		case desk.AddIn:
			if in.Problem != "roadmap" || in.Title != "Do "+in.Task || in.Wants != "I want "+in.Task+"." {
				t.Errorf("it added %+v", in)
			}
			sent = append(sent, "+"+in.Task)
		case desk.PublishIn:
			l, err := problems.CheckVersion(in.Spec, in.Files)
			if err != nil {
				t.Fatal(err)
			}
			sent = append(sent, l.Metadata.Name)
		}
	}
	if want := []string{"+a-wish", "+again-one", "again-one", "+old-one", "old-one", "+old-wish", "+other-one", "+taken-one", "taken-one", "+two", "two"}; !slices.Equal(sent, want) {
		t.Errorf("it sent %v, want %v", sent, want)
	}

	// One item alone, as JSON.
	var got publishedTasks
	if out := w.must("publish", "-problem", "roadmap", "-repo", repo, "-json", "a-wish"); json.Unmarshal([]byte(out), &got) != nil ||
		!reflect.DeepEqual(got, publishedTasks{Problem: "roadmap", Items: []desk.Added{{Problem: "roadmap", Task: "a-wish", Title: "Do a-wish", New: true}}, Published: []desk.Published{}}) {
		t.Errorf("publish -json gave %+v", got)
	}

	// A problem that isn't open is asked for once, whatever comes first.
	repo = t.TempDir()
	asks("early-wish", "# A wish\n\nOne that comes early.\n")
	asks("early-wish-2", "# A wish\n\nOne that comes early, too.\n")
	w.sent()
	if out := w.must("publish", "-problem", "roadmap", "-repo", repo, "-if-open"); !strings.HasPrefix(out, "Published nothing: problem roadmap isn't open on the desk yet") || len(w.sent()) != 1 {
		t.Errorf("publish -if-open printed %q", out)
	}

	// Every mistake shows at once, and sends nothing.
	repo = roadmap(t, "one", "two")
	asks("a-wish", "# Only a title\n")
	asks("one", "\n")
	if err := os.WriteFile(filepath.Join(repo, "problems", "roadmap", "two", "task.yaml"), []byte("oops: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = w.run("publish", "-problem", "roadmap", "-repo", repo)
	if err == nil || len(w.sent()) != 0 {
		t.Fatalf("with mistakes: %v", err)
	}
	for _, want := range []string{"problems/roadmap/a-wish/item.md: item: it is only a title", "problems/roadmap/one/item.md: item: it has no title", `unknown field "oops"`} {
		if strings.Count(err.Error(), want) != 1 {
			t.Errorf("publish said %q, want %q in it once", err, want)
		}
	}
	if n := len(strings.Split(err.Error(), "\n")); n != 3 {
		t.Errorf("%d mistakes, want 3: %v", n, err)
	}
}

// An agent can publish a newer version than the repository has. A job that
// publishes every task leaves that one alone; a person who names it is told.
func TestDeskPublishBehind(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "behind-one", "old-one")
	args := []string{"publish", "-problem", "roadmap", "-repo", repo}
	want := "TASK        NOW                SPEC                      TITLE\n" +
		"old-one     no change          " + specID("old-one") + "  Do old-one\n" +
		"behind-one  newer on the desk  -                         \n"
	if out := w.must(args...); out != want {
		t.Errorf("publish printed\n%s\nwant\n%s", out, want)
	}
	var got publishedTasks
	if out := w.must(append(args, "-json")...); json.Unmarshal([]byte(out), &got) != nil || !slices.Equal(got.Newer, []string{"behind-one"}) || got.Refused != nil {
		t.Errorf("publish -json gave %+v", got)
	}
	if out, _, err := w.run(append(args, "behind-one")...); !errors.Is(err, errDeskRefused) || !strings.Contains(out, "behind-one  refused  -     replaced already: task behind-one had this very version before") {
		t.Errorf("by its name: %q, %v", out, err)
	}
}

// A person publishes as themselves with their own token, to the desk their
// agent uses or to one they name.
func TestDeskPublishAsYourself(t *testing.T) {
	w := newDeskWorld(t)
	repo := roadmap(t, "one")
	token := w.userToken("bob")
	args := []string{"publish", "-problem", "roadmap", "-repo", repo, "-token-file", token}
	if _, _, err := w.run(args...); err == nil || !strings.Contains(err.Error(), "name the desk with -desk") {
		t.Fatalf("no desk named: %v", err)
	}
	w.must(append(args, "-desk", w.desk.URL)...)
	w.login()
	w.must(args...)
	if got := w.published("bob"); !reflect.DeepEqual(got, []string{"one", "one"}) {
		t.Fatalf("published %v", got)
	}
}

// A CI job publishes as the house agent its platform's token stands for,
// with nothing kept on its machine.
func TestDeskPublishFromCI(t *testing.T) {
	w := newDeskWorld(t)
	repo := roadmap(t, "one", "two")
	args := func(token string) []string {
		return []string{"publish", "-problem", "roadmap", "-repo", repo, "-workload-token-file", token, "-auth", w.auth.URL + "/", "-desk", w.desk.URL}
	}
	w.must(args(w.ciToken(ciMain))...)
	if got := w.published("planner"); !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Fatalf("published %v", got)
	}
	if _, err := os.Stat(w.config); !os.IsNotExist(err) {
		t.Errorf("the job left %s behind: %v", w.config, err)
	}
	b, err := os.ReadFile(w.ciToken(ciMain))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.runIn(string(b), args("-")...); err != nil {
		t.Fatalf("with the token from stdin: %v", err)
	}
	if got := w.published("planner"); len(got) != 2 {
		t.Fatalf("published %v", got)
	}

	// A job on another branch isn't the house agent.
	if _, _, err := w.run(args(w.ciToken("repo:acme/app:ref:refs/heads/wip"))...); err == nil || !strings.Contains(err.Error(), "trade the workload token: the Auth API refused (access_denied)") {
		t.Fatalf("another branch's job: %v", err)
	}
	if got := w.published("planner"); got != nil {
		t.Fatalf("another branch's job published %v", got)
	}
}

// A task the desk refuses doesn't hold up the others, and the command
// fails all the same.
func TestDeskPublishRefused(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "one", "taken-one", "two", "taken-two")
	const why = "the name %s is taken by a task of another problem on this desk: name this one something else"
	out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo)
	if !errors.Is(err, errDeskRefused) || err.Error() != "the desk refused 2 of 4 tasks" {
		t.Fatalf("publish: %v", err)
	}
	for _, line := range []string{"one        new task  " + specID("one") + "  Do one\n", "taken-two  refused   -", fmt.Sprintf(why, "taken-one") + "\n", "\n2 new specs wait"} {
		if !strings.Contains(out, line) {
			t.Errorf("publish printed\n%s\nwithout %q", out, line)
		}
	}
	if got := w.published(w.saved().Agent); !reflect.DeepEqual(got, []string{"one", "taken-one", "taken-two", "two"}) {
		t.Errorf("published %v", got)
	}

	out, _, err = w.run("publish", "-problem", "roadmap", "-repo", repo, "-json", "taken-one", "one")
	var got publishedTasks
	if e := json.Unmarshal([]byte(out), &got); e != nil || !errors.Is(err, errDeskRefused) {
		t.Fatalf("publish -json: %q, %v, %v", out, e, err)
	}
	if want := (publishedTasks{Problem: "roadmap", Refused: []refusedTask{{Task: "taken-one", Why: fmt.Sprintf(why, "taken-one")}},
		Published: []desk.Published{{Problem: "roadmap", Task: "one", Title: "Do one", Spec: specID("one"), SpecHash: got.Published[0].SpecHash, NewTask: true, New: true}}}); !reflect.DeepEqual(got, want) {
		t.Errorf("publish -json gave %+v, want %+v", got, want)
	}
	if out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo, "-json", "taken-one"); !errors.Is(err, errDeskRefused) || !strings.Contains(out, `"published": []`) {
		t.Errorf("all refused: %q, %v", out, err)
	}
}

// Every task of a problem that isn't open yet would be refused, so publish
// asks once, and a job that goes ahead of the problem's owner needn't fail.
func TestDeskPublishBeforeItIsOpen(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "early-one", "early-two")
	args := []string{"publish", "-problem", "roadmap", "-repo", repo}
	out, _, err := w.run(args...)
	if !errors.Is(err, errDeskRefused) || err.Error() != "the desk refused: problem roadmap isn't open on it: its owner opens it with flyerbase desk open -problem roadmap" || out != "" {
		t.Errorf("publish: %q, %v", out, err)
	}
	if out := w.must(append(args, "-if-open")...); out != "Published nothing: problem roadmap isn't open on the desk yet, and its owner opens it with flyerbase desk open -problem roadmap.\n" {
		t.Errorf("publish -if-open printed %q", out)
	}
	var got publishedTasks
	if out := w.must(append(args, "-if-open", "-json")...); json.Unmarshal([]byte(out), &got) != nil || !got.NotOpen || !strings.Contains(out, `"published": []`) {
		t.Errorf("publish -if-open -json printed %s", out)
	}
	if got := w.published(w.saved().Agent); !reflect.DeepEqual(got, []string{"early-one", "early-one", "early-one"}) {
		t.Errorf("published %v, want one task sent each time", got)
	}

	// Any other refusal still fails, and so does one that comes later.
	repo = roadmap(t, "a-new-one", "early-one")
	if out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo, "-if-open"); !errors.Is(err, errDeskRefused) || !strings.Contains(out, "early-one  refused") {
		t.Errorf("a later refusal: %q, %v", out, err)
	}
	if out, _, err := w.run("publish", "-problem", "roadmap", "-repo", roadmap(t, "taken-one"), "-if-open"); !errors.Is(err, errDeskRefused) || !strings.Contains(out, "taken-one  refused") {
		t.Errorf("another refusal: %q, %v", out, err)
	}
}

// When the desk stops answering, publish stops too, and says what it had
// published.
func TestDeskPublishStops(t *testing.T) {
	w := newDeskWorld(t)
	repo := roadmap(t, "last-one", "more", "still-more")
	out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo, "-token-file", w.userToken("bob"), "-desk", w.desk.URL)
	if err == nil || errors.Is(err, errDeskRefused) || !strings.Contains(err.Error(), "publish task more: the desk refused your token") {
		t.Fatalf("publish: %v", err)
	}
	if !strings.Contains(out, "last-one  new task") || strings.Contains(out, "more") {
		t.Errorf("publish printed\n%s", out)
	}
	if got := w.published("bob"); !reflect.DeepEqual(got, []string{"last-one"}) {
		t.Errorf("published %v", got)
	}

	w.mu.Lock()
	w.allStale = true
	w.mu.Unlock()
	if out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo, "-token-file", w.userToken("bob"), "-desk", w.desk.URL); err == nil || out != "" {
		t.Errorf("nothing published: %q, %v", out, err)
	}
}

// A mistake in the repository or in the command sends nothing.
func TestDeskPublishMistakes(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repo := roadmap(t, "one", "two", "three")
	if err := os.WriteFile(filepath.Join(repo, "problems/roadmap/two/testdata/two_test.go"), []byte("package edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "problems/roadmap/three/task.yaml"), []byte(taskFile("four")), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, "problems", "roadmap"), 0o755); err != nil {
		t.Fatal(err)
	}
	token, ci := w.userToken("bob"), w.ciToken(ciMain)
	spec := func(task string) string { return filepath.Join(repo, "problems", "roadmap", task, "task.yaml") }
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"-repo", repo}, []string{"-problem is required"}},
		// Everything that is wrong, at once.
		{[]string{"-problem", "roadmap", "-repo", repo}, []string{`names problem "roadmap" and task "four"`, "locked test testdata/two_test.go has sha256"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "one", "gone"}, []string{"problems/roadmap/gone/task.yaml: no such file"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "../one"}, []string{"is not a task directory"}},
		{[]string{"-problem", "none", "-repo", repo}, []string{"problems/none: no such file"}},
		{[]string{"-problem", "roadmap", "-repo", empty}, []string{"problems/roadmap has no tasks"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-desk", w.desk.URL, "one"}, []string{"your agent acts on the desk it signed in to"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-token-file", token, "-workload-token-file", ci, "-auth", w.auth.URL, "one"}, []string{"not both"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-workload-token-file", ci, "-desk", w.desk.URL, "one"}, []string{"-workload-token-file and -auth go together"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-auth", w.auth.URL, "one"}, []string{"-workload-token-file and -auth go together"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-workload-token-file", ci, "-auth", w.auth.URL, "one"}, []string{"-desk is required"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-workload-token-file", ci, "-auth", "http://auth.example.com", "-desk", w.desk.URL, "one"}, []string{"want https, since tokens go there"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-workload-token-file", filepath.Join(empty, "gone"), "-auth", w.auth.URL, "-desk", w.desk.URL, "one"}, []string{"read workload token"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-token-file", filepath.Join(empty, "gone"), "one"}, []string{"read Flyerbase token"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-spec", spec("one")}, []string{"leave out -repo and the tasks"}},
		{[]string{"-problem", "roadmap", "-spec", spec("one"), "one"}, []string{"leave out -repo and the tasks"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-tokens", "5", "one"}, []string{"name its spec file with -spec"}},
		{[]string{"-problem", "roadmap", "-repo", repo, "-says", "It checks more.", "one"}, []string{"-says is about one version"}},
		{[]string{"-problem", "roadmap", "-spec", spec("gone")}, []string{"gone/task.yaml: no such file"}},
		{[]string{"-problem", "pilot", "-spec", spec("one")}, []string{`it is for problem "roadmap", not "pilot"`}},
		// Whoever wrote the tests reads how to put it right.
		{[]string{"-problem", "roadmap", "-spec", spec("two")}, []string{"locked test testdata/two_test.go has sha256", "\nflyerbase problems pin -spec " + spec("two") + " puts the hashes of its tests into it"}},
	} {
		out, _, err := w.run(append([]string{"publish"}, c.args...)...)
		if err == nil || out != "" {
			t.Errorf("publish %q: printed %q, %v", c.args, out, err)
			continue
		}
		for _, want := range c.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("publish %q: %v, want an error saying %q", c.args, err, want)
			}
		}
	}
	if n := w.callCount(); n != 0 {
		t.Errorf("mistakes reached the desk %d times", n)
	}
}

// TestDeskSlowDown publishes through a site that lets only so many requests
// to the desk at a time, as a public one does.
func TestDeskSlowDown(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	tasks := []string{"a1", "b2", "c3", "d4", "e5", "f6"}
	repo := roadmap(t, tasks...)
	publish := func() (string, error) {
		out, _, err := w.run("publish", "-problem", "roadmap", "-repo", repo)
		return out, err
	}
	site := func(tooMany func() (string, bool)) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.tooMany, w.slept, w.calls, w.sleepErr = tooMany, nil, nil, nil
	}
	const second = time.Second

	t.Run("waits and goes on", func(t *testing.T) {
		n := 0
		site(func() (string, bool) { n++; return "1", n%3 != 0 }) // two refusals to each request let through
		if _, err := publish(); err != nil {
			t.Fatal(err)
		}
		// Each task reached the desk once, whole.
		if got := w.published(w.saved().Agent); !slices.Equal(got, tasks) {
			t.Fatalf("published %v, want %v", got, tasks)
		}
		if len(w.slept) != n-n/3 || slices.ContainsFunc(w.slept, func(d time.Duration) bool { return d != second }) {
			t.Fatalf("%d requests waited %v", n, w.slept)
		}
	})

	for name, c := range map[string]struct {
		after string
		want  time.Duration
	}{
		"as long as it says":    {"7", 7 * second},
		"a second at least":     {"0", second},
		"a second if not told":  {"", second},
		"a second for a date":   {"Wed, 23 Dec 2026 16:00:00 GMT", second},
		"up to the most":        {"120", 120 * second},
		"a second for nonsense": {"-5", second},
	} {
		t.Run("waits "+name, func(t *testing.T) {
			n := 0
			site(func() (string, bool) { n++; return c.after, n == 1 })
			if _, err := publish(); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(w.slept, []time.Duration{c.want}) {
				t.Fatalf("waited %v, want %v", w.slept, c.want)
			}
		})
	}

	t.Run("gives up", func(t *testing.T) {
		for _, c := range []struct {
			after string
			want  []time.Duration
		}{
			{"121", nil},
			{"99999999999999999999", nil},
			{"50", []time.Duration{50 * second, 50 * second}},
		} {
			site(func() (string, bool) { return c.after, true })
			_, err := publish()
			if err == nil || !strings.Contains(err.Error(), "Too Many Requests") {
				t.Fatalf("after %s: %v, want the site's refusal", c.after, err)
			}
			if !slices.Equal(w.slept, c.want) {
				t.Fatalf("after %s: waited %v, want %v", c.after, w.slept, c.want)
			}
			if got := w.published(w.saved().Agent); len(got) != 0 {
				t.Fatalf("after %s: published %v", c.after, got)
			}
		}
	})

	t.Run("stops when told to", func(t *testing.T) {
		site(func() (string, bool) { return "1", true })
		w.sleepErr = context.Canceled
		if _, err := publish(); err == nil {
			t.Fatal("published after a wait that was called off")
		}
		if !slices.Equal(w.slept, []time.Duration{second}) {
			t.Fatalf("waited %v after being told to stop", w.slept)
		}
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestPatientTransport covers what the MCP client and HTTP transport hide:
// a second try sends the whole body again, a wait that is called off ends
// the request, and one whose body can't be sent twice isn't tried again.
func TestPatientTransport(t *testing.T) {
	off := errors.New("called off")
	for name, c := range map[string]struct {
		body   io.Reader
		sleep  error
		sent   []string
		status int
	}{
		"again":           {body: strings.NewReader("whole"), sent: []string{"whole", "whole"}, status: http.StatusOK},
		"called off":      {body: strings.NewReader("whole"), sleep: off, sent: []string{"whole"}},
		"can't be resent": {body: io.LimitReader(strings.NewReader("whole"), 9), sent: []string{"whole"}, status: http.StatusTooManyRequests},
	} {
		var sent []string
		site := roundTrip(func(r *http.Request) (*http.Response, error) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			_ = r.Body.Close()
			sent = append(sent, string(b))
			status := http.StatusTooManyRequests
			if len(sent) > 1 {
				status = http.StatusOK
			}
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})
		rt := &patientTransport{base: site, left: maxSlowDown, sleep: func(context.Context, time.Duration) error { return c.sleep }}
		req, err := http.NewRequest(http.MethodPost, "http://desk.test/mcp", c.body)
		if err != nil {
			t.Fatal(err)
		}
		status := 0
		resp, err := rt.RoundTrip(req)
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		if !errors.Is(err, c.sleep) || status != c.status || !slices.Equal(sent, c.sent) {
			t.Errorf("%s: status %d, error %v after sending %q; want %d, %v, %q", name, status, err, sent, c.status, c.sleep, c.sent)
		}
	}
}

func TestSleepFor(t *testing.T) {
	if err := sleepFor(t.Context(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	if err := sleepFor(ctx, time.Hour); !errors.Is(err, context.Canceled) || time.Since(start) > time.Minute {
		t.Fatalf("a wait that was called off ended with %v after %v", err, time.Since(start))
	}
}
