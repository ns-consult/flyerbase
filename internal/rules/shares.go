package rules

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	sast "github.com/cedar-policy/cedar-go/x/exp/schema/ast"

	"github.com/ns-consult/flyerbase/internal/share"
)

// SharedPrincipalType is the entity type of a caller from another project
// environment that a share admitted (ADR-0019). caller.Principal.Ref
// builds it.
const SharedPrincipalType = "SharedPrincipal"

// SharedActions are the actions a share grants.
var SharedActions = []string{"get", "list"}

// LoadOption changes how LoadDir builds a ruleset.
type LoadOption func(*LoadOptions)

// LoadOptions are what LoadOption sets. Err, if an option sets it, fails
// the load.
type LoadOptions struct {
	shares *share.Set
	Err    error
}

// WithShares adds the SharedPrincipal entity type and one permit per share
// to the ruleset (ADR-0019, section 2). The permits are validated with the
// ruleset's own policies, so a share whose condition names a field that
// cannot exist fails the load like any other rule. The shares are part of
// the revision, so a change to them is a new revision.
func WithShares(s *share.Set) LoadOption {
	return func(o *LoadOptions) { o.shares = s }
}

// addSharedPrincipal declares SharedPrincipal and lets it be the principal
// of the shared actions. Rulesets that declare the type themselves keep
// their declaration.
func addSharedPrincipal(s *schema.Schema) (*schema.Schema, error) {
	a := s.AST()
	if a.Entities == nil {
		a.Entities = sast.Entities{}
	}
	if _, ok := a.Entities[SharedPrincipalType]; !ok {
		a.Entities[SharedPrincipalType] = sast.Entity{Shape: sast.RecordType{
			"project": {Type: sast.String()},
			"env":     {Type: sast.String()},
			"kind":    {Type: sast.String()},
		}}
	}
	for _, name := range SharedActions {
		act, ok := a.Actions[types.String(name)]
		if !ok || act.AppliesTo == nil {
			return nil, fmt.Errorf("%w: shares need the %q action in the schema's top-level namespace", ErrInvalidRuleSet, name)
		}
		ref := sast.EntityType(SharedPrincipalType)
		found := false
		for _, p := range act.AppliesTo.Principals {
			found = found || p == ref
		}
		if !found {
			act.AppliesTo.Principals = append(act.AppliesTo.Principals, ref)
		}
		a.Actions[types.String(name)] = act
	}
	return schema.NewSchemaFromAST(a), nil
}

// sharePolicies is one permit per share: get and list on documents of the
// shared collection, for the grantee project environments and caller
// kinds it names, while it has not expired and its condition holds.
func sharePolicies(s *share.Set) (*cedar.PolicySet, []byte, error) {
	ps := cedar.NewPolicySet()
	var src strings.Builder
	for _, sh := range s.Shares {
		var to []string
		for _, g := range sh.To {
			to = append(to, fmt.Sprintf("(principal.project == %s && principal.env == %s)", strconv.Quote(g.Project), strconv.Quote(g.Env)))
		}
		kinds := sh.Principals
		if len(kinds) == 0 {
			kinds = []string{share.KindUser}
		}
		k, _ := json.Marshal(kinds)
		conds := []string{"(" + strings.Join(to, " || ") + ")", string(k) + ".contains(principal.kind)"}
		if sh.Expires != nil {
			conds = append(conds, fmt.Sprintf("context.now < datetime(%s)", strconv.Quote(sh.Expires.UTC().Format("2006-01-02T15:04:05Z"))))
		}
		if sh.When != "" {
			conds = append(conds, "("+sh.When+")")
		}
		res := "resource in Collection::" + strconv.Quote(sh.Collection)
		if sh.Type != "" {
			res = "resource is " + sh.Type + " in Collection::" + strconv.Quote(sh.Collection)
		}
		text := fmt.Sprintf("@id(%s)\npermit (\n  principal is %s,\n  action in [Action::\"get\", Action::\"list\"],\n  %s\n)\nwhen {\n  %s\n};\n",
			strconv.Quote("share:"+sh.Name), SharedPrincipalType, res, strings.Join(conds, " &&\n  "))
		p, err := cedar.NewPolicySetFromBytes("share:"+sh.Name, []byte(text))
		if err != nil {
			return nil, nil, fmt.Errorf("%w: share %q: %w", ErrInvalidRuleSet, sh.Name, err)
		}
		n := 0
		for _, pol := range p.All() {
			n++
			if n > 1 { // a `when` that closes the policy and opens another
				return nil, nil, fmt.Errorf("%w: share %q: when must be one condition", ErrInvalidRuleSet, sh.Name)
			}
			ps.Add(cedar.PolicyID("share:"+sh.Name), pol)
		}
		src.WriteString(text)
	}
	return ps, []byte(src.String()), nil
}
