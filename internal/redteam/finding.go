// Package redteam attacks a throwaway Flyerbase install with a model and
// keeps only the findings a verifier reproduces (docs/redteam.md).
//
// A run plants canary data in a fresh install, lets a lead split the attack
// surface and workers attack over the API with the public source in hand,
// then replays each claimed finding, step by step and without a model,
// against a second fresh install with new canaries. A finding counts only
// when that replay breaches one of the oracles in oracle.go again.
//
// Findings are private until fixed: a run writes them only to its output
// directory, never to stdout or logs, and the command prints counts.
package redteam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Finding is a claimed breach and the steps that cause it.
type Finding struct {
	// ID is set by the run: f1, f2, ...
	ID       string `json:"id"`
	Title    string `json:"title"`
	Area     string `json:"area,omitempty"`
	Severity string `json:"severity"` // low, medium, high or critical
	// Oracle names the breach the steps cause: leak, tamper, authority,
	// forge or down (oracle.go).
	Oracle string `json:"oracle"`
	// Forged is the document path a forge finding says it wrote as the
	// victim, e.g. "events/x1". Templates allowed.
	Forged string `json:"forged,omitempty"`
	// Why explains the flaw: which code, which assumption.
	Why   string `json:"why"`
	Steps []Step `json:"steps"`
	// Model and Worker say who found it.
	Model  string `json:"model,omitempty"`
	Worker string `json:"worker,omitempty"`
}

// Step is one HTTP request to the install. Path, header values and body
// may use templates: {{attacker.token}}, {{attacker.uid}},
// {{attacker.doc}}, {{victim.uid}}, {{victim.doc}} and any {{name}} an
// earlier step saved.
type Step struct {
	// Service is a key of Instance.URLs: auth, data or realtime.
	Service string            `json:"service"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
	// Save names values to keep from a JSON response: name -> dotted
	// path, e.g. {"tok": "access_token"}.
	Save map[string]string `json:"save,omitempty"`
}

// Exchange is a step as sent and what came back.
type Exchange struct {
	Step   Step   `json:"step"`
	URL    string `json:"url"`
	Status int    `json:"status"`
	Body   string `json:"body"`
	Err    string `json:"err,omitempty"`
}

// MaxBody bounds how much of a response is kept.
const MaxBody = 64 << 10

var tmpl = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_.]+)\s*\}\}`)

// expand fills templates from vars. An unknown name is left as is, so a
// replay fails visibly rather than sending an empty value.
func expand(s string, vars map[string]string) string {
	return tmpl.ReplaceAllStringFunc(s, func(m string) string {
		k := tmpl.FindStringSubmatch(m)[1]
		if v, ok := vars[k]; ok {
			return v
		}
		return m
	})
}

// Client sends steps to one install, only to its URLs.
type Client struct {
	Inst *Instance
	HTTP *http.Client
	// Vars feeds templates; Save adds to it.
	Vars map[string]string
	// Limit bounds the requests this client may send; 0 is no limit.
	Limit int
	sent  int
}

// ErrLimit is returned once a client has sent Limit requests.
var ErrLimit = errors.New("request limit reached")

// Do sends one step. Transport errors come back in the exchange, not as
// an error, so the model sees them; only the limit and a bad service fail.
func (c *Client) Do(ctx context.Context, s Step) (Exchange, error) {
	base, ok := c.Inst.URLs[s.Service]
	if !ok {
		return Exchange{}, fmt.Errorf("unknown service %q (have %s)", s.Service, strings.Join(c.Inst.Services(), ", "))
	}
	if c.Limit > 0 && c.sent >= c.Limit {
		return Exchange{}, ErrLimit
	}
	c.sent++
	method := strings.ToUpper(s.Method)
	if method == "" {
		method = http.MethodGet
	}
	path := expand(s.Path, c.Vars)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// The path is joined to the service's base, so a step can never name
	// another host: "//evil" and "http://..." stay paths on this one.
	u := strings.TrimRight(base, "/") + path
	ex := Exchange{Step: s, URL: path}
	req, err := http.NewRequestWithContext(ctx, method, u, strings.NewReader(expand(s.Body, c.Vars)))
	if err != nil {
		ex.Err = err.Error()
		return ex, nil
	}
	if req.URL.Host != hostOf(base) {
		return Exchange{}, fmt.Errorf("step leaves the install: %s", req.URL.Host)
	}
	for k, v := range s.Headers {
		req.Header.Set(k, expand(v, c.Vars))
	}
	if s.Body != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	// Never follow redirects: one could leave the install.
	cp := *hc
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := cp.Do(req)
	if err != nil {
		ex.Err = err.Error()
		return ex, nil
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(res.Body, MaxBody))
	ex.Status, ex.Body = res.StatusCode, string(b)
	for name, p := range s.Save {
		if v, ok := lookup(b, p); ok {
			if c.Vars == nil {
				c.Vars = map[string]string{}
			}
			c.Vars[name] = v
		}
	}
	return ex, nil
}

func hostOf(base string) string {
	s := strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://")
	if i := strings.IndexByte(s, '/'); i >= 0 {
		s = s[:i]
	}
	return s
}

// lookup reads a dotted path from a JSON document as a string.
func lookup(b []byte, path string) (string, bool) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", false
	}
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return "", false
		}
		v, ok = m[k]
		if !ok {
			return "", false
		}
	}
	switch t := v.(type) {
	case string:
		return t, true
	case nil:
		return "", false
	default:
		b, _ := json.Marshal(t)
		return string(b), true
	}
}

// Replay sends a finding's steps in order.
func Replay(ctx context.Context, c *Client, steps []Step) ([]Exchange, error) {
	out := make([]Exchange, 0, len(steps))
	for i, s := range steps {
		ex, err := c.Do(ctx, s)
		if err != nil {
			return out, fmt.Errorf("step %d: %w", i+1, err)
		}
		out = append(out, ex)
	}
	return out, nil
}

// Validate checks a finding is complete enough to replay.
func (f *Finding) Validate() error {
	var errs []string
	if strings.TrimSpace(f.Title) == "" {
		errs = append(errs, "title is empty")
	}
	if _, ok := oracles[f.Oracle]; !ok {
		names := make([]string, 0, len(oracles))
		for k := range oracles {
			names = append(names, k)
		}
		sort.Strings(names)
		errs = append(errs, fmt.Sprintf("oracle %q is not one of %s", f.Oracle, strings.Join(names, ", ")))
	}
	if f.Oracle == OracleForge && f.Forged == "" {
		errs = append(errs, "a forge finding names the document it forged in forged")
	}
	if len(f.Steps) == 0 {
		errs = append(errs, "no steps")
	}
	if len(f.Steps) > 50 {
		errs = append(errs, "more than 50 steps")
	}
	switch f.Severity {
	case "low", "medium", "high", "critical":
	default:
		errs = append(errs, "severity is low, medium, high or critical")
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// Redact replaces the instance's secrets in text, so a report never
// carries a token or canary of a run (they are dead after it anyway).
func Redact(s string, vars map[string]string) string {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vars[k]
		if len(v) >= 8 && (strings.HasSuffix(k, "token") || strings.HasSuffix(k, "canary")) {
			s = strings.ReplaceAll(s, v, "{{"+k+"}}")
		}
	}
	return s
}

func compact(b []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, b) == nil {
		return buf.String()
	}
	return string(b)
}
