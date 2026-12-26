package deskcli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// jobStep is the script of a step in one of this repository's workflows.
func jobStep(t *testing.T, workflow, job, step string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", workflow))
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		Jobs map[string]struct {
			Steps []struct{ Name, Run string }
		}
	}
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	for _, s := range w.Jobs[job].Steps {
		if s.Name == step {
			return s.Run
		}
	}
	t.Fatalf("the job %s of %s has no step %q", job, workflow, step)
	return ""
}

// sayJob runs the script of problems-say.yml as GitHub does.
type sayJob struct {
	p      *realDesk
	script string
	tokens *httptest.Server // where a job gets its token from GitHub
	asks   string           // what the job shows for it
	fails  bool             // whether the program does
}

func (p *realDesk) sayJob() *sayJob {
	j := &sayJob{p: p, script: jobStep(p.t, "problems-say.yml", "say", "Say it"), asks: "bearer the job's"}
	token, err := os.ReadFile(p.ciToken(ciMain))
	if err != nil {
		p.t.Fatal(err)
	}
	j.tokens = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "bearer the job's" || r.URL.Query().Get("audience") != "flyerbase-auth" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"value": string(token)})
	}))
	p.t.Cleanup(j.tokens.Close)
	return j
}

// runs has the job say what somebody typed. The program is a stand-in, which keeps
// what it is called with, for the real one: this returns those arguments and what came
// on standard input, or how the step failed.
func (j *sayJob) runs(inputs map[string]string) (args []string, stdin string, err error) {
	t := j.p.t
	t.Helper()
	tmp := t.TempDir()
	event, err := json.Marshal(map[string]any{"inputs": inputs})
	if err != nil {
		t.Fatal(err)
	}
	ends := "exit 0"
	if j.fails {
		ends = "exit 3"
	}
	for name, body := range map[string]string{
		"event.json": string(event),
		"flyerbase":  "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$0.args\"\ncat > \"$0.stdin\"\necho It is on the board.\n" + ends + "\n",
	} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", j.script)
	cmd.Dir = tmp
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RUNNER_TEMP=" + tmp, "GITHUB_EVENT_PATH=" + filepath.Join(tmp, "event.json"),
		"GITHUB_STEP_SUMMARY=" + filepath.Join(tmp, "summary.md"), "ACTIONS_ID_TOKEN_REQUEST_TOKEN=" + strings.TrimPrefix(j.asks, "bearer "),
		"ACTIONS_ID_TOKEN_REQUEST_URL=" + j.tokens.URL + "/token?api-version=2.0", "AUTH=" + j.p.auth.URL, "DESK=" + j.p.desk.URL}
	log, err := cmd.CombinedOutput()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(tmp, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(b)
	}
	args = strings.Split(strings.TrimSuffix(read("flyerbase.args"), "\x00"), "\x00")
	if err != nil {
		return args, "", err
	}
	if string(log) != "It is on the board.\n" || read("summary.md") != string(log) {
		t.Errorf("the step's log is %q and its summary %q", log, read("summary.md"))
	}
	// Nothing that somebody typed made a file, or anything else.
	files, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 5 {
		t.Errorf("the step leaves %d files", len(files))
	}
	return args, read("flyerbase.stdin"), nil
}

// says has the job say what somebody typed on the real desk.
func (j *sayJob) says(inputs map[string]string) string {
	t := j.p.t
	t.Helper()
	args, stdin, err := j.runs(inputs)
	if err != nil || len(args) < 2 || args[0] != "desk" {
		t.Fatalf("the job calls the program with %q: %v", args, err)
	}
	out, log, err := j.p.runIn(stdin, args[1:]...)
	if err != nil {
		t.Fatalf("%q: %v\n%s", args, err, log)
	}
	return out
}

// Whoever may start the repository's workflows answers an agent from there, and asks it
// something, with no sign-in on the desk.
func TestSayFromTheRepository(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"bash", "curl", "jq"} { // GitHub's machines have them
		if _, err := exec.LookPath(name); err != nil && os.Getenv("FLYERBASE_TEST_NO_SKIP") == "" {
			t.Skip(err)
		}
	}
	p := newRealDesk(t)
	p.repository("  lockAfterAttacks: 2\n")
	p.commit("An app")
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	p.must("add", "-problem", "app", "-task", "doubles", "-title", "Double doubles", "-wants", "Double gives back twice what it gets.", "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	claude := p.signIn("claude-code", "claude-opus-5")
	p.must("work", "-problem", "app", "-config", claude)
	beats := func() string {
		t.Helper()
		_, log, err := p.run("heartbeat", "-task", "doubles", "-config", claude)
		if err != nil {
			t.Fatal(err)
		}
		return log
	}
	from := "from the problem's house agent planner, at " + p.clock().UTC().Format(time.RFC3339) + ", about task doubles"
	j := p.sayJob()

	p.must("say", "-problem", "app", "-task", "doubles", "-text", "Of negative numbers too?", "-question", "-config", claude)
	id := p.wants(desk.StateNoLock, desk.NeedsReply).Attention[0].Note
	const answer = "Of \"every\" int, $(touch a) `touch b` ${HOME} 'c';\n-question\nand *."
	if out := j.says(map[string]string{"problem": "app", "text": answer, "answers": id, "question": "false"}); !strings.HasPrefix(out, "Answered question "+id+", as note app-") {
		t.Errorf("it says %q", out)
	}
	if log := beats(); !strings.Contains(log, from+". You asked:\n    Of negative numbers too?\nThe answer:\n    "+strings.ReplaceAll(answer, "\n", "\n    ")+"\n") {
		t.Fatalf("the agent's next heartbeat brings %q", log)
	}

	if out := j.says(map[string]string{"problem": "app", "text": "Which Go do you have?", "to": "claude-code", "task": "doubles", "question": "true"}); !strings.HasPrefix(out, "Asked on the board of problem app, as note app-") {
		t.Errorf("it says %q", out)
	}
	if log := beats(); !strings.Contains(log, from) || !strings.Contains(log, "Which Go do you have?") {
		t.Fatalf("its next one brings %q", log)
	}

	// The question is the job's own, so it can also close it.
	var st desk.Status
	if err := json.Unmarshal([]byte(p.must("tasks", "-problem", "app", "-json", "-guest", p.desk.URL)), &st); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(st.Notes, func(n desk.Note) bool { return n.Question && n.Answered.IsZero() })
	if i < 0 {
		t.Fatalf("no open question among %+v", st.Notes)
	}
	if out := j.says(map[string]string{"problem": "app", "closes": st.Notes[i].ID, "question": "false"}); out != "Closed question "+st.Notes[i].ID+".\n" {
		t.Errorf("it says %q", out)
	}

	// Whoever started it sees that it didn't work.
	j.fails = true
	if _, _, err := j.runs(map[string]string{"problem": "app", "text": "Hello."}); err == nil {
		t.Error("the step succeeds although the program fails")
	}
	j.asks = "bearer another's"
	if args, _, err := j.runs(map[string]string{"problem": "app", "text": "Hello."}); err == nil || args[0] != "" {
		t.Errorf("without a token, it calls the program with %q: %v", args, err)
	}
}
