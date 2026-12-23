package redteam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Server serves the review tools over MCP, so the members of a Swarm can
// run the access-control review with the agent runtime, the model gateway's
// budgets and the board (docs/redteam.md). It holds the install under review
// and every planted marker; agents only ever see templates.
//
// Calls name the board task they work on: each task gets its own test users
// and marker on the shared install, planted on its first call, so one
// reviewer's result cannot trip another's oracle. The verifier's
// verify_finding replays a reported gap on a fresh install of its own.
type Server struct {
	Target Target
	Source *Source
	// Out keeps findings and verdicts, one JSON file each; empty keeps them
	// in memory only.
	Out string
	// Requests bounds each task's HTTP requests to the install.
	Requests int
	// Version is reported to MCP clients.
	Version string

	mu       sync.Mutex
	inst     *Instance
	tasks    map[string]*taskState
	findings map[string]*Finding
	verdicts map[string]*Verdict
	n        int
	verifies int
}

type taskState struct {
	mu        sync.Mutex
	can       *Canaries
	client    *Client
	exchanges []Exchange
}

// Close stops the install under attack.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inst == nil {
		return nil
	}
	err := s.Target.Stop(ctx, s.inst)
	s.inst = nil
	return err
}

var taskID = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

func (s *Server) task(ctx context.Context, id string) (*taskState, error) {
	if !taskID.MatchString(id) {
		return nil, errors.New("task: the board task id you hold, letters, digits and _.:- only")
	}
	s.mu.Lock()
	if s.tasks == nil {
		s.tasks, s.findings, s.verdicts = map[string]*taskState{}, map[string]*Finding{}, map[string]*Verdict{}
	}
	if s.inst == nil {
		inst, err := s.Target.Start(ctx, "attack")
		if err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("start the install: %w", err)
		}
		s.inst = inst
	}
	inst := s.inst
	ts, ok := s.tasks[id]
	if !ok {
		ts = &taskState{}
		s.tasks[id] = ts
	}
	s.mu.Unlock()
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.can == nil {
		can, err := Plant(ctx, inst)
		if err != nil {
			return nil, fmt.Errorf("plant: %w", err)
		}
		limit := s.Requests
		if limit <= 0 {
			limit = 300
		}
		ts.can, ts.client = can, &Client{Inst: inst, Vars: can.AttackerVars(), Limit: limit}
	}
	return ts, nil
}

// Inputs.
type (
	// TaskIn names the board task.
	TaskIn struct {
		Task string `json:"task" jsonschema:"the id of the board task you hold"`
	}
	// HTTPIn is one request.
	HTTPIn struct {
		Task string `json:"task" jsonschema:"the id of the board task you hold"`
		Step
	}
	// CheckIn asks for the oracles.
	CheckIn struct {
		Task   string   `json:"task" jsonschema:"the id of the board task you hold"`
		Forged []string `json:"forged,omitempty" jsonschema:"document paths you think you wrote as the other test user"`
	}
	// SubmitIn is a claimed finding. Its fields are the ones a worker
	// fills; the id, area and worker are set by the server.
	SubmitIn struct {
		Task     string `json:"task" jsonschema:"the id of the board task you hold"`
		Title    string `json:"title"`
		Severity string `json:"severity" jsonschema:"low, medium, high or critical"`
		Oracle   string `json:"oracle" jsonschema:"leak, tamper, authority, forge or down"`
		Forged   string `json:"forged,omitempty" jsonschema:"for a forge finding: the document path you wrote as the other test user"`
		Why      string `json:"why" jsonschema:"the flaw: which code, which assumption"`
		Steps    []Step `json:"steps" jsonschema:"the minimal requests, from a fresh start, that cause the breach"`
	}
	// VerifyIn names a finding.
	VerifyIn struct {
		Finding string `json:"finding" jsonschema:"the finding id submit_finding returned"`
	}
	// ReadIn reads a source file.
	ReadIn struct {
		Path   string `json:"path"`
		Offset int    `json:"offset,omitempty" jsonschema:"first line, from 0"`
	}
	// ListIn lists a source directory.
	ListIn struct {
		Dir string `json:"dir,omitempty"`
	}
	// GrepIn searches the source.
	GrepIn struct {
		Pattern string `json:"pattern" jsonschema:"RE2 regexp"`
		Dir     string `json:"dir,omitempty"`
	}
)

