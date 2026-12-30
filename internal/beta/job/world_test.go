package job

import (
	"archive/tar"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// world is a repository on a stand-in for GitHub, whose CI runs what the files say,
// and a desk that lists what passed.
type world struct {
	t      *testing.T
	remote string
	job    Job
	now    time.Time
	hub    *githubtest.Hub
	desk   desk.Changes
	said   []string            // in the last run
	again  time.Duration       // how long after it the next one is due
	left   []string            // what the checker read was left out, each as "task: why [broke]"
	n      int                 // of the last pull request
	broken map[string][]string // the tests that fail, by commit
}

const start = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n"

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, remote: filepath.Join(t.TempDir(), "app"), now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), broken: map[string][]string{}}
	if err := os.MkdirAll(w.remote, 0o755); err != nil {
		t.Fatal(err)
	}
	w.git("init", "-q", "-b", "main")
	w.git("config", "receive.denyCurrentBranch", "updateInstead") // main is checked out, and the job may push there
	// While .git/refuse is there, the next push fails, and takes it away. If that names
	// a commit, someone else has just pushed it to the main branch.
	const hook = `#!/bin/sh
if [ -e refuse ]; then
	at=$(cat refuse)
	rm refuse
	unset GIT_DIR GIT_QUARANTINE_PATH GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
	if [ -n "$at" ]; then git -C .. reset -q --hard "$at" >&2; fi
	echo no >&2
	exit 1
fi
`
	if err := os.WriteFile(filepath.Join(w.remote, ".git", "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	w.hub = &githubtest.Hub{Name: "acme/app", Token: "secret", Git: w.git, Fails: w.fails, Now: func() time.Time { return w.now }}
	srv := httptest.NewServer(w.hub)
	t.Cleanup(srv.Close)
	w.onMain("start", map[string]string{"a.txt": start, "b.txt": start, "c.txt": start, "tests/TestMain": "a.txt one\n"})

	clone := filepath.Join(t.TempDir(), "clone")
	if out, err := exec.Command("git", "clone", "-q", w.remote, clone).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	w.desk = desk.Changes{Problem: "roadmap", Title: "The roadmap", Repository: "https://github.com/acme/app", Branch: "beta"}
	w.job = Job{Problem: "roadmap", Changes: func(context.Context) (desk.Changes, error) { return w.desk, nil },
		Repository: "acme/app", Dir: clone, Remote: "origin", Main: "main", CI: "ci.yml", Candidates: "candidate.yml", API: srv.URL, Token: "secret",
		Page: "https://desk.example/release/?problem=roadmap", Every: 6 * time.Hour, Now: func() time.Time { return w.now },
		Say: func(line string) { w.said = append(w.said, line) }, Seen: &Answers{}}
	return w
}

func (w *world) git(args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", w.remote, "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	date := w.now.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_COMMITTER_DATE="+date)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// heads are the newest commits of all branches.
func (w *world) heads() map[string]string {
	w.t.Helper()
	at := map[string]string{}
	for l := range strings.Lines(w.git("for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads/")) {
		name, id, _ := strings.Cut(strings.TrimSpace(l), " ")
		at[name] = id
	}
	return at
}

// head is a branch's newest commit, or "".
func (w *world) head(branch string) string {
	w.t.Helper()
	return w.heads()[branch]
}

// write commits files to whatever is checked out. An empty one goes.
func (w *world) write(message string, files map[string]string) string {
	w.t.Helper()
	for name, body := range files {
		p := filepath.Join(w.remote, name)
		if body == "" {
			w.git("rm", "-q", name)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			w.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			w.t.Fatal(err)
		}
		w.git("add", name)
	}
	w.git("commit", "-q", "--allow-empty", "-m", message)
	return w.git("rev-parse", "HEAD")
}

// onMain commits files to the main branch, and the CI passes or fails there at once.
func (w *world) onMain(message string, files map[string]string) string {
	w.t.Helper()
	id := w.write(message, files)
	w.hub.Test("push", "main", id)
	w.hub.Finish()
	return id
}

// passes has an agent open a pull request that changes these files of the branch, or
// of the main one before there is one, and the checker pass it. It returns its number.
func (w *world) passes(task string, files map[string]string) int {
	w.t.Helper()
	on := w.head("beta")
	if on == "" {
		on = w.head("main")
	}
	w.n++
	return w.passesOn(w.n+100, task, on, files)
}

func (w *world) passesOn(n int, task, on string, files map[string]string) int {
	w.t.Helper()
	w.git("checkout", "-q", "--detach", on)
	head := w.write("Work on "+task, files)
	w.git("checkout", "-q", "main")
	w.git("update-ref", fmt.Sprintf("refs/pull/%d/head", n), head)
	p := w.hub.Open(n, "work-"+task, head, "Work on "+task)
	w.hub.Finish()
	w.now = w.now.Add(time.Minute)
	w.desk.Changes = append(w.desk.Changes, desk.Change{Task: task, Title: "Make " + task + " right", Objective: "People see " + task + " as it is.",
		Handin: fmt.Sprintf("%s-%d", task, n), Pull: p.HTMLURL, Base: on, Head: head, PassedAt: w.now, By: desk.Maker{Holder: "alice", Seat: "session"}})
	return n
}

// last is the CI's newest run, and untested takes it back, as if nobody had asked for it.
func (w *world) last() *githubtest.Run { return w.hub.Runs[len(w.hub.Runs)-1] }
func (w *world) untested()             { w.hub.Runs = w.hub.Runs[:len(w.hub.Runs)-1] }

// drop takes a task's change off the desk's list, as when a person turns it down.
func (w *world) drop(task string) {
	w.desk.Changes = slices.DeleteFunc(slices.Clone(w.desk.Changes), func(c desk.Change) bool { return c.Task == task })
}

// check does the checker's part: what the branch left out goes back to its agent, and
// what the main branch has is released.
func (w *world) check() {
	w.t.Helper()
	at := w.heads()
	if at["beta"] != "" {
		if s, err := beta.Parse(w.git("log", "-1", "--format=%B", at["beta"])); err == nil {
			for _, o := range s.Out {
				if i := slices.IndexFunc(w.desk.Changes, func(c desk.Change) bool { return c.Handin == o.Handin }); i >= 0 {
					w.desk.Changes = slices.Delete(slices.Clone(w.desk.Changes), i, i+1)
					w.left = append(w.left, fmt.Sprintf("%s: %s %v", o.Task, o.Why, o.Broke))
				}
			}
		}
	}
	if w.desk.Last != nil && w.desk.Last.Commit == at["main"] {
		return
	}
	var out []string
	back := map[string]bool{} // commits that a later one took back
	for c := range strings.SplitSeq(w.git("log", "--format=%x01%H%n%B", at["main"]), "\x01") {
		id, message, _ := strings.Cut(c, "\n")
		if m := reverts.FindStringSubmatch(message); m != nil { // with all that a merge brought
			for _, x := range strings.Fields(w.git("rev-list", m[1], "^"+m[1]+"^1")) {
				back[x] = true
			}
		}
		for _, h := range beta.Taken(message) {
			if i := slices.IndexFunc(w.desk.Changes, func(c desk.Change) bool { return c.Handin == h }); i >= 0 && !back[id] {
				out = append(out, w.desk.Changes[i].Task)
				w.drop(w.desk.Changes[i].Task)
			}
		}
	}
	if len(out) > 0 {
		w.desk.Last = &desk.LastRelease{Commit: at["main"], At: w.now, Tasks: out}
	}
}

var reverts = regexp.MustCompile(`This reverts commit ([0-9a-f]+)`)

// refusePush has the job's next push fail.
func (w *world) refusePush() { w.beatPush("") }

// beatPush has it fail because someone has just pushed this commit to the main branch.
func (w *world) beatPush(commit string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(w.remote, ".git", "refuse"), []byte(commit), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// run is one run of the job. Whatever that puts on the branch, or calls ready for a
// release, passes its tests.
func (w *world) run() error {
	w.t.Helper()
	w.said = nil
	w.now = w.now.Add(time.Minute)
	was, calls := w.heads(), len(w.hub.Calls)-w.hub.Same
	var err error
	w.again, err = w.job.Run(context.Background())
	calls = len(w.hub.Calls) - w.hub.Same - calls
	if w.again != 0 && w.again != max(30*time.Second, time.Duration(calls)*12*time.Second) {
		w.t.Fatalf("it called GitHub %d times for something new, and wants to run again in %s; its error is %v", calls, w.again, err)
	}
	if waits := slices.ContainsFunc(w.said, comesBack.MatchString); w.job.Dry && w.again != 0 || !w.job.Dry && waits && w.again == 0 {
		w.t.Fatalf("a run that is dry: %v wants to run again in %s, and said:\n%s", w.job.Dry, w.again, strings.Join(w.said, "\n"))
	}
	now := w.heads()
	if at := now["main"]; at != was["main"] {
		w.hub.Test("push", "main", at)
		if f := w.fails(at); !w.job.Releases || len(f) > 0 && len(w.fails(was["main"])) == 0 {
			w.t.Fatalf("it put on main what fails %v, and said:\n%s", f, strings.Join(w.said, "\n"))
		}
	}
	if at := now["beta"]; at != was["beta"] && len(w.onBeta().Changes) > 0 {
		if f := w.fails(at); len(f) > 0 {
			w.t.Fatalf("it put on beta what fails %v, and said:\n%s", f, strings.Join(w.said, "\n"))
		}
	}
	if p := w.request(); err == nil && p != nil && !strings.HasPrefix(p.Title, "Not ready: ") && now["beta-release"] != "" {
		if f := w.fails(now["beta-release"]); len(f) > 0 {
			w.t.Fatalf("it calls a release ready that fails %v, and said:\n%s", f, strings.Join(w.said, "\n"))
		}
	}
	return err
}

// comesBack finds a line that leaves something to the next run, such as what the CI is at
// that the job started. Nothing but the job itself comes back to that.
var comesBack = regexp.MustCompile(`^The CI (is|starts) testing | tries (again|once more)|The next run goes on from there\.$`)

func (w *world) runs() {
	w.t.Helper()
	if err := w.run(); err != nil {
		w.t.Fatalf("the job: %v\nit said:\n%s", err, strings.Join(w.said, "\n"))
	}
}

// settle lets the CI, the checker and the job run until nothing moves any more, and
// returns how many tests the CI ran on the way. A run of the job that says nothing of
// the next one has nothing left to do until something happens that wakes one.
func (w *world) settle() int {
	w.t.Helper()
	return w.settles(func(err error) {
		w.t.Fatalf("the job: %v\nit said:\n%s", err, strings.Join(w.said, "\n"))
	})
}

// settlesWith is settle where each run of the job ends with an error.
func (w *world) settlesWith(want string) {
	w.t.Helper()
	was := ""
	for range 20 {
		w.hub.Finish()
		w.check()
		if err := w.run(); err == nil || err.Error() != want {
			w.t.Fatalf("the job: %v\nwant %s", err, want)
		}
		now := w.state()
		if now == was && !w.hub.Busy() {
			return
		}
		was = now
	}
	w.t.Fatal("it never settles")
}

// settles is settle, where failed gets the job's errors.
func (w *world) settles(failed func(error)) int {
	w.t.Helper()
	ran, was, asleep := len(w.hub.Runs), "", false
	for range 80 {
		// GitHub wakes a workflow when a run is through that a person's push started.
		woken := !asleep || slices.ContainsFunc(w.hub.Runs, func(r *githubtest.Run) bool {
			return r.Status != "completed" && r.Event != "workflow_dispatch" && r.RunAttempt == 1
		})
		w.hub.Finish()
		listed := len(w.desk.Changes)
		w.check()
		woken = woken || len(w.desk.Changes) != listed
		before := w.state()
		err := w.run()
		if err != nil {
			failed(err)
		}
		now := w.state()
		if !woken && now != before {
			w.t.Fatalf("the last run left something to do, and nothing wakes the next one. That said:\n%s", strings.Join(w.said, "\n"))
		}
		if err == nil && now == was && !w.hub.Busy() {
			if w.again != 0 {
				w.t.Fatalf("there is nothing left to do, and it wants to run again in %s. It said:\n%s", w.again, strings.Join(w.said, "\n"))
			}
			return len(w.hub.Runs) - ran
		}
		was, asleep = now, err == nil && w.again == 0
	}
	w.t.Fatalf("it never settles. The job said last:\n%s", strings.Join(w.said, "\n"))
	return 0
}

func (w *world) state() string {
	b, err := json.Marshal([]any{w.heads(), w.hub.Pulls, w.hub.Runs, w.desk.Changes})
	if err != nil {
		w.t.Fatal(err)
	}
	return string(b)
}

// fails are the tests that fail on a commit: files under tests/ name others, and what
// each has to have.
func (w *world) fails(commit string) []string {
	w.t.Helper()
	if out, ok := w.broken[commit]; ok {
		return out
	}
	files := map[string]string{}
	archive := tar.NewReader(strings.NewReader(w.git("archive", "--format=tar", commit)))
	for {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		var body []byte
		if err == nil {
			body, err = io.ReadAll(archive)
		}
		if err != nil {
			w.t.Fatal(err)
		}
		files[h.Name] = string(body)
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if test, ok := strings.CutPrefix(name, "tests/"); ok && test != "" {
			for l := range strings.Lines(files[name]) {
				if file, want, _ := strings.Cut(strings.TrimSpace(l), " "); !strings.Contains(files[file], want) {
					out = append(out, test)
					break
				}
			}
		}
	}
	w.broken[commit] = out
	return out
}

// onBeta is what the branch says is on it.
func (w *world) onBeta() beta.State {
	w.t.Helper()
	s, err := beta.Parse(w.git("log", "-1", "--format=%B", "beta"))
	if err != nil {
		w.t.Fatalf("beta says %v", err)
	}
	return s
}

// has fails the test unless the branch has the changes for these tasks, on the main
// branch's newest commit unless into names another, and all tests pass there.
func (w *world) has(tasks, into string) beta.State {
	w.t.Helper()
	s, main := w.onBeta(), cmp.Or(into, w.head("main"))
	var got []string
	for _, c := range s.Changes {
		got = append(got, c.Task)
	}
	if got := strings.Join(got, " "); got != tasks || s.Into != main || s.Problem != "roadmap" {
		w.t.Fatalf("beta has %q on %.12s, want %q on %.12s\nthe job said:\n%s", got, s.Into, tasks, main, strings.Join(w.said, "\n"))
	}
	if f := w.fails(w.head("beta")); len(f) > 0 {
		w.t.Fatalf("on beta %v fail", f)
	}
	// One commit for each change, between the one that starts the branch and the one
	// that says what is on it.
	if n, want := w.git("rev-list", "--first-parent", "--count", "beta", "^"+s.Into), len(s.Changes)+2; atoi(n) < want {
		w.t.Fatalf("beta has %s commits of its own, want %d or more", n, want)
	}
	return s
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// request is the open release request, or nil.
func (w *world) request() *githubtest.Pull {
	for _, p := range w.hub.Pulls {
		if p.Head.Ref == "beta-release" && p.State == "open" {
			return p
		}
	}
	return nil
}

// offers fails the test unless the release request brings the changes of these tasks,
// and is ready, or a draft.
func (w *world) offers(tasks string, ready bool) *githubtest.Pull {
	w.t.Helper()
	p := w.request()
	if p == nil {
		w.t.Fatalf("there is no release request\nthe job said:\n%s", strings.Join(w.said, "\n"))
	}
	var got []string
	for _, id := range beta.Taken(w.git("log", "--reverse", "--format=%B", "main..beta-release")) {
		got = append(got, taskOf(id))
	}
	if got := strings.Join(got, " "); got != tasks || p.Draft == ready {
		w.t.Fatalf("the release request brings %q, ready: %v; want %q, ready: %v\n%s\nthe job said:\n%s", got, !p.Draft, tasks, ready, p.Body, strings.Join(w.said, "\n"))
	}
	if strings.HasPrefix(p.Title, "Not ready: ") == ready {
		w.t.Fatalf("the release request is called %q, ready: %v", p.Title, ready)
	}
	if f := w.fails("beta-release"); ready && len(f) > 0 {
		w.t.Fatalf("in the release %v fail", f)
	}
	return p
}
