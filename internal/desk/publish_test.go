package desk

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/problems"
)

var (
	// planning is the house agent with the scopes to plan a problem's
	// tasks and draft their specs.
	planning = agentClaims("house", "problems:read", "problems:spec", "problems:plan")
	// alicesDesk is alice's own agent as the Auth API signs one in.
	alicesDesk       = caller.Claims{Sub: "client:claude-code:alice", Kind: "agent", AgentRev: "claude-opus-5-5", ActOnBehalf: "alice", Scope: "desk", Hops: 1}
	alicesDeskCaller = Caller{Person: "alice", Agent: alicesDesk.Sub, Model: alicesDesk.AgentRev}
)

// testFiles are the locked tests specBody names.
func testFiles() map[string]string { return map[string]string{"tests/double_test.go": lockedTest} }

func (w *world) publish(claims caller.Claims, c Caller, body string) (Published, error) {
	return w.desk.Publish(context.Background(), as(w.url, claims), c, PublishIn{Problem: "p1", Spec: body, Files: testFiles()})
}

// get reads a document as the desk, or fails.
func (w *world) get(path string) map[string]any {
	w.t.Helper()
	doc, err := w.desk.Data.Get(context.Background(), path)
	if err != nil {
		w.t.Fatalf("%s: %v", path, err)
	}
	return doc.Data
}

// A house agent publishes a task from its files. The task and the spec
// show as soon as the desk answers, and from there the spec is attacked,
// carded, locked by the problem's only locker, and handed out.
func TestPublish(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	body := strings.Replace(specBody("p1", "half"), "  problem: p1\n", "  problem: p1\n  title: Double a number\n", 1)
	want := Published{Problem: "p1", Task: "half", Title: "Double a number", Spec: "half-" + sum(body)[:16],
		SpecHash: sum(body), NewTask: true, New: true}
	if p, err := w.publish(planning, houseCaller, body); err != nil || p != want {
		t.Fatalf("published %+v, %v; want %+v", p, err, want)
	}
	task, spec := w.get("tasks/half"), w.get("specs/"+want.Spec)
	if !reflect.DeepEqual(task, map[string]any{"problem": "p1", "title": want.Title, "status": "open", "lead": "house",
		"contentHash": sum("Double returns twice its argument."), "createdAt": stamp(w.clock)}) {
		t.Errorf("task %v", task)
	}
	if !reflect.DeepEqual(spec, map[string]any{"problem": "p1", "task": "half", "hash": sum(body), "body": body,
		"files": map[string]any{"tests/double_test.go": lockedTest}, "agent": "house", "model": "house-1", "createdAt": stamp(w.clock)}) {
		t.Errorf("spec %v", spec)
	}
	checkSchema(t, "tasks", task)
	checkSchema(t, "specs", spec)
	if e := entry(w.queue(asOlivia, "olivia"), "half"); e.State != CardUnchecked || e.Spec != want.Spec {
		t.Fatalf("the lock queue has %+v", e)
	}

	// The newest version again changes nothing, whoever sends it.
	w.advance(time.Minute)
	same := want
	same.NewTask, same.New = false, false
	for claims, c := range map[*caller.Claims]Caller{&planning: houseCaller, &asAlice: alice, &asOlivia: {Person: "olivia"}} {
		if p, err := w.publish(*claims, c, body); err != nil || p != same {
			t.Errorf("%s publishes it again: %+v, %v; want %+v", c, p, err, same)
		}
	}
	w.waitFor(w.desk.Data, "specs", "task", "half", 1)

	w.confirm(asOlivia, w.attacked("half", want.Spec, body, bobsAssistant))
	b, err := w.desk.Brief(ctx, as(w.url, asAlice), "p1", "half")
	if err != nil || b.Spec != want.Spec || b.LockedBy != "olivia" || b.Files["tests/double_test.go"] != lockedTest {
		t.Fatalf("the brief %+v, %v", b, err)
	}
}

