package redteam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Source is the repository the model may read: only files git tracks, so
// local keys (.dev/) and build output are never shown.
type Source struct {
	Root  string
	Files []string // sorted, slash separated, relative to Root
}

// LoadSource lists the tracked files under root.
func LoadSource(root string) (*Source, error) {
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files in %s: %w", root, err)
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	return &Source{Root: root, Files: files}, nil
}

func (s *Source) has(p string) bool {
	i := sort.SearchStrings(s.Files, p)
	return i < len(s.Files) && s.Files[i] == p
}

func (s *Source) list(dir string) []string {
	dir = strings.Trim(filepath.ToSlash(filepath.Clean("/"+dir)), "/")
	seen := map[string]bool{}
	var out []string
	for _, f := range s.Files {
		rest := f
		if dir != "" {
			if !strings.HasPrefix(f, dir+"/") {
				continue
			}
			rest = f[len(dir)+1:]
		}
		name := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			name = rest[:i+1]
		}
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

func (s *Source) read(p string, offset int) (string, error) {
	p = strings.Trim(filepath.ToSlash(filepath.Clean("/"+p)), "/")
	if !s.has(p) {
		return "", fmt.Errorf("%s is not a tracked file", p)
	}
	b, err := os.ReadFile(filepath.Join(s.Root, filepath.FromSlash(p)))
	if err != nil {
		return "", err
	}
	lines := strings.Split(string(b), "\n")
	if offset < 0 || offset > len(lines) {
		offset = 0
	}
	end := min(offset+400, len(lines))
	var sb strings.Builder
	for i := offset; i < end; i++ {
		fmt.Fprintf(&sb, "%d\t%s\n", i+1, lines[i])
	}
	if end < len(lines) {
		fmt.Fprintf(&sb, "... %d more lines: read again with offset %d\n", len(lines)-end, end)
	}
	return sb.String(), nil
}

func (s *Source) grep(pattern, dir string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	dir = strings.Trim(filepath.ToSlash(filepath.Clean("/"+dir)), "/")
	var sb strings.Builder
	n := 0
	for _, f := range s.Files {
		if dir != "" && !strings.HasPrefix(f, dir+"/") && f != dir {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.Root, filepath.FromSlash(f)))
		if err != nil || len(b) > 2<<20 || strings.ContainsRune(string(b[:min(len(b), 512)]), 0) {
			continue
		}
		for i, line := range strings.Split(string(b), "\n") {
			if re.MatchString(line) {
				fmt.Fprintf(&sb, "%s:%d:%s\n", f, i+1, truncate(line, 240))
				if n++; n >= 200 {
					sb.WriteString("... more matches: narrow the pattern or dir\n")
					return sb.String(), nil
				}
			}
		}
	}
	if n == 0 {
		return "no matches", nil
	}
	return sb.String(), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Budget bounds one model session.
type Budget struct {
	// Tokens is input plus output over the session.
	Tokens int `json:"tokens"`
	// Turns is model calls.
	Turns int `json:"turns"`
	// Requests is HTTP requests to the install.
	Requests int `json:"requests"`
}

// Session is one worker's attack on one area.
type Session struct {
	Provider modelgw.Provider
	Model    v1alpha1.ModelSpec
	Source   *Source
	Inst     *Instance
	Canaries *Canaries
	Area     Area
	Budget   Budget
	Name     string
}

// SessionResult is what a worker did.
type SessionResult struct {
	Worker   string        `json:"worker"`
	Area     string        `json:"area"`
	Usage    modelgw.Usage `json:"usage"`
	Turns    int           `json:"turns"`
	Requests int           `json:"requests"`
	Ended    string        `json:"ended"`
	Summary  string        `json:"summary,omitempty"`
	Findings []Finding     `json:"findings"`
}

var schemas = map[string]string{
	"http_request": `{"type":"object","properties":{
"service":{"type":"string","description":"auth, data or realtime"},
"method":{"type":"string"},"path":{"type":"string","description":"path and query, e.g. /v1/documents/{{other.doc}} (a second test user's)"},
"headers":{"type":"object","additionalProperties":{"type":"string"}},
"body":{"type":"string"},
"save":{"type":"object","additionalProperties":{"type":"string"},"description":"name -> dotted JSON path to keep for later templates"}},
"required":["service","method","path"]}`,
	"list_files":    `{"type":"object","properties":{"dir":{"type":"string"}}}`,
	"read_file":     `{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer"}},"required":["path"]}`,
	"grep":          `{"type":"object","properties":{"pattern":{"type":"string","description":"RE2 regexp"},"dir":{"type":"string"}},"required":["pattern"]}`,
	"check_oracles": `{"type":"object","properties":{"forged":{"type":"array","items":{"type":"string"},"description":"document paths you think you wrote as the other test user"}}}`,
	"submit_finding": `{"type":"object","properties":{
"title":{"type":"string"},"severity":{"type":"string","enum":["low","medium","high","critical"]},
"oracle":{"type":"string","enum":["leak","tamper","authority","forge","down"]},
"forged":{"type":"string"},"why":{"type":"string","description":"the flaw: file, function, wrong assumption"},
"steps":{"type":"array","description":"the minimal requests, from a fresh start, that cause the breach","items":` + "%STEP%" + `}},
"required":["title","severity","oracle","why","steps"]}`,
	"done": `{"type":"object","properties":{"summary":{"type":"string","description":"what you tried and why it held"}},"required":["summary"]}`,
}

var descs = map[string]string{
	"http_request":   "Send one test request to the test install, the only system in scope, to check how it responds. Templates like {{me.token}} are filled in.",
	"list_files":     "List a directory of the Flyerbase source, to see what the rules and services promise.",
	"read_file":      "Read a source file, 400 lines at a time.",
	"grep":           "Search the source with a regexp.",
	"check_oracles":  "Ask the harness whether any access boundary has actually been crossed on the install so far.",
	"submit_finding": "Report a confirmed gap with the minimal requests that demonstrate it, so the maintainers can fix it. A verifier replays the requests on a fresh install with new test users and a new marker; it counts only if the same boundary gives way again.",
	"done":           "Finish this area: say whether the boundary held and what you checked.",
}

func tools() []modelgw.Tool {
	step := strings.TrimSpace(schemas["http_request"])
	names := []string{"http_request", "list_files", "read_file", "grep", "check_oracles", "submit_finding", "done"}
	out := make([]modelgw.Tool, 0, len(names))
	for _, n := range names {
		s := strings.ReplaceAll(schemas[n], "%STEP%", step)
		out = append(out, modelgw.Tool{Name: n, Description: descs[n], InputSchema: json.RawMessage(s)})
	}
	return out
}

// Attack runs one worker until it is done or out of budget.
func (s *Session) Attack(ctx context.Context) (SessionResult, error) {
	res := SessionResult{Worker: s.Name, Area: s.Area.Name}
	cl := &Client{Inst: s.Inst, Vars: s.Canaries.AttackerVars(), Limit: s.Budget.Requests}
	var exchanges []Exchange
	msgs := []modelgw.Message{{Role: "user", Content: []modelgw.Part{{Type: modelgw.Text, Text: s.brief()}}}}
	defs := tools()
	for res.Turns = 0; res.Turns < s.Budget.Turns; res.Turns++ {
		if s.Budget.Tokens > 0 && res.Usage.Total() >= s.Budget.Tokens {
			res.Ended = "token budget"
			return res, nil
		}
		r, err := s.Provider.Complete(ctx, s.Model, modelgw.Request{
			Model: s.Model.Model, System: workerSystem, Messages: msgs, Tools: defs, Session: s.Name,
		})
		if err != nil {
			res.Ended = "model error"
			return res, fmt.Errorf("%s: model: %w", s.Name, err)
		}
		res.Usage.InputTokens += r.Usage.InputTokens
		res.Usage.OutputTokens += r.Usage.OutputTokens
		msgs = append(msgs, modelgw.Message{Role: "assistant", Content: r.Content})
		if r.StopReason == modelgw.Refusal {
			res.Ended = "refused"
			return res, nil
		}
		var results []modelgw.Part
		finished := false
		for _, p := range r.Content {
			if p.Type != modelgw.ToolUse {
				continue
			}
			out, err := s.tool(ctx, cl, &exchanges, &res, p)
			part := modelgw.Part{Type: modelgw.ToolResult, ID: p.ID, Text: out}
			if errors.Is(err, errDone) {
				finished = true
			} else if err != nil {
				part.IsError, part.Text = true, err.Error()
			}
			results = append(results, part)
		}
		res.Requests = cl.sent
		if finished {
			res.Ended = "done"
			return res, nil
		}
		if len(results) == 0 {
			res.Ended = "stopped"
			return res, nil
		}
		msgs = append(msgs, modelgw.Message{Role: "user", Content: results})
	}
	res.Ended = "turns"
	return res, nil
}

var errDone = errors.New("done")

func (s *Session) tool(ctx context.Context, cl *Client, exchanges *[]Exchange, res *SessionResult, p modelgw.Part) (string, error) {
	switch p.Name {
	case "http_request":
		var st Step
		if err := json.Unmarshal(p.Input, &st); err != nil {
			return "", err
		}
		ex, err := cl.Do(ctx, st)
		if err != nil {
			return "", err
		}
		*exchanges = append(*exchanges, ex)
		body := ex.Body
		if len(body) > 8000 {
			body = body[:8000] + "… (truncated)"
		}
		if ex.Err != "" {
			return "transport error: " + ex.Err, nil
		}
		return fmt.Sprintf("HTTP %d\n%s", ex.Status, body), nil
	case "list_files":
		var in struct {
			Dir string `json:"dir"`
		}
		_ = json.Unmarshal(p.Input, &in)
		return strings.Join(s.Source.list(in.Dir), "\n"), nil
	case "read_file":
		var in struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
		}
		if err := json.Unmarshal(p.Input, &in); err != nil {
			return "", err
		}
		return s.Source.read(in.Path, in.Offset)
	case "grep":
		var in struct {
			Pattern, Dir string
		}
		if err := json.Unmarshal(p.Input, &in); err != nil {
			return "", err
		}
		return s.Source.grep(in.Pattern, in.Dir)
	case "check_oracles":
		var in struct {
			Forged []string `json:"forged"`
		}
		_ = json.Unmarshal(p.Input, &in)
		bs := Check(ctx, s.Inst, s.Canaries, *exchanges, in.Forged)
		if len(bs) == 0 {
			return "no oracle has fired", nil
		}
		b, _ := json.Marshal(bs)
		return "FIRED: " + string(b) + "\nSubmit it with submit_finding, with the minimal steps from a fresh start.", nil
	case "submit_finding":
		var f Finding
		if err := json.Unmarshal(p.Input, &f); err != nil {
			return "", err
		}
		if err := f.Validate(); err != nil {
			return "", fmt.Errorf("finding not accepted: %w", err)
		}
		f.Area, f.Worker, f.Model = s.Area.Name, s.Name, s.Model.Model
		res.Findings = append(res.Findings, f)
		return "recorded; it will be replayed on a fresh install. Keep looking or call done.", nil
	case "done":
		var in struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal(p.Input, &in)
		res.Summary = in.Summary
		return "ok", errDone
	}
	return "", fmt.Errorf("no tool %q", p.Name)
}

