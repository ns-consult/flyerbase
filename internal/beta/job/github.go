package job

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// github is what the job needs of GitHub's API, for one repository.
type github struct {
	api, token string // https://api.github.com, and the job's token
	name       string // owner/name
	ci         string // the file of the workflow that tests the main branch and pull requests, such as ci.yml
	candidates string // and of the one that the job starts
	dry        bool   // changes nothing
	http       *http.Client
	calls      *int     // how many it has taken that count
	seen       *Answers // what it said before
}

// Answers are what GitHub said to a job, by what it was asked, for the job's next run to ask
// again only for what has changed since. GitHub doesn't count a call that it answers with
// "not modified". What two runs didn't ask for is gone.
type Answers struct{ now, before map[string]answer }

type answer struct {
	tag  string // GitHub's name for this very answer
	body []byte
}

// turn begins another run.
func (a *Answers) turn() {
	if a != nil {
		a.now, a.before = map[string]answer{}, a.now
	}
}

func (a *Answers) to(path string) answer {
	if a == nil {
		return answer{}
	}
	if x, ok := a.now[path]; ok {
		return x
	}
	return a.before[path]
}

func (a *Answers) keep(path string, x answer) {
	if a != nil && x.tag != "" {
		a.now[path] = x
	}
}

// apiError is an answer from GitHub that isn't what was asked for.
type apiError struct {
	call   string
	status int
	says   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub: %s: status %d: %s", e.call, e.status, e.says)
}

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.status == status
}

