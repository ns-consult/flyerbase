// Package contract compiles Contract manifests (one declaration per data
// product, docs/contracts.md) into the small resources underneath them:
// the flyerbase-env chart values for collection types, composite indexes,
// vector specs, rules files and the surfaces a product turns on.
//
// It is a pure transform run by the CLI and CI, not a cluster controller:
// every resource it generates is chart values today, so there is nothing in
// the cluster for a controller to own (decision A5, issue #242).
package contract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/vectors"
)

// ErrInvalid wraps every contract error.
var ErrInvalid = v1alpha1.ErrInvalid

// Loaded is a contract and the directory its file references resolve in.
type Loaded struct {
	*v1alpha1.Contract
	Dir string
}

// Load reads one Contract manifest.
func Load(file string) (Loaded, error) {
	c, err := v1alpha1.LoadContract(file)
	if err != nil {
		return Loaded{}, err
	}
	return Loaded{Contract: c, Dir: filepath.Dir(file)}, nil
}

// Values is the chart values fragment the contracts generate. Merge it
// over the release's own values (helm -f values.yaml -f generated.yaml).
type Values struct {
	Data     *Data     `json:"data,omitempty"`
	Rules    *Rules    `json:"rules,omitempty"`
	Vectors  *Vectors  `json:"vectors,omitempty"`
	Modelgw  *Toggle   `json:"modelgw,omitempty"`
	Tools    *Toggle   `json:"tools,omitempty"`
	Realtime *Toggle   `json:"realtime,omitempty"`
	Archive  *Toggle   `json:"archive,omitempty"`
	Products []Product `json:"x-contracts,omitempty"`
}

// Data is the data.* values.
type Data struct {
	// Types is collection -> Cedar entity type.
	Types map[string]string `json:"types,omitempty"`
	// Indexes is firestore.indexes.json content.
	Indexes string `json:"indexes,omitempty"`
	// Governance is collection -> what the Data API stamps on its events
	// (flyerbase-data -governance).
	Governance map[string]Governance `json:"governance,omitempty"`
}

// Governance is a collection's sensitivity and purposes.
type Governance struct {
	Sensitivity string   `json:"sensitivity,omitempty"`
	Purpose     []string `json:"purpose,omitempty"`
}

// Rules is the rules.* values: file name -> Cedar policies.
type Rules struct {
	Files map[string]string `json:"files,omitempty"`
}

// Vectors is the vectors.* values.
type Vectors struct {
	Enabled bool           `json:"enabled"`
	Specs   []vectors.Spec `json:"specs"`
}

// Toggle is a component's enabled value.
type Toggle struct {
	Enabled bool `json:"enabled"`
}

// Product records what each contract declared, for people reading the
// generated values; the chart ignores it.
type Product struct {
	Name        string   `json:"name"`
	Owner       string   `json:"owner"`
	Collection  string   `json:"collection"`
	Sensitivity string   `json:"sensitivity,omitempty"`
	Purpose     []string `json:"purpose,omitempty"`
}

// Result is a compilation: the values and notes about what the contracts
// declare that no generated resource enforces yet.
type Result struct {
	Values Values
	Notes  []string
}

// YAML renders the values.
func (v Values) YAML() ([]byte, error) { return yaml.Marshal(v) }