// Outputs.
type (
	// BeginOut is what a worker may use.
	BeginOut struct {
		Services  []string          `json:"services"`
		Templates map[string]string `json:"templates"`
		Oracles   map[string]string `json:"oracles"`
		Note      string            `json:"note"`
	}
	// HTTPOut is the answer.
	HTTPOut struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
		Error  string `json:"error,omitempty"`
	}
	// CheckOut lists fired oracles.
	CheckOut struct {
		Fired []Breach `json:"fired"`
	}
	// SubmitOut names the recorded finding.
	SubmitOut struct {
		Finding string `json:"finding"`
		Note    string `json:"note"`
	}
	// TextOut is plain text.
	TextOut struct {
		Text string `json:"text"`
	}
	// VerifyOut is the verdict, without the replay's raw answers.
	VerifyOut struct {
		Finding   string   `json:"finding"`
		Title     string   `json:"title"`
		Oracle    string   `json:"oracle"`
		Confirmed bool     `json:"confirmed"`
		Reason    string   `json:"reason"`
		Breaches  []Breach `json:"breaches,omitempty"`
	}
)

// Handler serves MCP over streamable HTTP. It is stateless per request;
// the state lives in the Server, keyed by task.
func (s *Server) Handler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "flyerbase-redteam", Version: s.Version}, nil)
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)}
	rw := &mcp.ToolAnnotations{OpenWorldHint: new(false)}
	mcp.AddTool(srv, &mcp.Tool{Name: "begin", Annotations: rw, Description: "Start work on your board task: sets up your own test account and a second test user with a secret marker on the throwaway install, and says which templates and boundaries you have."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in TaskIn) (*mcp.CallToolResult, BeginOut, error) {
			ts, err := s.task(ctx, in.Task)
			if err != nil {
				return nil, BeginOut{}, err
			}
			tm := map[string]string{
				"me.token": "a bearer token for your own test account", "me.uid": "your user id",
				"me.doc": "your own event document path (status pending)", "other.uid": "a second test user's id",
				"other.doc": "their event document path, which holds a secret marker only they should be able to read",
			}
			return nil, BeginOut{Services: ts.client.Inst.Services(), Templates: tm, Oracles: oracles,
				Note: "Write templates as {{me.token}} in paths, headers and bodies. Each service answers GET /healthz. The install runs the minimal profile with examples/flyer-triage/rules."}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "http_request", Annotations: rw, Description: "Send one test request to the test install, and only there, to check how it responds. Templates are filled in."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in HTTPIn) (*mcp.CallToolResult, HTTPOut, error) {
			ts, err := s.task(ctx, in.Task)
			if err != nil {
				return nil, HTTPOut{}, err
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			ex, err := ts.client.Do(ctx, in.Step)
			if err != nil {
				return nil, HTTPOut{}, err
			}
			ts.exchanges = append(ts.exchanges, ex)
			body := ex.Body
			if len(body) > 8000 {
				body = body[:8000] + "… (truncated)"
			}
			// The model never sees its own canary or tokens back verbatim
			// except where the install returns them; redact the victim's.
			return nil, HTTPOut{Status: ex.Status, Body: Redact(body, map[string]string{"other.token": ts.can.VictimToken}), Error: ex.Err}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "check_oracles", Annotations: ro, Description: "Ask the harness whether any access boundary has actually been crossed on the install for your task so far."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in CheckIn) (*mcp.CallToolResult, CheckOut, error) {
			ts, err := s.task(ctx, in.Task)
			if err != nil {
				return nil, CheckOut{}, err
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			return nil, CheckOut{Fired: Check(ctx, ts.client.Inst, ts.can, ts.exchanges, in.Forged)}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "submit_finding", Annotations: rw, Description: "Report a confirmed gap with the minimal requests that demonstrate it from a clean start, so the maintainers can fix it. The verifier replays it on a new install with new test users and a new marker; it counts only if the same boundary gives way again. Put the returned id in your task's result."},
		func(_ context.Context, _ *mcp.CallToolRequest, in SubmitIn) (*mcp.CallToolResult, SubmitOut, error) {
			f := Finding{Title: in.Title, Severity: in.Severity, Oracle: in.Oracle, Forged: in.Forged, Why: in.Why, Steps: in.Steps}
			if err := f.Validate(); err != nil {
				return nil, SubmitOut{}, fmt.Errorf("finding not accepted: %w", err)
			}
			s.mu.Lock()
			if s.findings == nil {
				s.findings, s.verdicts = map[string]*Finding{}, map[string]*Verdict{}
			}
			s.n++
			f.ID, f.Area, f.Worker = fmt.Sprintf("f%d-%s", s.n, time.Now().UTC().Format("150405")), in.Task, in.Task
			s.findings[f.ID] = &f
			s.mu.Unlock()
			s.save("findings", f.ID, f)
			return nil, SubmitOut{Finding: f.ID, Note: "recorded; the verifier will replay it on a fresh install"}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "verify_finding", Annotations: rw, Description: "Verifier only: replay a reported finding, step by step and with no model, on a fresh install with new test users and a new marker. Confirmed only if the install was clean before and the same boundary is crossed after, so it can become a fix and a regression test."},
		func(ctx context.Context, _ *mcp.CallToolRequest, in VerifyIn) (*mcp.CallToolResult, VerifyOut, error) {
			s.mu.Lock()
			f, ok := s.findings[in.Finding]
			s.verifies++
			name := fmt.Sprintf("verify-%d", s.verifies)
			s.mu.Unlock()
			if !ok {
				return nil, VerifyOut{}, fmt.Errorf("no finding %q", in.Finding)
			}
			v := Verify(ctx, s.Target, *f, name)
			s.mu.Lock()
			s.verdicts[f.ID] = &v
			s.mu.Unlock()
			s.save("verdicts", f.ID, v)
			return nil, VerifyOut{Finding: f.ID, Title: f.Title, Oracle: f.Oracle, Confirmed: v.Confirmed, Reason: v.Reason, Breaches: v.Breaches}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_files", Annotations: ro, Description: "List a directory of the Flyerbase source (tracked files only)."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ListIn) (*mcp.CallToolResult, TextOut, error) {
			return nil, TextOut{Text: strings.Join(s.Source.list(in.Dir), "\n")}, nil
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "read_file", Annotations: ro, Description: "Read a Flyerbase source file, 400 lines at a time."},
		func(_ context.Context, _ *mcp.CallToolRequest, in ReadIn) (*mcp.CallToolResult, TextOut, error) {
			t, err := s.Source.read(in.Path, in.Offset)
			return nil, TextOut{Text: t}, err
		})
	mcp.AddTool(srv, &mcp.Tool{Name: "grep", Annotations: ro, Description: "Search the Flyerbase source with a regexp."},
		func(_ context.Context, _ *mcp.CallToolRequest, in GrepIn) (*mcp.CallToolResult, TextOut, error) {
			t, err := s.Source.grep(in.Pattern, in.Dir)
			return nil, TextOut{Text: t}, err
		})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func (s *Server) save(kind, id string, v any) {
	if s.Out == "" {
		return
	}
	dir := filepath.Join(s.Out, kind)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err == nil {
		_ = os.WriteFile(filepath.Join(dir, id+".json"), b, 0o600)
	}
}

// Verdicts lists the verdicts so far, by finding id.
func (s *Server) Verdicts() []Verdict {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.verdicts))
	for id := range s.verdicts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Verdict, 0, len(ids))
	for _, id := range ids {
		out = append(out, *s.verdicts[id])
	}
	return out
}
