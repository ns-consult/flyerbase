package deskcli

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/beta/job/githubtest"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// betaWorld is a desk that lists one change, which passed for task c1 of the problem
// kept, and the repository that it is for, with a clone of that.
type betaWorld struct {
	*deskWorld
	hub           *githubtest.Hub
	git           func(args ...string) string
	main          string // the main branch's commit
	clone         string
	summary       string // the file for -markdown
	sleepsThrough func() // what happens while the command sleeps
}

func newBetaWorld(t *testing.T) *betaWorld {
	t.Helper()
	w := newDeskWorld(t)
	remote, clone := filepath.Join(t.TempDir(), "app"), filepath.Join(t.TempDir(), "clone")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", remote, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(remote, 0o755); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "start")
	main := git("rev-parse", "main")
	git("checkout", "-q", "-b", "work")
	if err := os.WriteFile(filepath.Join(remote, "one.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "one.txt")
	git("commit", "-q", "-m", "one")
	git("update-ref", "refs/pull/7/head", "work")
	git("checkout", "-q", "main")
	git("clone", "-q", ".", clone)

	hub := &githubtest.Hub{Name: "acme/app", Token: "secret", Git: git, Fails: func(string) []string { return nil }, Now: w.clock}
	api := httptest.NewServer(hub)
	t.Cleanup(api.Close)
	hub.Test("push", "main", main)
	hub.Open(7, "work", git("rev-parse", "work"), "One")
	w.kept = desk.Changes{Problem: "kept", Repository: "https://github.com/acme/app", Branch: "beta", Changes: []desk.Change{
		{Task: "c1", Title: "One \x1b[2J", Handin: "c1-1", Pull: "https://github.com/acme/app/pull/7", Base: main, Head: git("rev-parse", "work"), PassedAt: w.clock()}}}
	w.env["GITHUB_API_URL"], w.env["GITHUB_REPOSITORY"], w.env["GITHUB_TOKEN"] = api.URL, "acme/app", "secret"
	return &betaWorld{deskWorld: w, hub: hub, git: git, main: main, clone: clone, summary: filepath.Join(t.TempDir(), "summary.md"), sleepsThrough: func() {}}
}

// beta runs the command once the CI is through with what it is on.
func (w *betaWorld) beta(args ...string) (string, error) {
	w.hub.Finish()
	_ = os.Remove(w.summary)
	out, _, err := w.cli("", func(d *deskCLI) error {
		d.sleep = func(ctx context.Context, pause time.Duration) error {
			w.advance(pause)
			w.sleepsThrough()
			return w.sleep(ctx, pause)
		}
		return d.beta(append([]string{"-problem", "kept", "-guest", w.desk.URL + "/", "-repo", w.clone, "-markdown", w.summary}, args...))
	})
	return out, err
}

const heading = "### Problem kept\n"

// tested are the branches that the command had tested, and by which workflows.
func (w *betaWorld) tested() string {
	var by []string
	for _, r := range w.hub.Runs {
		if r.Event == "workflow_dispatch" {
			by = append(by, r.HeadBranch+" "+r.Workflow)
		}
	}
	return strings.Join(by, ", ")
}

// sums is what the summary has for a run that said this.
func sums(said string) string {
	return heading + "- " + strings.ReplaceAll(strings.TrimSpace(said), "\n", "\n- ") + "\n"
}

// beta asks the desk what passed, puts it on the problem's branch once the CI passes on
// that, and offers it in a release request. It says what it did, and what it couldn't.
func TestProblemsBeta(t *testing.T) {
	w := newBetaWorld(t)
	hub, main, beta, summary := w.hub, w.main, w.beta, w.summary
	for _, run := range []struct{ want, args string }{
		{"This is a dry run: it says what it would do, and does none of it.\nbeta has no change yet, on " + main[:12] + " of main.\nThe CI starts testing beta with c1 on it.\n", "-dry-run"},
		{"beta has no change yet, on " + main[:12] + " of main.\nThe CI starts testing beta with c1 on it.\n", ""},
		{"beta has c1, on " + main[:12] + " of main.\nOpened the release request: https://github.com/acme/app/pull/900\n", ""},
		{"The release request is ready: https://github.com/acme/app/pull/900\n", ""},
	} {
		out, err := beta(strings.Fields(run.args)...)
		if err != nil || out != run.want {
			t.Fatalf("%v, it said\n%s\nwant\n%s", err, out, run.want)
		}
		if got, err := os.ReadFile(summary); err != nil || string(got) != sums(out) {
			t.Fatalf("%v, the summary is\n%s", err, got)
		}
	}
	if c := w.lastCall(); c.tool != desk.ToolChanges || c.who != "" || c.in != (desk.ProblemIn{Problem: "kept"}) {
		t.Errorf("it asked the desk %+v", c)
	}
	if body := hub.Pulls[900].Body; !strings.Contains(body, "("+w.desk.URL+"/release/?problem=kept)") {
		t.Errorf("the release request says\n%s", body)
	}
	if len(w.slept) > 0 {
		t.Errorf("it slept %v without -wait", w.slept)
	}
	if got := w.git("log", "--format=%s", "main..beta-release"); got != "One [2J (#7)" {
		t.Errorf("the release has %q", got)
	}
	if got := w.tested(); got != "beta-next ci.yml" {
		t.Errorf("it had %q", got)
	}

	// What went wrong is in the summary too, since nobody else says it there.
	hub.Refuse = githubtest.No(http.MethodGet, "/pulls/7", http.StatusBadGateway)
	const wrong = "the change for c1: GitHub: GET /repos/acme/app/pulls/7: status 502: no"
	if out, err := beta(); err == nil || err.Error() != wrong || out != "" {
		t.Errorf("%v, it said %q", err, out)
	}
	if got, err := os.ReadFile(summary); err != nil || string(got) != heading+"\n**It couldn't do everything:** "+wrong+"\n" {
		t.Errorf("%v, the summary is\n%s", err, got)
	}
	if out, err := beta("-guest", "ftp://desk"); err == nil || out != "" {
		t.Errorf("with a desk that isn't one: %v, %q", err, out)
	}
	hub.Refuse = nil
	if _, err := beta("-markdown", filepath.Join(w.clone, "none", "summary.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("with a summary that it can't write: %v", err)
	}

	// An agent of someone's can ask as well, but then nobody knows where the page is.
	w.login()
	for _, page := range []string{"", "https://desk.example/release/"} {
		out, _, err := w.cli("", func(d *deskCLI) error {
			return d.beta([]string{"-problem", "kept", "-config", w.config, "-repo", w.clone, "-page", page})
		})
		body := hub.Pulls[900].Body
		if c := w.lastCall(); err != nil || c.who != w.saved().Agent || strings.Contains(body, "/release/") != (page != "") || !strings.Contains(body, page) {
			t.Errorf("%v, it said %q\nand the release request\n%s", err, out, body)
		}
	}
	if _, err := beta("-page", "https://desk.example/changes/"); err != nil || !strings.Contains(hub.Pulls[900].Body, "(https://desk.example/changes/)") {
		t.Errorf("%v, the release request says\n%s", err, hub.Pulls[900].Body)
	}
	if _, err := beta("-guest", w.desk.URL+"/mcp"); err != nil || !strings.Contains(hub.Pulls[900].Body, "("+w.desk.URL+"/release/?problem=kept)") {
		t.Errorf("%v, the release request says\n%s", err, hub.Pulls[900].Body)
	}
}

// With -releases, what the problem's owner approved goes to the main branch, and nobody
// has to merge anything.
func TestProblemsBetaReleases(t *testing.T) {
	w := newBetaWorld(t)
	w.git("config", "receive.denyCurrentBranch", "updateInstead") // it has the main branch checked out
	w.kept.Changes[0].Approved = &desk.Approved{By: "olivia", At: w.clock()}
	for _, want := range []string{
		"beta has no change yet, on " + w.main[:12] + " of main.\nThe CI starts testing beta with c1 on it.\n",
		"beta has c1, on " + w.main[:12] + " of main.\nReleased c1: main has it since ",
	} {
		if out, err := w.beta("-releases", "-candidates", "candidate.yml"); err != nil || !strings.HasPrefix(out, want) {
			t.Fatalf("%v, it said\n%s\nwant\n%s", err, out, want)
		}
	}
	if got := w.git("log", "--first-parent", "--format=%s", "main"); got != "Release c1 from beta\nstart" {
		t.Errorf("main has %q", got)
	}
	if got := w.git("show", "main:one.txt"); got != "one" || w.hub.Pulls[900] != nil {
		t.Errorf("main has %q in one.txt, and there is a release request: %v", got, w.hub.Pulls[900] != nil)
	}
	if got := w.git("log", "-1", "--format=%B", "beta"); !strings.Contains(got, `"releases":true`) {
		t.Errorf("beta says\n%s", got)
	}
	if got := w.tested(); got != "beta-next candidate.yml" {
		t.Errorf("it had %q", got)
	}
}

// With -wait, one call goes all the way, and says each thing once.
func TestProblemsBetaWaits(t *testing.T) {
	w := newBetaWorld(t)
	at := 0
	w.sleepsThrough = func() {
		at++
		w.hub.Refuse = nil
		switch at {
		case 3:
			w.hub.Refuse = func(r *http.Request) (int, string) {
				if !strings.HasSuffix(r.URL.Path, "/pulls/7") {
					return 0, ""
				}
				return http.StatusBadGateway, "no \x1b[2J" // what clears a terminal
			}
		case 4:
			w.hub.Finish()
		}
	}
	const testing, asks = "The CI is testing beta with c1 on it: https://github.com/acme/app/actions/runs/3\n",
		"The CI starts testing beta with c1 on it.\n"
	out, err := w.beta("-wait", "1h")
	want := "beta has no change yet, on " + w.main[:12] + " of main.\n" + asks + testing +
		"It couldn't do everything: the change for c1 stays off for now: GitHub: GET /repos/acme/app/pulls/7: status 502: no \ufffd[2J\n" +
		"beta has c1, on " + w.main[:12] + " of main.\nOpened the release request: https://github.com/acme/app/pull/900\n" +
		"The release request is ready: https://github.com/acme/app/pull/900\n"
	if err != nil || out != want {
		t.Fatalf("%v, it said\n%s\nwant\n%s", err, out, want)
	}
	if got, err := os.ReadFile(w.summary); err != nil || string(got) != sums(out) {
		t.Errorf("%v, the summary is\n%s", err, got)
	}
	for _, d := range w.slept {
		if d < 30*time.Second || d > 5*time.Minute {
			t.Errorf("it slept %s", d)
		}
	}
	if w.hub.Same == 0 {
		t.Errorf("none of its %d calls asked only for what is new", len(w.hub.Calls))
	}
	if len(w.slept) != 5 { // three times while the CI is at it, once more, and to see that nothing is left
		t.Errorf("it slept %v", w.slept)
	}
}

func TestGoOn(t *testing.T) {
	broken, off := errors.New("the desk is away"), errors.New("off")
	type call struct {
		again time.Duration
		err   error
	}
	for name, tc := range map[string]struct {
		calls  []call // the last one goes on for good
		wait   time.Duration
		sleep  error
		err    error
		slept  []time.Duration
		hears  []string
		called int
	}{
		"nothing to wait for":       {calls: []call{{}}, wait: time.Hour, called: 1},
		"once":                      {calls: []call{{again: time.Minute}}, called: 1},
		"until it is through":       {calls: []call{{again: 2 * time.Minute}, {again: 3 * time.Minute}, {}}, wait: time.Hour, slept: []time.Duration{2 * time.Minute, 3 * time.Minute}, called: 3},
		"no longer than that":       {calls: []call{{again: 25 * time.Minute}}, wait: time.Hour, slept: []time.Duration{25 * time.Minute, 25 * time.Minute}, called: 3},
		"fails at once":             {calls: []call{{err: broken}, {}}, wait: time.Hour, err: broken, called: 1},
		"fails and says when":       {calls: []call{{time.Minute, broken}, {}}, wait: time.Hour, slept: []time.Duration{time.Minute}, hears: []string{"It couldn't do everything: the desk is away"}, called: 2},
		"fails while it waits":      {calls: []call{{again: 2 * time.Minute}, {err: broken}, {err: broken}, {}}, wait: time.Hour, slept: []time.Duration{2 * time.Minute, 2 * time.Minute, 2 * time.Minute}, hears: []string{"It couldn't do everything: the desk is away", "It couldn't do everything: the desk is away"}, called: 4},
		"fails and fails":           {calls: []call{{again: time.Minute}, {err: broken}}, wait: time.Hour, err: broken, slept: slices.Repeat([]time.Duration{time.Minute}, 11), hears: slices.Repeat([]string{"It couldn't do everything: the desk is away"}, 10), called: 12},
		"fails now and then":        {calls: append(slices.Repeat([]call{{again: time.Minute}, {err: broken}}, 11), call{}), wait: time.Hour, slept: slices.Repeat([]time.Duration{time.Minute}, 22), hears: slices.Repeat([]string{"It couldn't do everything: the desk is away"}, 11), called: 23},
		"called off":                {calls: []call{{again: time.Minute}}, wait: time.Hour, sleep: off, slept: []time.Duration{time.Minute}, called: 1},
		"called off after it fails": {calls: []call{{time.Minute, broken}}, wait: time.Hour, sleep: off, err: broken, slept: []time.Duration{time.Minute}, hears: []string{"It couldn't do everything: the desk is away"}, called: 1},
	} {
		now, called := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), 0
		var slept []time.Duration
		var hears []string
		d := &deskCLI{now: func() time.Time { return now }, sleep: func(_ context.Context, pause time.Duration) error {
			now, slept = now.Add(pause), append(slept, pause)
			return tc.sleep
		}}
		err := d.goOn(t.Context(), tc.wait, func(ctx context.Context) (time.Duration, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("%s: a call may take for ever", name)
			}
			c := tc.calls[min(called, len(tc.calls)-1)]
			called++
			return c.again, c.err
		}, func(line string) { hears = append(hears, line) })
		if !errors.Is(err, tc.err) || !slices.Equal(slept, tc.slept) || !slices.Equal(hears, tc.hears) || called != tc.called {
			t.Errorf("%s: %v after %d calls and %v, hears %q\nwant %v after %d calls and %v, %q", name, err, called, slept, hears, tc.err, tc.called, tc.slept, tc.hears)
		}
	}
}

func TestProblemsBetaUsage(t *testing.T) {
	for _, c := range []struct {
		args, token, repository, want string
	}{
		{"", "secret", "acme/app", "-problem is required"},
		{"-problem p", "secret", "", "-repository is required, as owner/name, where $GITHUB_REPOSITORY doesn't say it"},
		{"-problem p -repository https://github.com/acme/app", "secret", "acme/app", "-repository is required, as owner/name, where $GITHUB_REPOSITORY doesn't say it"},
		{"-problem p", "", "acme/app", "$GITHUB_TOKEN is required, unless this is a -dry-run"},
		{"-problem p -every 0s", "secret", "acme/app", "-every has to be more than 0"},
		{"-problem p -newest -wait 1h", "secret", "acme/app", "-newest is for one step, so it goes without -wait"},
		{"-problem p -wait -1s", "secret", "acme/app", "-wait can't be less than 0"},
		{"-problem p now", "secret", "acme/app", `unexpected argument "now"`},
		{"-problem p -dry-run -config none.json", "", "acme/app", "the desk: "},
	} {
		w := &deskWorld{t: t, env: map[string]string{"GITHUB_TOKEN": c.token, "GITHUB_REPOSITORY": c.repository}}
		out, _, err := w.cli("", func(d *deskCLI) error { return d.beta(strings.Fields(c.args)) })
		if err == nil || !strings.HasPrefix(err.Error(), c.want) || out != "" && !strings.Contains(c.args, "-dry-run") {
			t.Errorf("%q: %v, want an error with %q\n%s", c.args, err, c.want, out)
		}
	}
}
