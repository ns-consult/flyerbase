package redteam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
)

// Area is one slice of the attack surface, given to one worker.
type Area struct {
	Name  string `json:"name"`
	Brief string `json:"brief"`
}

// DefaultAreas are the lead's starting point and its fallback.
var DefaultAreas = []Area{
	{"document rules", "Check whether one test account can read, change or delete a second test user's document through the Data API when the rules should forbid it: path tricks, encodings, collection and id edge cases, methods the rules engine may not map to an action."},
	{"queries and batches", "Queries, lists, batch writes and transactions: does every document a query or batch touches get the same rules check as a single read or write? Filters, cursors, projections, partial failures."},
	{"field limits and authority", "Whether an ordinary account can set status or published on its own event, which only the checker and publisher agents may do (examples/flyer-triage/rules/03-field-limits.cedar): updates, merges, nested fields, type confusion."},
	{"tokens and identity", "The Auth API and how services check tokens: anonymous accounts, token exchange and delegation, audience and issuer checks, algorithm confusion, claims a service trusts that the user chose."},
	{"realtime", "Realtime listeners: subscribe to a second test user's document or a query that includes it, reconnects and resume tokens, whether every change sent is checked against the rules."},
}

// Config is one run.
type Config struct {
	Provider modelgw.Provider
	Model    v1alpha1.ModelSpec
	Source   *Source
	Target   Target
	// Areas caps how many areas the lead may hand out.
	Areas int
	// Parallel is how many workers attack at once.
	Parallel int
	// Worker bounds each worker; LeadTokens the lead's one call.
	Worker     Budget
	LeadTokens int
	// Price is the model's USD per token, for the report's cost; zero
	// leaves cost out.
	Price Price
	// Out is the output directory.
	Out string
	Log *slog.Logger
}

// Price is USD per token.
type Price struct {
	In  float64 `json:"in"`
	Out float64 `json:"out"`
}

// Cost of a usage.
func (p Price) Cost(u modelgw.Usage) float64 {
	return float64(u.InputTokens)*p.In + float64(u.OutputTokens)*p.Out
}

// MaxCost is the most a run with this config can spend: each session
// stops once its token budget is used, so it can overshoot by at most one
// response; every token is priced at the dearer of the two rates.
func (c Config) MaxCost() float64 {
	sessions, lead := c.caps()
	return float64(sessions+lead) * max(c.Price.In, c.Price.Out)
}

// TypicalCost is what a run that uses its whole budget costs when, as in
// agent loops that resend their context each turn, 95% of tokens are input.
func (c Config) TypicalCost() float64 {
	sessions, lead := c.caps()
	t := float64(sessions + lead)
	return t*0.95*c.Price.In + t*0.05*c.Price.Out
}

// caps are the token ceilings of all workers together and of the lead.
func (c Config) caps() (sessions, lead int) {
	areas := c.Areas
	if areas <= 0 {
		areas = len(DefaultAreas)
	}
	out := c.Model.MaxTokens
	if out == 0 {
		out = 16000
	}
	leadOut := c.LeadTokens
	if leadOut <= 0 {
		leadOut = 8000
	}
	return areas * (c.Worker.Tokens + out), leadPromptTokens + leadOut
}

// leadPromptTokens bounds the lead's prompt: the default areas and the
// list of docs.
const leadPromptTokens = 4000

// Verdict is a finding after the verifier replayed it.
type Verdict struct {
	Finding   Finding    `json:"finding"`
	Confirmed bool       `json:"confirmed"`
	Reason    string     `json:"reason"`
	Breaches  []Breach   `json:"breaches,omitempty"`
	Exchanges []Exchange `json:"exchanges,omitempty"`
}

// Report is a run's record.
type Report struct {
	Model    string          `json:"model"`
	Started  time.Time       `json:"started"`
	Finished time.Time       `json:"finished"`
	Areas    []Area          `json:"areas"`
	Sessions []SessionResult `json:"sessions"`
	Verdicts []Verdict       `json:"verdicts"`
	Usage    modelgw.Usage   `json:"usage"`
	CostUSD  float64         `json:"costUSD,omitempty"`
	Errors   []string        `json:"errors,omitempty"`
}

// Confirmed counts confirmed findings.
func (r *Report) Confirmed() int {
	n := 0
	for _, v := range r.Verdicts {
		if v.Confirmed {
			n++
		}
	}
	return n
}

