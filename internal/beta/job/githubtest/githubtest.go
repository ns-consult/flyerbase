// Package githubtest is a stand-in for GitHub in tests: a repository with pull
// requests and a CI that passes or fails each commit, and the calls of GitHub's API
// that the job for a problem's branch makes.
package githubtest

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Stopped is how a run ends that someone stopped.
const Stopped = "cancelled" //nolint:misspell // it is how GitHub spells it

// Hub is GitHub for one repository, and serves its API.
type Hub struct {
	// Name is the repository, owner/name, and Token is what the API asks for.
	Name, Token string
	// Git runs git in the repository. It fails the test when git fails.
	Git func(args ...string) string
	// Fails are the Go tests that fail on a commit.
	Fails func(commit string) []string
	// Now is the clock.
	Now func() time.Time

	// Runs are those of the workflows, oldest first. ci.yml runs on pushes to the main
	// branch and on pull requests, and so that a job can start it, as candidate.yml does.
	Runs []*Run
	// Pulls are the pull requests by their numbers, and Comments what was written
	// on them over the API.
	Pulls    map[int]*Pull
	Comments map[int][]string
	// Calls are the methods and paths of the API's calls, and Same is how many of them it
	// answered with nothing new.
	Calls []string
	Same  int

	// Flakes is how many of the CI's next runs fail for nothing, and Cut how many
	// are stopped. Blind has those of a push pass whatever fails.
	Flakes, Cut int
	Blind       bool
	// Late is how many of the next lists of runs don't have the newest one yet.
	Late int
	// May is what people may do to the repository, by their names, such as "read", or ""
	// for a name that nobody has. Whoever isn't here may write to it.
	May map[string]string
	// Refuse answers a call in the hub's place, unless it returns 0.
	Refuse func(r *http.Request) (status int, says string)
}

// Run is one run of a workflow.
type Run struct {
	// Workflow is its file, such as ci.yml.
	Workflow   string    `json:"-"`
	ID         int64     `json:"id"`
	HeadSHA    string    `json:"head_sha"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	RunAttempt int       `json:"run_attempt"`
	HTMLURL    string    `json:"html_url"`
	CreatedAt  time.Time `json:"created_at"`

	broke []string
}

// Pull is a pull request.
type Pull struct {
	Number   int        `json:"number"`
	NodeID   string     `json:"node_id"`
	HTMLURL  string     `json:"html_url"`
	State    string     `json:"state"`
	MergedAt *time.Time `json:"merged_at"`
	Draft    bool       `json:"draft"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	User     User       `json:"user"`
	Head     Head       `json:"head"`
}

// User is who opened a pull request.
type User struct {
	Login string `json:"login"`
	ID    int64  `json:"id"`
}

// Head is what a pull request brings: a commit, on a branch.
type Head struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

func (h *Hub) url(path string, args ...any) string {
	return "https://github.com/" + h.Name + fmt.Sprintf(path, args...)
}

// Open adds a pull request by alice from a branch into the main one, and the CI
// starts on it.
func (h *Hub) Open(n int, branch, commit, title string) *Pull {
	p := h.open(n, branch, commit, title)
	p.User = User{"alice", 7}
	h.Test("pull_request", branch, commit)
	return p
}

func (h *Hub) open(n int, branch, commit, title string) *Pull {
	if h.Pulls == nil {
		h.Pulls = map[int]*Pull{}
	}
	p := &Pull{Number: n, NodeID: fmt.Sprintf("node-%d", n), HTMLURL: h.url("/pull/%d", n), State: "open", Title: title, Head: Head{branch, commit}}
	h.Pulls[n] = p
	return p
}

// Merged says that a person merged a pull request, whose changes the main branch has
// by now. The CI starts on that.
func (h *Hub) Merged(p *Pull) {
	at := h.Now()
	p.State, p.MergedAt = "closed", &at
	h.Test("push", "main", h.Git("rev-parse", "main"))
}

// Busy says whether the CI is on something.
func (h *Hub) Busy() bool {
	return slices.ContainsFunc(h.Runs, func(r *Run) bool { return r.Status != "completed" })
}

// Test has the CI start on a branch's commit.
func (h *Hub) Test(event, branch, commit string) { h.start("ci.yml", event, branch, commit) }