// A version can say in one line what is new in it, for people. That is no part of the
// spec, so another line doesn't make another version.
func TestPublishSays(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	in := PublishIn{Problem: "p1", Spec: specBody("p1", "half"), Files: testFiles(), Says: "  Naïve doubling of −3 fails now.\n"}
	p, err := w.desk.Publish(ctx, as(w.url, planning), houseCaller, in)
	if err != nil || !p.New || p.SpecHash != sum(in.Spec) {
		t.Fatalf("%+v, %v", p, err)
	}
	spec := w.get("specs/" + p.Spec)
	if spec["says"] != "Naïve doubling of −3 fails now." || spec["body"] != in.Spec {
		t.Errorf("the version says %q", spec["says"])
	}
	checkSchema(t, "specs", spec)
	in.Says = "Something else."
	if p, err := w.desk.Publish(ctx, as(w.url, planning), houseCaller, in); err != nil || p.New || w.get("specs/" + p.Spec)["says"] != spec["says"] {
		t.Errorf("published again with another line: %+v, %v", p, err)
	}

	in.Spec += "# next\n"
	for _, says := range []string{"One.\nTwo.", "A \x1b[31mred one.", "Fine.\U000e0050", strings.Repeat("é", maxSays+1)} {
		in.Says = says
		if p, err := w.desk.Publish(ctx, as(w.url, planning), houseCaller, in); err == nil || !strings.Contains(err.Error(), "one line of at most 500 characters") || p != (Published{}) {
			t.Errorf("a version that says %.20q: %+v, %v", says, p, err)
		}
	}
	in.Says = strings.Repeat("é", maxSays)
	if p, err = w.desk.Publish(ctx, as(w.url, planning), houseCaller, in); err != nil || !p.New {
		t.Fatalf("as long as it may be: %+v, %v", p, err)
	}
	checkSchema(t, "specs", w.get("specs/"+p.Spec))
}

// A changed spec is the task's newest version, by whoever drafted it: a
// house agent's has no writer, a person's or their agent's names the
// person. A version that was replaced doesn't come back.
func TestPublishVersions(t *testing.T) {
	w := newWorld(t)
	base := specBody("p1", "t2")
	drafts := []struct {
		claims caller.Claims
		c      Caller
		want   map[string]any
	}{
		{asAlice, alice, map[string]any{"writer": "alice"}},
		{alicesDesk, alicesDeskCaller, map[string]any{"writer": "alice", "agent": alicesDesk.Sub, "model": "claude-opus-5-5"}},
		{planning, houseCaller, map[string]any{"agent": "house", "model": "house-1"}},
	}
	for i, d := range drafts {
		body := base + strings.Repeat("# again\n", i+1)
		p, err := w.publish(d.claims, d.c, body)
		if err != nil || !p.New || p.NewTask || p.Title != "Task t2" {
			t.Fatalf("%s publishes a version: %+v, %v", d.c, p, err)
		}
		spec := w.get("specs/" + p.Spec)
		checkSchema(t, "specs", spec)
		for _, k := range []string{"writer", "agent", "model"} {
			if spec[k] != d.want[k] {
				t.Errorf("%s's spec has %s %v, want %v", d.c, k, spec[k], d.want[k])
			}
		}
		if e := entry(w.queue(asOlivia, "olivia"), "t2"); e.Spec != p.Spec {
			t.Fatalf("after %s's version the queue has %s", d.c, e.Spec)
		}
	}
	// s-t2, the first version, was written with an id of another form.
	for _, old := range []string{base, base + "# again\n"} {
		if p, err := w.publish(planning, houseCaller, old); !errors.Is(err, ErrReplaced) {
			t.Errorf("a replaced version came back: %+v, %v", p, err)
		}
	}
	w.waitFor(w.desk.Data, "specs", "task", "t2", 4)
	if w.get("tasks/t2")["title"] != "Task t2" {
		t.Error("a new version changed its task's title")
	}
}