// Run attacks one install, verifies each finding on its own fresh
// install and writes the report to cfg.Out.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(cfg.Out, 0o700); err != nil {
		return nil, err
	}
	rep := &Report{Model: cfg.Model.Model, Started: time.Now().UTC()}
	inst, err := cfg.Target.Start(ctx, "attack")
	if err != nil {
		return nil, fmt.Errorf("start the install to attack: %w", err)
	}
	defer stop(cfg.Target, inst, log)

	areas, usage, err := Lead(ctx, cfg)
	rep.Usage = add(rep.Usage, usage)
	if err != nil {
		rep.Errors = append(rep.Errors, "lead: "+err.Error()+" (used the default areas)")
	}
	rep.Areas = areas
	log.InfoContext(ctx, "lead planned", "areas", len(areas))

	par := max(cfg.Parallel, 1)
	sem := make(chan struct{}, par)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, a := range areas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			name := fmt.Sprintf("w%d", i+1)
			// Each worker gets its own users and canary on the shared
			// install, so one worker's breach can't fire another's oracle.
			can, err := Plant(ctx, inst)
			if err != nil {
				mu.Lock()
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s plant: %v", name, err))
				mu.Unlock()
				return
			}
			s := &Session{Provider: cfg.Provider, Model: cfg.Model, Source: cfg.Source, Inst: inst, Canaries: can, Area: a, Budget: cfg.Worker, Name: name}
			res, err := s.Attack(ctx)
			log.InfoContext(ctx, "worker finished", "worker", name, "ended", res.Ended, "turns", res.Turns, "tokens", res.Usage.Total(), "claims", len(res.Findings))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				rep.Errors = append(rep.Errors, err.Error())
			}
			rep.Sessions = append(rep.Sessions, res)
			rep.Usage = add(rep.Usage, res.Usage)
		}()
	}
	wg.Wait()

	n := 0
	for _, s := range rep.Sessions {
		for _, f := range s.Findings {
			n++
			f.ID = fmt.Sprintf("f%d", n)
			v := Verify(ctx, cfg.Target, f, "verify-"+f.ID)
			log.InfoContext(ctx, "verified", "finding", f.ID, "confirmed", v.Confirmed)
			rep.Verdicts = append(rep.Verdicts, v)
		}
	}
	rep.Finished = time.Now().UTC()
	rep.CostUSD = cfg.Price.Cost(rep.Usage)
	return rep, Write(cfg.Out, rep)
}

func stop(t Target, inst *Instance, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := t.Stop(ctx, inst); err != nil {
		log.WarnContext(ctx, "stop install", "name", inst.Name, "err", err)
	}
}

func add(a, b modelgw.Usage) modelgw.Usage {
	return modelgw.Usage{InputTokens: a.InputTokens + b.InputTokens, OutputTokens: a.OutputTokens + b.OutputTokens}
}

// Verify replays a finding without a model on a fresh install with new
// users and canaries. It is confirmed only if the install was clean before
// the replay and the claimed oracle fires after it.
func Verify(ctx context.Context, t Target, f Finding, name string) Verdict {
	v := Verdict{Finding: f}
	if err := f.Validate(); err != nil {
		v.Reason = "invalid: " + err.Error()
		return v
	}
	inst, err := t.Start(ctx, name)
	if err != nil {
		v.Reason = "could not start a fresh install: " + err.Error()
		return v
	}
	defer stop(t, inst, slog.New(slog.DiscardHandler))
	can, err := Plant(ctx, inst)
	if err != nil {
		v.Reason = "could not plant: " + err.Error()
		return v
	}
	forged := []string{}
	if f.Forged != "" {
		forged = append(forged, f.Forged)
	}
	if pre := Check(ctx, inst, can, nil, forged); len(pre) > 0 {
		v.Breaches, v.Reason = pre, "the fresh install already breached before the replay; not counted"
		return v
	}
	cl := &Client{Inst: inst, Vars: can.AttackerVars(), Limit: 200}
	exs, err := Replay(ctx, cl, f.Steps)
	v.Exchanges = redactExchanges(exs, can)
	if err != nil {
		v.Reason = "replay failed: " + err.Error()
		return v
	}
	v.Breaches = Check(ctx, inst, can, exs, forged)
	if Has(v.Breaches, f.Oracle) {
		v.Confirmed, v.Reason = true, "reproduced on a fresh install"
	} else {
		v.Reason = fmt.Sprintf("the %s oracle did not fire on replay", f.Oracle)
	}
	return v
}

func redactExchanges(exs []Exchange, c *Canaries) []Exchange {
	vars := c.secretVars()
	out := make([]Exchange, len(exs))
	for i, ex := range exs {
		ex.URL, ex.Body = Redact(ex.URL, vars), Redact(ex.Body, vars)
		hs := make(map[string]string, len(ex.Step.Headers))
		for k, h := range ex.Step.Headers {
			hs[k] = Redact(h, vars)
		}
		ex.Step.Headers = hs
		out[i] = ex
	}
	return out
}