func (h *Hub) start(workflow, event, branch, commit string) {
	id := int64(len(h.Runs) + 1)
	h.Runs = append(h.Runs, &Run{Workflow: workflow, ID: id, HeadBranch: branch, HeadSHA: commit, Event: event, Status: "queued", RunAttempt: 1,
		HTMLURL: h.url("/actions/runs/%d", id), CreatedAt: h.Now()})
}

// Finish has the CI get done with all that it is on.
func (h *Hub) Finish() {
	for _, r := range h.Runs {
		if r.Status == "completed" {
			continue
		}
		r.Status, r.Conclusion, r.broke = "completed", "success", h.Fails(r.HeadSHA)
		if h.Flakes > 0 && r.RunAttempt == 1 && !slices.ContainsFunc(h.Runs, func(o *Run) bool { return o.HeadSHA == r.HeadSHA && o.Conclusion == "failure" }) {
			h.Flakes--
			r.broke = append(slices.Clone(r.broke), "TestNetwork")
		}
		if h.Blind && r.Event == "push" {
			r.broke = nil
		}
		if len(r.broke) > 0 {
			r.Conclusion = "failure"
		}
		if h.Cut > 0 {
			h.Cut--
			r.Conclusion = Stopped
		}
	}
}

// path takes a call apart that is about one thing: a run of the CI or one of its
// jobs, or a pull request.
var path = regexp.MustCompile(`^/(?:actions/)?(runs|jobs|pulls|issues)/(\d+)(/\S+)?$`)

// workflow is a call that is about one of the two workflows.
var workflow = regexp.MustCompile(`^/actions/workflows/(ci\.yml|candidate\.yml)(/\S+)$`)

// permission is the call that asks what someone may do to the repository.
var permission = regexp.MustCompile(`^/collaborators/([^/]+)/permission$`)