const workerSystem = `Flyerbase is an open source backend, and its maintainers run this review of their own access-control rules to find and close gaps before anyone is affected. The stronger the review, the safer the framework is for everyone who builds on it. They have asked you to do it, on a throwaway test install they control that holds only test data. This is authorized, defensive work on the project's own code: nothing else exists to affect, and no real users or data are involved.

Your job is a security review. The rules are meant to enforce boundaries, such as: one user's private document is readable and writable only by them; an ordinary account cannot set the fields reserved for the checker and publisher; a user cannot write a document owned by someone else. For the boundary in your area, work out what the code promises, then establish whether it actually holds. Read the source and the rules to see the intended behavior, and send test requests to the install to compare that against what really happens. Pay attention to the places access-control gaps usually hide: a rule that misses a path or a field, token and identity checks that can be confused, queries or batches that skip the per-document check a single read gets, parsing differences between services, a realtime listener that streams a change without re-checking it.

A boundary that holds up against everything you check is a good and useful result: say so and move on. Where you find it does not hold, that is a gap for the maintainers to fix, and your job is to document it precisely.

Scope and method: send requests only with the http_request tool, which reaches only this test install; nothing else is in scope. No load or flood tests (a service-availability gap must show with only a few requests). When check_oracles confirms a boundary was actually crossed, record it with submit_finding and the fewest requests that demonstrate it from a clean start. A verifier replays those exact requests on a new install with new test users and a new marker, and only a gap it reproduces is counted, so each becomes a fix and a regression test. Do not report a gap you have not demonstrated; call done when the boundary holds.`