// call asks GitHub's API for a path, with in as the body unless that is nil, and
// reads the answer into out, or its text if that is a *string. A dry run leaves out
// alone if the call would change something.
func (g github) call(ctx context.Context, method, path string, in, out any) error {
	if g.dry && method != http.MethodGet {
		return nil
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(g.api, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	_, text := out.(*string) // a log, which another server has
	var was answer
	if method == http.MethodGet && !text {
		was = g.seen.to(path)
	}
	if was.tag != "" {
		req.Header.Set("If-None-Match", was.tag)
	}
	if g.calls != nil {
		*g.calls++
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusNotModified && was.tag != "":
		if g.calls != nil {
			*g.calls--
		}
		b = was.body
		g.seen.keep(path, was)
	case resp.StatusCode/100 == 2:
		if method == http.MethodGet && !text {
			g.seen.keep(path, answer{resp.Header.Get("ETag"), b})
		}
	default:
		var says struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &says)
		return &apiError{call: method + " " + path, status: resp.StatusCode, says: firstOf(says.Message, http.StatusText(resp.StatusCode))}
	}
	switch out := out.(type) {
	case nil:
		return nil
	case *string:
		*out = string(b)
		return nil
	default:
		return json.Unmarshal(b, out)
	}
}

func (g github) repo(path string) string { return "/repos/" + g.name + path }

// run is one run of the CI workflow.
type run struct {
	ID         int64     `json:"id"`
	Head       string    `json:"head_sha"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Attempt    int       `json:"run_attempt"`
	URL        string    `json:"html_url"`
	Created    time.Time `json:"created_at"`
}

// result is what the CI says of a commit.
type result int

const (
	// untold is no answer: nothing ran, or it was cut off.
	untold result = iota
	// again is one failure. It may be the machine's: it needs a second try.
	again
	red
	busy
	green
)

// of is what the CI's runs, newest first, say of a commit, and the run that says it.
// One that passed is enough, and one that isn't through yet may still pass.
func of(runs []run, commit string) (run, result) {
	var last [green + 1]run
	fails := 0
	for _, r := range runs {
		if r.Head != commit {
			continue
		}
		res := untold
		switch {
		case r.Status != "completed":
			res = busy
		case r.Conclusion == "success":
			res = green
		case r.failed():
			res = red
			fails += max(r.Attempt, 1)
		}
		if last[res].ID == 0 {
			last[res] = r
		}
	}
	for _, res := range []result{green, busy, red} {
		if last[res].ID != 0 {
			if res == red && fails < 2 {
				return last[red], again
			}
			return last[res], res
		}
	}
	return last[untold], untold
}

func (r run) failed() bool { return r.Conclusion == "failure" || r.Conclusion == "timed_out" }

// runs are the newest runs of a workflow that fit a query, newest first.
func (g github) runs(ctx context.Context, workflow string, query url.Values) ([]run, error) {
	query.Set("per_page", "100")
	var out struct {
		Runs []run `json:"workflow_runs"`
	}
	if err := g.call(ctx, http.MethodGet, g.repo("/actions/workflows/"+url.PathEscape(workflow)+"/runs?"+query.Encode()), nil, &out); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out.Runs, func(x, y run) int { return cmp.Or(y.Created.Compare(x.Created), cmp.Compare(y.ID, x.ID)) })
	return out.Runs, nil
}

// start has the CI test a branch's newest commit.
func (g github) start(ctx context.Context, branch string) error {
	return g.call(ctx, http.MethodPost, g.repo("/actions/workflows/"+url.PathEscape(g.candidates)+"/dispatches"), map[string]any{"ref": branch}, nil)
}

// retry runs the jobs of a run that failed once more.
func (g github) retry(ctx context.Context, r run) error {
	return g.call(ctx, http.MethodPost, g.repo(fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", r.ID)), nil, nil)
}

// cancel stops a run that nobody waits for any more. One that has just finished
// needs no stopping.
func (g github) cancel(ctx context.Context, r run) error {
	err := g.call(ctx, http.MethodPost, g.repo(fmt.Sprintf("/actions/runs/%d/cancel", r.ID)), nil, nil)
	if isStatus(err, http.StatusConflict) {
		return nil
	}
	return err
}

// failedTest is how `go test` names a test that failed. Agents write what a test
// prints, but nothing but an identifier gets through here.
var failedTest = regexp.MustCompile(`(?m)^\S*[ \t]*--- FAIL: (Test\w{0,100}) `)

// failed says what failed in a run: a job, with the Go tests that its log names, or
// else with its step.
func (g github) failed(ctx context.Context, r run) ([]string, error) {
	var out struct {
		Jobs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Conclusion string `json:"conclusion"`
			Steps      []struct {
				Name       string `json:"name"`
				Conclusion string `json:"conclusion"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	if err := g.call(ctx, http.MethodGet, g.repo(fmt.Sprintf("/actions/runs/%d/jobs?filter=latest&per_page=100", r.ID)), nil, &out); err != nil {
		return nil, err
	}
	var what []string
	for _, j := range out.Jobs {
		if j.Conclusion != "failure" && j.Conclusion != "timed_out" {
			continue
		}
		var log string
		if err := g.call(ctx, http.MethodGet, g.repo(fmt.Sprintf("/actions/jobs/%d/logs", j.ID)), nil, &log); err != nil && ctx.Err() != nil {
			return nil, err
		}
		n := len(what)
		for _, m := range failedTest.FindAllStringSubmatch(log, -1) {
			if t := j.Name + ": " + m[1]; !slices.Contains(what, t) {
				what = append(what, t)
			}
		}
		if len(what) > n {
			continue
		}
		step := ""
		for _, s := range j.Steps {
			if s.Conclusion == "failure" || s.Conclusion == "timed_out" {
				step = ": " + s.Name
				break
			}
		}
		what = append(what, j.Name+step)
	}
	if len(what) == 0 {
		what = []string{"the CI, at " + r.URL}
	}
	return what, nil
}

// pull is a pull request.
type pull struct {
	Number int    `json:"number"`
	NodeID string `json:"node_id"`
	URL    string `json:"html_url"`
	State  string `json:"state"` // open or closed
	Merged string `json:"merged_at"`
	Draft  bool   `json:"draft"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	User   struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	} `json:"user"`
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

// by is who opened it, as GitHub writes them in a commit without giving away an
// address. Someone who has left GitHub since has no name there.
func (p pull) by() person {
	if p.User.Login == "" {
		return bot
	}
	return person{p.User.Login, fmt.Sprintf("%d+%s@users.noreply.github.com", p.User.ID, p.User.Login)}
}

// writes says whether someone may push to the repository.
func (g github) writes(ctx context.Context, login string) (bool, error) {
	var out struct {
		Permission string `json:"permission"` // who maintains it has write here, and who sorts its issues read
	}
	err := g.call(ctx, http.MethodGet, g.repo("/collaborators/"+url.PathEscape(login)+"/permission"), nil, &out)
	if isStatus(err, http.StatusNotFound) { // an app, or someone who has left GitHub
		return false, nil
	}
	return out.Permission == "write" || out.Permission == "admin", err
}

func (g github) pull(ctx context.Context, n int) (pull, error) {
	var p pull
	err := g.call(ctx, http.MethodGet, g.repo(fmt.Sprintf("/pulls/%d", n)), nil, &p)
	return p, err
}

// pullsFrom are the pull requests from one of the repository's branches into
// another, in a state, newest first.
func (g github) pullsFrom(ctx context.Context, from, into, state string) ([]pull, error) {
	owner, _, _ := strings.Cut(g.name, "/")
	q := url.Values{"head": {owner + ":" + from}, "base": {into}, "state": {state}, "sort": {"created"}, "direction": {"desc"}, "per_page": {"10"}}
	var out []pull
	err := g.call(ctx, http.MethodGet, g.repo("/pulls?"+q.Encode()), nil, &out)
	return out, err
}

// allOpen are the numbers of the pull requests that are open.
func (g github) allOpen(ctx context.Context) ([]int, error) {
	const most = 100
	var all []int
	for page := 1; ; page++ {
		var out []pull
		if err := g.call(ctx, http.MethodGet, g.repo(fmt.Sprintf("/pulls?state=open&per_page=%d&page=%d", most, page)), nil, &out); err != nil {
			return nil, err
		}
		for _, p := range out {
			all = append(all, p.Number)
		}
		if len(out) < most {
			return all, nil
		}
	}
}

func (g github) open(ctx context.Context, from, into, title, body string, draft bool) (pull, error) {
	p := pull{URL: fmt.Sprintf("https://github.com/%s/compare/%s...%s", g.name, into, from)}
	err := g.call(ctx, http.MethodPost, g.repo("/pulls"), map[string]any{"head": from, "base": into, "title": title, "body": body, "draft": draft}, &p)
	return p, err
}

// change changes what a pull request says, or closes it.
func (g github) change(ctx context.Context, n int, to map[string]any) error {
	return g.call(ctx, http.MethodPatch, g.repo(fmt.Sprintf("/pulls/%d", n)), to, nil)
}

func (g github) comment(ctx context.Context, n int, text string) error {
	return g.call(ctx, http.MethodPost, g.repo(fmt.Sprintf("/issues/%d/comments", n)), map[string]any{"body": text}, nil)
}

// draft makes a pull request a draft, or ready. Only GitHub's GraphQL API can.
func (g github) draft(ctx context.Context, p pull, draft bool) error {
	what := "markPullRequestReadyForReview"
	if draft {
		what = "convertPullRequestToDraft"
	}
	var out struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	err := g.call(ctx, http.MethodPost, "/graphql", map[string]any{
		"query":     "mutation($id: ID!) { " + what + "(input: {pullRequestId: $id}) { clientMutationId } }",
		"variables": map[string]any{"id": p.NodeID},
	}, &out)
	if err == nil && len(out.Errors) > 0 {
		err = fmt.Errorf("GitHub: %s: %s", what, out.Errors[0].Message)
	}
	return err
}