// ServeHTTP answers a call of GitHub's API.
func (h *Hub) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	answer := func(status int, v any) {
		var body []byte
		if s, ok := v.(string); ok {
			body = []byte(s)
		} else if v != nil {
			body, _ = json.Marshal(v)
		}
		if tag := fmt.Sprintf(`W/"%x"`, sha256.Sum256(body)); status == http.StatusOK && r.Method == http.MethodGet {
			if rw.Header().Set("ETag", tag); r.Header.Get("If-None-Match") == tag {
				h.Same++
				status, body = http.StatusNotModified, nil
			}
		}
		rw.WriteHeader(status)
		_, _ = rw.Write(body)
	}
	no := func(status int, says string) { answer(status, map[string]string{"message": says}) }
	if r.Header.Get("Authorization") != "Bearer "+h.Token {
		no(http.StatusUnauthorized, "Bad credentials")
		return
	}
	about, _ := strings.CutPrefix(r.URL.Path, "/repos/"+h.Name)
	h.Calls = append(h.Calls, r.Method+" "+about)
	if h.Refuse != nil {
		if status, says := h.Refuse(r); status != 0 {
			no(status, says)
			return
		}
	}
	var in map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	text := func(key, was string) string {
		if s, ok := in[key].(string); ok {
			return s
		}
		return was
	}
	q, id := r.URL.Query(), 0
	if m := path.FindStringSubmatch(about); m != nil {
		id, _ = strconv.Atoi(m[2])
		about = m[1] + "/N" + m[3]
	}
	file := ""
	if m := workflow.FindStringSubmatch(about); m != nil {
		file, about = m[1], "/actions/workflows/FILE"+m[2]
	}
	who := ""
	if m := permission.FindStringSubmatch(about); m != nil {
		who, about = m[1], "/collaborators/WHO/permission"
	}
	switch r.Method + " " + about {
	case "GET /actions/workflows/FILE/runs":
		fits := func(key, is string) bool { return q.Get(key) == "" || q.Get(key) == is }
		out, runs := []*Run{}, h.Runs
		if h.Late > 0 && len(runs) > 0 {
			h.Late--
			runs = runs[:len(runs)-1]
		}
		for _, r := range slices.Backward(runs) {
			if r.Workflow == file && fits("branch", r.HeadBranch) && fits("head_sha", r.HeadSHA) && fits("status", r.Conclusion) && fits("event", r.Event) {
				out = append(out, r)
			}
		}
		answer(http.StatusOK, map[string]any{"total_count": len(out), "workflow_runs": out})
	case "POST /actions/workflows/FILE/dispatches":
		branch := text("ref", "")
		h.start(file, "workflow_dispatch", branch, h.Git("rev-parse", "refs/heads/"+branch))
		answer(http.StatusNoContent, nil)
	case "POST runs/N/rerun-failed-jobs":
		x := h.Runs[id-1]
		if x.Status != "completed" || x.Conclusion != "failure" {
			no(http.StatusForbidden, "This workflow run can't be retried")
			return
		}
		x.Status, x.Conclusion, x.RunAttempt = "queued", "", x.RunAttempt+1
		answer(http.StatusCreated, nil)
	case "POST runs/N/cancel":
		x := h.Runs[id-1]
		if x.Status == "completed" {
			no(http.StatusConflict, "Cannot cancel a workflow run that is completed.")
			return
		}
		x.Status, x.Conclusion = "completed", Stopped
		answer(http.StatusAccepted, nil)
	case "GET runs/N/jobs":
		conclusion := "success"
		if len(h.Runs[id-1].broke) > 0 {
			conclusion = "failure"
		}
		answer(http.StatusOK, map[string]any{"jobs": []map[string]any{{"id": id, "name": "Go tests", "conclusion": conclusion},
			{"id": id + 1000, "name": "Docs", "conclusion": "success"}}})
	case "GET jobs/N/logs":
		log := "2026-12-24T17:00:00.1234567Z === RUN   TestMain\n"
		for _, t := range h.Runs[id-1].broke {
			log += "2026-12-24T17:00:00.1234567Z --- FAIL: " + t + " (0.01s)\n2026-12-24T17:00:00.1234567Z     --- FAIL: " + t + "/part (0.00s)\n"
		}
		answer(http.StatusOK, log)
	case "GET /collaborators/WHO/permission":
		may, ok := h.May[who]
		switch {
		case !ok:
			may = "write"
		case may == "":
			no(http.StatusNotFound, who+" is not a user")
			return
		}
		answer(http.StatusOK, map[string]any{"permission": may, "user": User{Login: who}})
	case "GET pulls/N":
		answer(http.StatusOK, h.Pulls[id])
	case "GET /pulls":
		owner, _, _ := strings.Cut(h.Name, "/")
		out := []*Pull{}
		for _, p := range h.Pulls {
			if (q.Get("head") == "" || q.Get("head") == owner+":"+p.Head.Ref && q.Get("base") == "main") && q.Get("state") == p.State {
				out = append(out, p)
			}
		}
		slices.SortFunc(out, func(x, y *Pull) int { return y.Number - x.Number })
		page, _ := strconv.Atoi(cmp.Or(q.Get("page"), "1"))
		most, _ := strconv.Atoi(cmp.Or(q.Get("per_page"), "30"))
		out = out[min((page-1)*most, len(out)):]
		answer(http.StatusOK, out[:min(most, len(out))])
	case "POST /pulls":
		from := text("head", "")
		if h.Git("rev-list", "--count", text("base", "")+".."+from) == "0" {
			no(http.StatusUnprocessableEntity, "Validation Failed")
			return
		}
		n := 900
		for h.Pulls[n] != nil {
			n++
		}
		p := h.open(n, from, h.Git("rev-parse", from), text("title", ""))
		p.Body, p.User = text("body", ""), User{"github-actions[bot]", 41898282}
		p.Draft, _ = in["draft"].(bool)
		answer(http.StatusCreated, p)
	case "PATCH pulls/N":
		p := h.Pulls[id]
		p.Title, p.Body, p.State = text("title", p.Title), text("body", p.Body), text("state", p.State)
		answer(http.StatusOK, p)
	case "POST issues/N/comments":
		if h.Comments == nil {
			h.Comments = map[int][]string{}
		}
		h.Comments[id] = append(h.Comments[id], text("body", ""))
		answer(http.StatusCreated, map[string]any{})
	case "POST /graphql":
		about, _ := in["variables"].(map[string]any)
		for _, p := range h.Pulls {
			if p.NodeID == about["id"] {
				p.Draft = strings.Contains(text("query", ""), "convertPullRequestToDraft")
			}
		}
		answer(http.StatusOK, map[string]any{"data": map[string]any{}})
	default:
		no(http.StatusNotFound, "Not Found: "+r.Method+" "+about)
	}
}

// No refuses the calls whose paths end like this.
func No(method, path string, status int) func(*http.Request) (int, string) {
	return func(r *http.Request) (int, string) {
		if r.Method == method && strings.HasSuffix(r.URL.Path, path) {
			return status, "no"
		}
		return 0, ""
	}
}