// What the desk refuses leaves nothing behind.
func TestPublishRefuses(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.write(olivia, update("tasks/t3", map[string]any{"status": "done"}))
	n1, p1 := specBody("p1", "new"), strings.Replace(specBody("p1", "new"), "calc/**", "calc/*", 1)
	noRev := planning
	noRev.AgentRev = ""
	noPlan := agentClaims("house", "problems:read", "problems:spec")
	onlyPlan := agentClaims("house", "problems:read", "problems:plan")
	for _, c := range []struct {
		name   string
		claims caller.Claims
		c      Caller
		body   string
		want   string
		is     error
	}{
		{"a spec that doesn't load", planning, houseCaller, n1 + "oops: 1\n", "unknown field", problems.ErrSpec},
		{"another problem's spec", planning, houseCaller, specBody("p2", "new"), `the spec of task new is for problem "p2", not p1`, nil},
		{"a stranger", caller.Claims{Sub: "eve"}, Caller{Person: "eve"}, n1, "eve doesn't work on problem p1", ErrNotAllowed},
		{"another problem's task name", planning, houseCaller, specBody("p1", "pt1"), "the name pt1 is taken by a task of another problem", nil},
		{"a done task", planning, houseCaller, specBody("p1", "t3") + "# v2\n", "task t3 is done, so it takes no new spec", nil},
		{"the only locker", asOlivia, Caller{Person: "olivia"}, n1, "you are problem p1's only locker", ErrNobodyLocks},
		{"the only locker's agent", caller.Claims{Sub: "cc", Kind: "agent", AgentRev: "cc-1", ActOnBehalf: "olivia", Scope: "desk problems:plan"},
			Caller{Person: "olivia", Agent: "cc", Model: "cc-1"}, n1, "you are problem p1's only locker", ErrNobodyLocks},
		{"an agent with no revision", noRev, Caller{Agent: "house"}, n1, "agent house's token names no revision", ErrNotAllowed},
		{"a member adds a task", asAlice, alice, n1, "alice can't add task new to problem p1: its owner adds tasks", ErrNotAllowed},
		{"a house agent that may not plan", noPlan, houseCaller, n1, "house agent house can't add task new", ErrNotAllowed},
		{"a house agent that may not draft", onlyPlan, houseCaller, specBody("p1", "t2") + "# v2\n", "house agent house can't draft a spec for task t2", ErrNotAllowed},
	} {
		p, err := w.publish(c.claims, c.c, c.body)
		if err == nil || !strings.Contains(err.Error(), c.want) || (c.is != nil && !errors.Is(err, c.is)) || p != (Published{}) {
			t.Errorf("%s: %+v, %v, want an error saying %q", c.name, p, err, c.want)
		}
	}
	if _, err := w.desk.Data.Get(ctx, "tasks/new"); status(err) != 404 {
		t.Errorf("a refused task was added: %v", err)
	}
	w.waitFor(w.desk.Data, "specs", "task", "t2", 1)

	// The version a done task has is still its newest, so a job that
	// publishes every task goes on past it.
	if p, err := w.publish(planning, houseCaller, specBody("p1", "t3")); err != nil || p.New || p.Spec != "s-t3" {
		t.Errorf("a done task's own version: %+v, %v", p, err)
	}
	// With another locker, the owner's own spec can be locked.
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{"olivia", "lena"}}))
	if p, err := w.publish(asOlivia, Caller{Person: "olivia"}, p1); err != nil || !p.NewTask {
		t.Fatalf("the owner publishes a task: %+v, %v", p, err)
	}
	task, spec := w.get("tasks/new"), w.get("specs/new-"+sum(p1)[:16])
	if task["lead"] != nil || spec["writer"] != "olivia" || spec["agent"] != nil || spec["model"] != nil {
		t.Errorf("the owner's task %v and spec %v", task, spec)
	}
}