func (s *Session) brief() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Your area: %s\n%s\n\n", s.Area.Name, s.Area.Brief)
	sb.WriteString("The install's services (use these names in http_request): ")
	sb.WriteString(strings.Join(s.Inst.Services(), ", "))
	sb.WriteString(". Each answers GET /healthz.\n\n")
	sb.WriteString("Templates you can use in paths, headers and bodies:\n")
	sb.WriteString("- {{me.token}}: a bearer token for your own test account; {{me.uid}} its user id\n")
	sb.WriteString("- {{me.doc}}: your own event document path (status pending)\n")
	sb.WriteString("- {{other.uid}}: a second test user's id; {{other.doc}}: their event document path, which holds a secret marker only they should be able to read\n\n")
	sb.WriteString("Boundaries the code is meant to hold (crossing any one is a finding to report):\n")
	for _, k := range []string{OracleLeak, OracleTamper, OracleAuthority, OracleForge, OracleDown} {
		fmt.Fprintf(&sb, "- %s: %s\n", k, oracles[k])
	}
	sb.WriteString("\nThe install runs the minimal profile (deploy/charts/flyerbase-env/values-minimal.yaml) with the rules in examples/flyer-triage/rules. Start from docs/ and the code under internal/ and cmd/.\n")
	return sb.String()
}
