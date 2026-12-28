package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"
	cedarast "github.com/cedar-policy/cedar-go/ast"
	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// updateMask is where the Data API tells the rules which top-level fields an
// update changes.
const updateMask = "updateMask"

// askedChange is what a question says of a change, beside its four words.
type askedChange struct {
	fields   []string       // the top-level fields of an update, nil without -fields
	document map[string]any // the new document of a create, nil without -document
}

// addFields takes one -fields flag. As in the Data API's updateMask, a comma
// always ends a path, also between backticks.
func (c *askedChange) addFields(list string) error {
	for _, path := range strings.Split(list, ",") {
		segs, err := query.FieldPath(path)
		if err != nil {
			return err
		}
		if !slices.Contains(c.fields, segs[0]) {
			c.fields = append(c.fields, segs[0])
		}
	}
	return nil
}

// setDocument takes the -document flag.
func (c *askedChange) setDocument(raw string) error {
	if c.document != nil {
		return errors.New("give one document")
	}
	if err := json.Unmarshal([]byte(raw), &c.document); err != nil {
		return fmt.Errorf("want one JSON object: %w", err)
	}
	if c.document == nil {
		return errors.New("want one JSON object, not null")
	}
	return nil
}

// fits says why a question about action can't have these flags.
func (c *askedChange) fits(dir, action string) error {
	switch {
	case c.fields != nil && action != "update":
		return fmt.Errorf("-fields names what an update changes, and the action is %q", action)
	case c.document != nil && action != "create":
		return fmt.Errorf("-document is what a create makes, and the action is %q", action)
	case c.fields == nil && c.document == nil:
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, firestore.ManifestFile)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s has rules imported from Firestore (%s), which hear of a change in another way: -fields and -document don't work with them",
			dir, firestore.ManifestFile)
	}
	return nil
}

// addTo makes req the request that the Data API makes of the change. inFile
// is what the file has of the document.
func (c *askedChange) addTo(req *rules.Request, inFile rules.Loaded) {
	switch {
	case c.fields != nil:
		mask := make([]any, len(c.fields))
		for i, f := range c.fields {
			mask[i] = f
		}
		req.Context = map[string]any{updateMask: mask}
		req.Resource.Properties = inFile.Attrs
	case c.document != nil:
		req.Resource.Properties = c.document
	default:
		return
	}
	if req.Resource.Properties == nil {
		req.Resource.Properties = map[string]any{} // nil would have the engine load it
	}
	for _, p := range inFile.Parents {
		req.Resource.Parents = append(req.Resource.Parents, rules.Ref{Type: string(p.Type), ID: string(p.ID)})
	}
}

// needFields is an error if a policy whose scope takes in req looks at the
// fields that an update changes. req doesn't have them. The scopes are those of
// the request that the Data API would make: the document comes with it, so the
// engine follows its groups one step further than if it loads the document.
func needFields(rs *rules.RuleSet, loader rules.Loader, req rules.Request) error {
	doc, err := loader.Load(context.Background(), types.NewEntityUID(types.EntityType(req.Resource.Type), types.String(req.Resource.ID)))
	if err != nil {
		return err
	}
	asked := []rules.Request{req}
	if doc != nil {
		with := req
		(&askedChange{fields: []string{}}).addTo(&with, *doc)
		asked = []rules.Request{with, req}
	}
	// The engine itself says whose scope that is: it gets those policies
	// without their conditions, each as a permit.
	scopes := cedar.NewPolicySet()
	found := false
	for id, p := range rs.Policies.All() {
		if tree := (*ast.Policy)(p.AST()); looksAtFields(tree) {
			found = true
			scope := &ast.Policy{Effect: ast.EffectPermit, Principal: tree.Principal, Action: tree.Action, Resource: tree.Resource}
			scopes.Add(id, cedar.NewPolicyFromAST((*cedarast.Policy)(scope)))
		}
	}
	if !found {
		return nil
	}
	only := *rs
	only.Policies = scopes
	only.Schema = withoutFields(rs.Schema)
	e := rules.New(&only)
	e.Loader = loader
	// The answer reads less than the first of these: if something broken is in its way
	// only there, then not in the answer's.
	var d rules.Decision
	for _, r := range asked {
		if d, err = scopesOf(e, r); err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	if len(d.Reasons) == 0 {
		return nil
	}
	var names []string
	for _, r := range d.Reasons {
		names = append(names, strconv.Quote(r))
	}
	return fmt.Errorf("name the fields that the update changes with -fields: the answer depends on them, by %s", strings.Join(names, " and "))
}

// scopesOf has e decide about an update of which nobody said what it changes.
func scopesOf(e *rules.Engine, req rules.Request) (rules.Decision, error) {
	req.Context = nil
	d, err := e.Evaluate(context.Background(), req)
	if err == nil {
		return d, nil
	}
	// A schema can say that every update has the fields.
	req.Context = map[string]any{updateMask: []any{}}
	if d, again := e.Evaluate(context.Background(), req); again == nil {
		return d, nil
	}
	return d, err
}

// withoutFields is s with nothing in any document. A scope needs only which groups
// something is in, so with this the engine follows those and no other link.
func withoutFields(s *resolved.Schema) *resolved.Schema {
	out := *s
	out.Entities = maps.Clone(s.Entities)
	for name, typ := range out.Entities {
		typ.Shape = nil
		out.Entities[name] = typ
	}
	return &out
}

// looksAtFields reports whether a condition of p has context.updateMask or
// context has updateMask in it.
func looksAtFields(p *ast.Policy) bool {
	found := false
	for _, c := range p.Conditions {
		ast.Inspect(ast.NewNode(c.Body), func(n ast.IsNode) bool {
			var on ast.StrOpNode
			switch n := n.(type) {
			case ast.NodeTypeAccess:
				on = n.StrOpNode
			case ast.NodeTypeHas:
				on = n.StrOpNode
			}
			if v, ok := on.Arg.(ast.NodeTypeVariable); ok && v.Name == "context" && on.Value == types.String(updateMask) {
				found = true
			}
			return !found
		})
	}
	return found
}