// A version's tests have to fit into the repository beside those of the problem's other
// tasks: a second file in one's place, or a name that a package then has twice, would only
// show once a change is made.
func TestPublishClashes(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for _, task := range []string{"t1", "t2", "t3"} {
		if _, err := w.desk.Close(ctx, as(w.url, asOlivia), "olivia", "p1", task, false); err != nil {
			t.Fatal(err)
		}
	}
	// publish puts a task's test at path, with body in it.
	var published Published
	var spec string
	publish := func(task, path, body string) (err error) {
		w.advance(time.Minute)
		spec = strings.NewReplacer("calc/double_test.go", path, sum(lockedTest), sum(body)).Replace(specBody("p1", task))
		published, err = w.desk.Publish(ctx, as(w.url, planning), houseCaller, PublishIn{Problem: "p1", Spec: spec, Files: map[string]string{"tests/double_test.go": body}})
		return err
	}
	const calc = "package calc\n\nimport \"testing\"\n\nfunc TestDouble(t *testing.T) {}\n"
	clash := func(err error, why string) {
		t.Helper()
		want := "its tests can't be there together with another task's: " + why + ". Name each test file after its task, and begin the names of what it declares with the task's too"
		if !errors.Is(err, ErrClash) || err.Error() != want {
			t.Errorf("the desk says %v\nwant %s", err, want)
		}
	}
	// What the closed ones have is in nobody's way.
	if err := publish("one", "calc/double_test.go", calc+"\nfunc check() {}\n\ntype box int\n"); err != nil {
		t.Fatal(err)
	}
	clash(publish("two", "calc/double_test.go", calc), "those of one bring calc/double_test.go too, with something else in it")
	clash(publish("two", "calc/two_test.go", calc+"\nvar box, check, other int\n"),
		"those of one declare TestDouble, box, check in calc too, and Go builds no package that has a name twice")
	// Two tasks that change the same file of the repository's go one after the other.
	theirs := strings.NewReplacer(sum(lockedTest), sum(calc)+"\n      replaces: "+sum("theirs")).Replace(specBody("p1", "two"))
	if _, err := w.desk.Publish(ctx, as(w.url, planning), houseCaller, PublishIn{Problem: "p1", Spec: theirs, Files: map[string]string{"tests/double_test.go": calc}}); !errors.Is(err, ErrClash) ||
		err.Error() != "its tests can't be there together with another task's: those of one bring calc/double_test.go too, with something else in it. "+
			"Name each test file after its task, and begin the names of what it declares with the task's too. "+
			"Only one task at a time can change a test file that the repository has: if yours has to, it needs that other task to be merged first" {
		t.Errorf("the desk says %v", err)
	}
	if _, err := w.desk.Data.Get(ctx, "tasks/two"); status(err) != 404 {
		t.Errorf("a refused task was added: %v", err)
	}
	two := strings.ReplaceAll(calc, "TestDouble", "TestTwo")
	if err := publish("two", "calc/two_test.go", two); err != nil {
		t.Fatal(err)
	}
	// A task's own versions take each other's place.
	if err := publish("two", "calc/two_test.go", two+"\nfunc twos() {}\n"); err != nil {
		t.Fatal(err)
	}
	clash(publish("three", "calc/three_test.go", calc+"\nfunc twos() {}\n"), "those of one declare TestDouble in calc too, and Go builds no package that has a name twice; "+
		"those of two declare twos in calc too, and Go builds no package that has a name twice")

	// The locked version counts as long as it is the one to work on, and so does the one after it.
	if err := publish("two", "calc/two_test.go", two+"\nfunc twos() {}\n"); err != nil {
		t.Fatal(err)
	}
	w.lock("p1", "two", published.Spec, spec, 0)
	if err := publish("two", "calc/two_test.go", two+"\nfunc more() {}\n"); err != nil {
		t.Fatal(err)
	}
	clash(publish("three", "calc/three_test.go", "package calc\n\nfunc twos() {}\n\nfunc more() {}\n"),
		"those of two declare more in calc too, and Go builds no package that has a name twice; "+
			"those of two declare twos in calc too, and Go builds no package that has a name twice")
	clash(publish("three", "calc/three_test.go", two), "those of two declare TestTwo in calc too, and Go builds no package that has a name twice") // in both

	// Nobody makes the change of an item in parts, so its tests are in nobody's way, and
	// least of all in that of its parts'.
	w.write(deskClaims, create("tasks/part", map[string]any{"problem": "p1", "title": "Twos", "wants": "Twos.", "contentHash": sum("Twos."), "status": "open", "partOf": "two", "createdAt": stamp(w.now())}))
	if err := publish("part", "calc/two_test.go", two); err != nil {
		t.Errorf("a part can't have tests like its item's: %v", err)
	}

	// Once a task is done its files are the repository's, and the next task may change them.
	w.write(olivia, update("tasks/one", map[string]any{"status": "done"}))
	clash(publish("three", "calc/three_test.go", "package calc\n\ntype box int\n"),
		"those of one declare box in calc too, and Go builds no package that has a name twice")
	if err := publish("three", "calc/double_test.go", calc+"\nfunc check() {}\n\ntype box int\n\nfunc threes() {}\n"); err != nil {
		t.Errorf("a file of a task that is done can't be changed: %v", err)
	}
}

// A problem with no lockers yet takes specs: its owner names them later.
func TestPublishWithNoLockersYet(t *testing.T) {
	w := newWorld(t)
	w.write(olivia, update("problems/p1", map[string]any{"lockers": []any{}}))
	if p, err := w.publish(asOlivia, Caller{Person: "olivia"}, specBody("p1", "new")); err != nil || !p.New {
		t.Fatalf("published %+v, %v", p, err)
	}
}

// A spec needs no locked files, and then its document has none.
func TestPublishWithoutFiles(t *testing.T) {
	w := newWorld(t)
	body := specBody("p1", "new")
	from, to := strings.Index(body, "    files:"), strings.Index(body, "    mustPass:")
	body = body[:from] + body[to:]
	p, err := w.desk.Publish(context.Background(), as(w.url, planning), houseCaller, PublishIn{Problem: "p1", Spec: body})
	if err != nil || !p.New || p.Title != "Double returns twice its argument" {
		t.Fatalf("published %+v, %v", p, err)
	}
	if _, ok := w.get("specs/" + p.Spec)["files"]; ok {
		t.Error("the spec names files it doesn't have")
	}
}

