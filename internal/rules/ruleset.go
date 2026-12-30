// Package rules is the Flyerbase rules engine: Cedar policies validated
// against a schema, evaluated against entities that the engine loads itself.
//
// A RuleSet is a directory with one *.cedarschema file and any number of
// *.cedar policy files, and the paths.json of an import. Its revision is a hash of their contents, so the same
// rules always have the same revision. See docs/rules.md.
package rules

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cedar-policy/cedar-go"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
	"github.com/cedar-policy/cedar-go/x/exp/schema/validate"
)

// ErrInvalidRuleSet wraps every load and validation failure.
var ErrInvalidRuleSet = errors.New("invalid ruleset")

// RuleSet is an immutable, validated set of policies and their schema.
type RuleSet struct {
	Revision string
	Policies *cedar.PolicySet
	Schema   *resolved.Schema
	// Manifest is the paths.json of a ruleset imported from Firestore Security
	// Rules, and ManifestID names it. Others have none.
	Manifest   []byte
	ManifestID string
	checker    *validate.Validator
	former     string // see Is
}

// LoadDir reads a ruleset directory and validates every policy against the
// schema. A ruleset that fails validation is never returned, so a rule that
// names a field that cannot exist fails here, at deploy time.
func LoadDir(dir string, opts ...LoadOption) (*RuleSet, error) {
	files := map[string][]byte{}
	for _, ext := range []string{"*.cedarschema", "*.cedar"} {
		paths, _ := filepath.Glob(filepath.Join(dir, ext))
		for _, p := range paths {
			src, err := os.ReadFile(p) //nolint:gosec // the directory that it was given
			if err != nil {
				return nil, err
			}
			files[filepath.Base(p)] = src
		}
	}
	return LoadFiles(dir, files, opts...)
}

// LoadFiles is LoadDir for files by name. Errors call them dir.
func LoadFiles(dir string, sources map[string][]byte, opts ...LoadOption) (*RuleSet, error) {
	var o LoadOptions
	for _, opt := range opts {
		opt(&o)
	}
	if o.Err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRuleSet, o.Err)
	}
	var schemas, files []string
	for name := range sources {
		switch filepath.Ext(name) {
		case ".cedarschema":
			schemas = append(schemas, name)
		case ".cedar":
			files = append(files, name)
		}
	}
	if len(schemas) != 1 {
		return nil, fmt.Errorf("%w: %s needs exactly one .cedarschema file, found %d", ErrInvalidRuleSet, dir, len(schemas))
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: %s has no .cedar files", ErrInvalidRuleSet, dir)
	}

	h := sha256.New()
	schemaSrc := sources[schemas[0]]
	_, _ = fmt.Fprintf(h, "schema\x00%s\x00", schemaSrc)

	var s schema.Schema
	s.SetFilename(schemas[0])
	if err := s.UnmarshalCedar(schemaSrc); err != nil {
		return nil, fmt.Errorf("%w: schema: %w", ErrInvalidRuleSet, err)
	}
	sch := &s
	var shared *cedar.PolicySet
	if o.shares != nil && len(o.shares.Shares) > 0 {
		var err error
		if sch, err = addSharedPrincipal(sch); err != nil {
			return nil, err
		}
		var src []byte
		if shared, src, err = sharePolicies(o.shares); err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintf(h, "shares\x00%s\x00", src)
	}
	rs, err := sch.Resolve()
	if err != nil {
		return nil, fmt.Errorf("%w: schema: %w", ErrInvalidRuleSet, err)
	}

	ps := cedar.NewPolicySet()
	for _, f := range files {
		src := sources[f]
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", f, src)
		fileSet, err := cedar.NewPolicySetFromBytes(f, src)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRuleSet, err)
		}
		for id, p := range fileSet.All() {
			// Prefer the @id annotation: it is stable across edits and is what
			// decision logs and reasons show.
			name := cedar.PolicyID(fmt.Sprintf("%s:%s", strings.TrimSuffix(f, ".cedar"), id))
			if v, ok := p.Annotations()["id"]; ok {
				name = cedar.PolicyID(v)
			}
			if !ps.Add(name, p) {
				return nil, fmt.Errorf("%w: duplicate policy id %q in %s", ErrInvalidRuleSet, name, f)
			}
		}
	}

	if shared != nil {
		for id, p := range shared.All() {
			if !ps.Add(id, p) {
				return nil, fmt.Errorf("%w: policy id %q is taken by a share", ErrInvalidRuleSet, id)
			}
		}
	}

	v := validate.New(rs, validate.WithStrict())
	var errs []string
	for id, p := range ps.All() {
		if err := v.Policy(string(id), (*xast.Policy)(p.AST())); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", id, err))
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, fmt.Errorf("%w: %s", ErrInvalidRuleSet, strings.Join(errs, "; "))
	}

	out := &RuleSet{
		Revision: revision(h),
		Policies: ps,
		Schema:   rs,
		checker:  validate.New(rs),
	}
	switch manifest, err := os.ReadFile(filepath.Join(dir, manifestFile)); {
	case err == nil:
		// It decides as much as the policies do: x[0:3] and x[0:4] differ only here.
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", manifestFile, manifest)
		out.former, out.Revision = out.Revision, revision(h)
		out.Manifest, out.ManifestID = manifest, ManifestID(manifest)
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	return out, nil
}

func revision(h hash.Hash) string {
	return "rs-" + hex.EncodeToString(h.Sum(nil))[:12]
}