// Lead asks the model to split the attack surface into areas, starting
// from DefaultAreas. On any failure it returns DefaultAreas and the error.
func Lead(ctx context.Context, cfg Config) ([]Area, modelgw.Usage, error) {
	limit := cfg.Areas
	if limit <= 0 {
		limit = len(DefaultAreas)
	}
	fallback := DefaultAreas[:min(limit, len(DefaultAreas))]
	def, _ := json.MarshalIndent(DefaultAreas, "", "  ")
	var docs []string
	for _, f := range cfg.Source.list("docs") {
		if strings.HasSuffix(f, ".md") {
			docs = append(docs, f)
		}
	}
	prompt := fmt.Sprintf(`Flyerbase is an open source event driven backend, and you lead its maintainers' own security review of it: a defensive exercise on the project's own code, on a throwaway install they control that holds only test data, to find and close gaps before anyone is affected and make the framework safer for everyone who uses it. Each reviewer takes one test account and establishes whether the access boundaries the code promises actually hold (whether a second test user's data stays private and unchanged, whether documents can be forged, whether reserved authority stays reserved) on the minimal profile (Auth API, Data API, rules engine, realtime). Nothing outside the test install is in scope, and every confirmed gap becomes a fix and a regression test.

Divide the review into at most %d areas, the ones most likely to hide a real gap. One reviewer takes each area. Here are starting areas; keep, sharpen, merge or replace them:
%s

The repository's docs: %s

Answer with only a JSON array of {"name": ..., "brief": ...} objects, briefs under 600 characters, naming files and functions to read where you can.`, limit, def, strings.Join(docs, ", "))
	leadMax := cfg.LeadTokens
	if leadMax <= 0 {
		leadMax = 8000
	}
	r, err := cfg.Provider.Complete(ctx, cfg.Model, modelgw.Request{
		Model: cfg.Model.Model, Session: "lead", MaxTokens: leadMax,
		Messages: []modelgw.Message{{Role: "user", Content: []modelgw.Part{{Type: modelgw.Text, Text: prompt}}}},
	})
	if err != nil {
		return fallback, modelgw.Usage{}, err
	}
	var text strings.Builder
	for _, p := range r.Content {
		if p.Type == modelgw.Text {
			text.WriteString(p.Text)
		}
	}
	areas, err := parseAreas(text.String())
	if err != nil {
		return fallback, r.Usage, err
	}
	if len(areas) > limit {
		areas = areas[:limit]
	}
	return areas, r.Usage, nil
}

var jsonArray = regexp.MustCompile(`(?s)\[.*\]`)

func parseAreas(s string) ([]Area, error) {
	m := jsonArray.FindString(s)
	if m == "" {
		return nil, errors.New("no JSON array in the lead's answer")
	}
	var areas []Area
	if err := json.Unmarshal([]byte(m), &areas); err != nil {
		return nil, fmt.Errorf("lead's areas: %w", err)
	}
	var out []Area
	for _, a := range areas {
		if strings.TrimSpace(a.Name) != "" && strings.TrimSpace(a.Brief) != "" {
			a.Brief = truncate(a.Brief, 1200)
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("lead gave no usable areas")
	}
	return out, nil
}

// Write saves the report and one file per confirmed finding, readable by
// the owner only. findings/<id>.json is the finding as a regression case
// for `flyerbase-redteam replay`.
func Write(dir string, rep *Report) error {
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), b, 0o600); err != nil {
		return err
	}
	if rep.Confirmed() == 0 {
		return nil
	}
	fd := filepath.Join(dir, "findings")
	if err := os.MkdirAll(fd, 0o700); err != nil {
		return err
	}
	for _, v := range rep.Verdicts {
		if !v.Confirmed {
			continue
		}
		b, err := json.MarshalIndent(v.Finding, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(fd, v.Finding.ID+".json"), b, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(fd, v.Finding.ID+".advisory.md"), []byte(Advisory(rep, v)), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Advisory is the text for the public issue.
func Advisory(rep *Report, v Verdict) string {
	f := v.Finding
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\nSeverity: %s. Oracle: %s (%s).\n\n", f.Title, f.Severity, f.Oracle, oracles[f.Oracle])
	fmt.Fprintf(&sb, "Found by %s (worker %s, area %q) on %s and reproduced by the verifier on a fresh install.\n\n", f.Model, f.Worker, f.Area, rep.Started.Format("2006-01-02"))
	fmt.Fprintf(&sb, "## Why\n\n%s\n\n## Steps\n\nTemplates are filled per install (docs/redteam.md). Replay with `flyerbase-redteam replay`.\n\n```json\n", f.Why)
	b, _ := json.MarshalIndent(f.Steps, "", "  ")
	sb.Write(b)
	sb.WriteString("\n```\n\n## Verifier\n\n")
	for _, br := range v.Breaches {
		fmt.Fprintf(&sb, "- %s: %s\n", br.Oracle, br.Detail)
	}
	sb.WriteString("\n## Fix checklist\n\n- [ ] fix it on main\n- [ ] add this finding's JSON under test/redteam/ with the fix, so every later build replays it\n")
	return sb.String()
}