// Compile checks the contracts together and generates their values. Two
// contracts may not claim one collection or one rules file name.
func Compile(cs []Loaded) (Result, error) {
	var (
		res     Result
		errs    []error
		types   = map[string]string{}
		gov     = map[string]Governance{}
		owners  = map[string]string{}
		files   = map[string]string{}
		indexes []index
		specs   []vectors.Spec
	)
	sorted := slices.Clone(cs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Metadata.Name < sorted[j].Metadata.Name })
	note := func(c Loaded, f string, a ...any) {
		res.Notes = append(res.Notes, "contract "+c.Metadata.Name+": "+fmt.Sprintf(f, a...))
	}
	for i, c := range sorted {
		if i > 0 && sorted[i-1].Metadata.Name == c.Metadata.Name {
			errs = append(errs, fmt.Errorf("%w: contract %s is declared twice", ErrInvalid, c.Metadata.Name))
			continue
		}
		if err := c.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		s := c.Spec
		coll := s.Storage.Collection
		if o, ok := owners[coll]; ok {
			errs = append(errs, fmt.Errorf("%w: contracts %s and %s both claim collection %s", ErrInvalid, o, c.Metadata.Name, coll))
			continue
		}
		owners[coll] = c.Metadata.Name
		res.Values.Products = append(res.Values.Products, Product{
			Name: c.Metadata.Name, Owner: s.Owner, Collection: coll,
			Sensitivity: s.Metadata.Sensitivity, Purpose: s.Metadata.Purpose,
		})

		var props map[string]bool
		if s.Schema != nil {
			p, err := loadSchema(filepath.Join(c.Dir, s.Schema.Ref))
			if err != nil {
				errs = append(errs, fmt.Errorf("%w: contract %s: spec.schema: %w", ErrInvalid, c.Metadata.Name, err))
			}
			props = p
		}
		checkField := func(where, f string) {
			top, _, _ := strings.Cut(f, ".")
			if props != nil && !props[top] {
				errs = append(errs, fmt.Errorf("%w: contract %s: %s: field %s is not in the schema", ErrInvalid, c.Metadata.Name, where, top))
			}
		}

		if s.Serving.API || s.Serving.Realtime || s.Serving.MCP || s.Serving.Search != nil {
			types[coll] = s.Storage.EntityType
		}
		if m := s.Metadata; m.Sensitivity != "" || len(m.Purpose) > 0 {
			gov[coll] = Governance{Sensitivity: m.Sensitivity, Purpose: m.Purpose}
		}
		for _, ix := range s.Storage.Indexes {
			var fields []indexField
			for _, f := range ix {
				name, dir, _ := strings.Cut(strings.TrimSpace(f), " ")
				checkField("spec.storage.indexes", name)
				order := "ASCENDING"
				if dir == "desc" {
					order = "DESCENDING"
				}
				fields = append(fields, indexField{FieldPath: name, Order: order})
			}
			indexes = append(indexes, index{CollectionGroup: coll, QueryScope: "COLLECTION", Fields: fields})
		}
		if q := s.Serving.Search; q != nil {
			for _, f := range q.Fields {
				checkField("spec.serving.search.fields", f)
			}
			spec := vectors.Spec{Collection: coll, Fields: q.Fields, Model: q.Model, Dimensions: q.Dimensions}
			if err := spec.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("%w: contract %s: spec.serving.search: %w", ErrInvalid, c.Metadata.Name, err))
			}
			specs = append(specs, spec)
		}
		if s.Serving.MCP {
			res.Values.Tools = &Toggle{Enabled: true}
		}
		if s.Serving.Realtime {
			res.Values.Realtime = &Toggle{Enabled: true}
		}
		if s.Serving.Analytics {
			res.Values.Archive = &Toggle{Enabled: true}
		}
		if r := s.Governance.Rules; r != "" {
			b, err := os.ReadFile(filepath.Join(c.Dir, r))
			name := filepath.Base(r)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%w: contract %s: spec.governance.rules: %w", ErrInvalid, c.Metadata.Name, err))
			case filepath.Ext(name) != ".cedar":
				errs = append(errs, fmt.Errorf("%w: contract %s: spec.governance.rules must be a .cedar file", ErrInvalid, c.Metadata.Name))
			case files[name] != "":
				errs = append(errs, fmt.Errorf("%w: contract %s: rules file name %s is used by another contract", ErrInvalid, c.Metadata.Name, name))
			default:
				files[name] = string(b)
			}
		}

		if s.Events.Retention != "" || s.Events.Replay {
			note(c, "spec.events (replay, retention) is recorded but not enforced: the commit log keeps every event")
		}
		if s.Governance.Lineage != "" || s.Governance.Audit != "" {
			note(c, "spec.governance lineage and audit are recorded but not enforced yet")
		}
		if len(s.Share) > 0 {
			note(c, "spec.share is reserved for federation and generates nothing yet")
		}
	}
	if err := errors.Join(errs...); err != nil {
		return Result{}, err
	}

	if len(types) > 0 || len(indexes) > 0 || len(gov) > 0 {
		res.Values.Data = &Data{Types: types}
		if len(gov) > 0 {
			res.Values.Data.Governance = gov
		}
	}
	if len(indexes) > 0 {
		b, _ := json.MarshalIndent(map[string]any{"indexes": indexes}, "", "  ")
		// The Data API reads it with query.ParseIndexes; refuse what it would.
		if _, err := query.ParseIndexes(strings.NewReader(string(b))); err != nil {
			return Result{}, err
		}
		res.Values.Data.Indexes = string(b) + "\n"
	}
	if len(files) > 0 {
		res.Values.Rules = &Rules{Files: files}
	}
	if len(specs) > 0 {
		res.Values.Vectors = &Vectors{Enabled: true, Specs: specs}
		// Search embeds through the gateway, which serves the specs' models.
		res.Values.Modelgw = &Toggle{Enabled: true}
	}
	return res, nil
}

// index and indexField are an entry of firestore.indexes.json.
type index struct {
	CollectionGroup string       `json:"collectionGroup"`
	QueryScope      string       `json:"queryScope"`
	Fields          []indexField `json:"fields"`
}

type indexField struct {
	FieldPath string `json:"fieldPath"`
	Order     string `json:"order"`
}

// loadSchema reads a JSON Schema file and returns its top-level property
// names, or nil when it declares none.
func loadSchema(file string) (map[string]bool, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if _, err := s.Resolve(nil); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(s.Properties) == 0 {
		return nil, nil
	}
	props := map[string]bool{}
	for k := range s.Properties {
		props[k] = true
	}
	return props, nil
}

// LoadPaths reads every Contract manifest in the given files and
// directories (walked; YAML and JSON files of other kinds, Helm templates
// and node_modules skipped).
func LoadPaths(paths ...string) ([]Loaded, error) {
	var out []Loaded
	for _, p := range paths {
		err := filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == "templates" {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(f) {
			case ".yaml", ".yml", ".json":
			default:
				return nil
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			var tm v1alpha1.TypeMeta
			if bytes.Contains(b, []byte("{{")) || yaml.Unmarshal(b, &tm) != nil || tm.Kind != "Contract" {
				return nil
			}
			c, err := Load(f)
			if err != nil {
				return err
			}
			out = append(out, c)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