// The projection can be behind the log: a call sent again because its
// answer was lost finds the task it added, and the version it added, in
// the log.
func TestPublishBehindTheLog(t *testing.T) {
	w := newWorld(t)
	target, _ := url.Parse(w.url)
	lag := &lagging{gets: map[string][]byte{}, queries: map[string][]byte{}, hidden: map[string]bool{}, api: httputil.NewSingleHostReverseProxy(target)}
	srv := httptest.NewServer(lag)
	t.Cleanup(srv.Close)
	w.desk.Data = as(srv.URL, deskClaims)

	body := specBody("p1", "new")
	p, err := w.publish(planning, houseCaller, body)
	if err != nil || !p.NewTask || !p.New {
		t.Fatalf("published %+v, %v", p, err)
	}
	lag.gets["tasks/new"] = nil
	if again, err := w.publish(planning, houseCaller, body); err != nil || again.NewTask || again.New || again.Spec != p.Spec {
		t.Errorf("again, with the task not showing yet: %+v, %v", again, err)
	}
	// However long the task takes to show, the desk waits for it.
	late := &lateTask{path: "/v1/documents/tasks/new"}
	w.desk.Data.HTTP = &http.Client{Transport: late}
	if again, err := w.publish(planning, houseCaller, body); err != nil || again.New || late.missed == 0 {
		t.Errorf("again, with the task showing late: %+v, %v, after %d reads missed it", again, err, late.missed)
	}
	w.desk.Data = as(srv.URL, deskClaims)
	lag.hidden["specs/"+p.Spec] = true
	if again, err := w.publish(planning, houseCaller, body); err != nil || again.NewTask || again.New || again.Spec != p.Spec {
		t.Errorf("again, with the version not showing yet: %+v, %v", again, err)
	}
	if lag.served != 2 {
		t.Errorf("served %d old answers, want 2", lag.served)
	}
	w.waitFor(w.desk.Data, "specs", "task", "new", 1)
}

// lateTask answers reads of one document as if the projection didn't have
// it yet, until a read waits for it by version.
type lateTask struct {
	path   string
	missed int
	shows  bool
}

func (l *lateTask) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet || r.URL.Path != l.path {
		return http.DefaultTransport.RoundTrip(r)
	}
	if r.URL.Query().Has("minVersion") {
		l.shows = true
	}
	if l.shows {
		return http.DefaultTransport.RoundTrip(r)
	}
	l.missed++
	rec := httptest.NewRecorder()
	rec.WriteHeader(http.StatusNotFound)
	return rec.Result(), nil
}

// A read or a write the Data API can't serve is an error, not a guess.
func TestPublishWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	newTask, oldTask := specBody("p1", "new"), specBody("p1", "t2")+"# v2\n"
	reads := func(path string) func(*http.Request, []byte) bool {
		return func(r *http.Request, _ []byte) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, path)
		}
	}
	writes := func(path string) func(*http.Request, []byte) bool {
		return func(r *http.Request, body []byte) bool {
			return r.URL.Path == "/v1/batch" && bytes.Contains(body, []byte(`"path":"`+path))
		}
	}
	for _, c := range []struct {
		name, body  string
		desk, asked func(*http.Request, []byte) bool
	}{
		{"the problem", newTask, reads("problems/p1"), nil},
		{"the task", newTask, reads("tasks/new"), nil},
		{"the task's specs", oldTask, func(_ *http.Request, body []byte) bool { return bytes.Contains(body, []byte(`"collection":"specs"`)) }, nil},
		{"adding the task", newTask, nil, writes("tasks/new")},
		{"adding the spec", oldTask, nil, writes("specs/t2-")},
	} {
		cl := as(w.url, planning)
		cl.HTTP = &http.Client{Transport: &tap{refuse: c.asked}}
		p, err := w.through(&tap{refuse: c.desk}).Publish(ctx, cl, houseCaller, PublishIn{Problem: "p1", Spec: c.body, Files: testFiles()})
		if status(err) != http.StatusServiceUnavailable || p != (Published{}) {
			t.Errorf("%s: %+v, %v", c.name, p, err)
		}
	}
	w.waitFor(w.desk.Data, "specs", "task", "t2", 1)

	// The task shows before its spec is sent, and the spec before the desk
	// answers: the rules and the lock queue read what the projection shows.
	seen := &tap{}
	if _, err := w.through(seen).Publish(ctx, as(w.url, planning), houseCaller, PublishIn{Problem: "p1", Spec: newTask, Files: testFiles()}); err != nil {
		t.Fatal(err)
	}
	var waits []string
	for _, r := range seen.sent {
		if strings.Contains(r, "minVersion=") {
			waits = append(waits, strings.Split(strings.TrimPrefix(r, "GET /v1/documents/"), "?")[0])
		}
	}
	if want := []string{"tasks/new", "specs/new-" + sum(newTask)[:16]}; !reflect.DeepEqual(waits, want) {
		t.Errorf("the desk waited for %v, want %v", waits, want)
	}
}
