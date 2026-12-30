// Package storage translates Firebase Storage Security Rules into a
// Flyerbase ruleset. This part knows match paths, methods, and the
// conditions true and false. Any other condition counts as false.
package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Options tune a translation.
type Options struct {
	Source    string
	Workloads bool
}

// Allow is one allow statement and the match path that covers it.
type Allow struct {
	ID      string          `json:"id"`
	Path    []firestore.Seg `json:"path"`
	Methods []string        `json:"methods"`
	Yes     bool            `json:"yes"`
	Line    int             `json:"line"`
}

// Manifest is paths.json of a Storage ruleset.
type Manifest struct {
	Version      int      `json:"version"`
	Source       string   `json:"source"`
	Service      string   `json:"service"`
	RulesVersion string   `json:"rulesVersion,omitempty"`
	Workloads    bool     `json:"workloads"`
	Types        []any    `json:"types"`
	Matches      []string `json:"matches"`
	Allows       []Allow  `json:"allows"`
}

// Result is a translated Storage ruleset.
type Result struct {
	Schema   string
	Policies string
	Manifest *Manifest
	Report   *firestore.Report
}

// StorageOnly reports a file that has firebase.storage and no cloud.firestore.
func StorageOnly(f *firestore.File) bool {
	var storage, docs bool
	for _, s := range f.Services {
		switch s.Name {
		case "firebase.storage":
			storage = true
		case "cloud.firestore":
			docs = true
		}
	}
	return storage && !docs
}

// Parse reads a rules file. A Storage condition may name a firestore.get
// path with (default), which the Firestore parser rejects today; those
// paths are rewritten so a condition never makes the import fail.
func Parse(src string) (*firestore.File, error) {
	f, err := firestore.Parse(src)
	if err != nil && strings.Contains(src, "firebase.storage") {
		rewritten := strings.ReplaceAll(src, "(default)", "default")
		if rewritten != src {
			if f2, err2 := firestore.Parse(rewritten); err2 == nil {
				return f2, nil
			}
		}
	}
	return f, err
}

// Translate parses and translates a storage.rules source.
func Translate(src string, opts Options) (*Result, error) {
	f, err := Parse(src)
	if err != nil {
		return nil, err
	}
	return TranslateFile(f, opts)
}

// TranslateFile translates a parsed rules file that has Storage rules.
func TranslateFile(f *firestore.File, opts Options) (*Result, error) {
	if opts.Source == "" {
		opts.Source = "storage.rules"
	}
	rep := &firestore.Report{Source: opts.Source}
	var allows []Allow
	n := 0
	for _, s := range f.Services {
		if s.Name != "firebase.storage" {
			rep.Issues = append(rep.Issues, firestore.Issue{
				Line: s.Line, Severity: firestore.SevSkipped,
				Msg: fmt.Sprintf("service %s is not translated; only firebase.storage is", s.Name),
			})
			continue
		}
		collect(s.Body, nil, &allows, &n, rep)
	}
	if len(allows) == 0 && rep.Allows == 0 {
		return nil, fmt.Errorf("no allow statements for firebase.storage found")
	}

	schema := storageSchema()
	policies := emitPolicies(allows, opts)
	m := &Manifest{
		Version: 1, Source: opts.Source, Service: "firebase.storage",
		RulesVersion: f.Version, Workloads: opts.Workloads,
		Types: []any{}, Matches: []string{}, Allows: allows,
	}
	return &Result{Schema: schema, Policies: policies, Manifest: m, Report: rep}, nil
}

func collect(b *firestore.Block, prefix []firestore.Seg, allows *[]Allow, n *int, rep *firestore.Report) {
	if b == nil {
		return
	}
	for _, a := range b.Allows {
		rep.Allows++
		*n++
		id := fmt.Sprintf("st-%d", *n)
		yes, translated := condition(a.Cond)
		methods := expand(a.Methods)
		al := Allow{
			ID: id, Path: append([]firestore.Seg(nil), prefix...),
			Methods: methods, Yes: yes && translated && underBucketObjects(prefix), Line: a.Line,
		}
		*allows = append(*allows, al)
		if !translated {
			rep.Dropped++
			rep.Issues = append(rep.Issues, firestore.Issue{
				Line: a.Line, Severity: firestore.SevUntranslated,
				Msg: "this condition is not translated and counts as false",
			})
			continue
		}
		rep.Translated++
	}
	for _, m := range b.Matches {
		path := append(append([]firestore.Seg(nil), prefix...), m.Path...)
		collect(m.Body, path, allows, n, rep)
	}
}

// condition reports whether an allow is a yes and whether it translated.
// Only a missing condition, true and false are known. Anything else is
// untranslated and counts as false as a whole, so !(x), x != y and
// true || x of something that is not translated never let anybody in.
func condition(c firestore.Expr) (yes, translated bool) {
	if c == nil {
		return true, true
	}
	if lit, ok := c.(*firestore.Lit); ok {
		b, ok := lit.Value.(bool)
		if !ok {
			return false, false
		}
		return b, true
	}
	return false, false
}

func expand(methods []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(ms ...string) {
		for _, m := range ms {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	for _, m := range methods {
		switch m {
		case "read":
			add("get", "list")
		case "write":
			add("create", "update", "delete")
		case "get", "list", "create", "update", "delete":
			add(m)
		}
	}
	return out
}

func storageSchema() string {
	return `// Generated by flyerbase rules import from Storage rules.
entity User;
entity Guest;
entity Agent;
entity Workload;
entity Folder in [Folder];
entity StorageObject in [Folder] = {
  "path": String,
  "size": Long,
  "contentType": String,
};

type StorageContext = {
  "now": datetime,
  "matches"?: Set<String>,
  "bucket"?: String,
  "listing"?: Bool,
  "replaces"?: Bool,
};

action get, list, create, update, delete appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [StorageObject],
  context: StorageContext,
};
`
}

func emitPolicies(allows []Allow, opts Options) string {
	var b strings.Builder
	b.WriteString("// Generated by `flyerbase rules import` from Storage rules.\n")
	for _, a := range allows {
		if !a.Yes || len(a.Methods) == 0 {
			continue
		}
		acts := make([]string, len(a.Methods))
		for i, m := range a.Methods {
			acts[i] = `Action::"` + m + `"`
		}
		fmt.Fprintf(&b, "\n// line %d\n@id(%q)\npermit (\n  principal,\n  action in [%s],\n  resource is StorageObject\n)\nwhen {\n  context has matches && context.matches.contains(%q)\n};\n",
			a.Line, a.ID, strings.Join(acts, ", "), a.ID)
	}
	if opts.Workloads {
		b.WriteString("\n// Firebase server SDKs bypass Security Rules; Flyerbase workloads do too.\n@id(\"st-workloads\")\npermit (principal is Workload, action, resource);\n")
	}
	if !strings.Contains(b.String(), "permit") {
		b.WriteString("\n@id(\"st-deny\")\nforbid (principal, action, resource);\n")
	}
	return b.String()
}

// WriteDir writes schema.cedarschema, policies.cedar and paths.json.
func (r *Result) WriteDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mj, err := json.MarshalIndent(r.Manifest, "", "  ")
	if err != nil {
		return err
	}
	for name, data := range map[string][]byte{
		"schema.cedarschema": []byte(r.Schema),
		"policies.cedar":     []byte(r.Policies),
		"paths.json":         append(mj, '\n'),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
