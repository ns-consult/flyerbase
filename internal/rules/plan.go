package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cedar-policy/cedar-go"
	cast "github.com/cedar-policy/cedar-go/ast"
	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/eval"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// PlanRequest asks which resources of a type the subject may act on, for a
// query. The resource is left unknown.
type PlanRequest struct {
	Subject      Ref            `json:"subject"`
	Action       string         `json:"action"`
	ResourceType string         `json:"resourceType"`
	Context      map[string]any `json:"context,omitempty"`
	// Parents are the entities every candidate resource is a direct member
	// of, such as Collection::"posts" for a query on that collection. With
	// them, `resource in X` scopes are decided now instead of left residual.
	Parents []Ref `json:"parents,omitempty"`
	// Unknown names context entries, such as "lookups.r0", whose value
	// depends on the resource. A policy that reads one stays residual.
	Unknown []string `json:"unknown,omitempty"`
	// Fitted says that the rules see no field whose value has another type
	// than the schema's, as an imported ruleset wants it. Else such a
	// document is an error.
	Fitted bool `json:"fitted,omitempty"`
}

// UnmarshalJSON takes unknown as names or as the values the planner used
// before, so a caller that still sends {"name":"lookups.r0"} is understood.
func (r *PlanRequest) UnmarshalJSON(b []byte) error {
	type plain PlanRequest
	var raw struct {
		plain
		Unknown json.RawMessage `json:"unknown,omitempty"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*r = PlanRequest(raw.plain)
	if len(raw.Unknown) == 0 || string(raw.Unknown) == "null" {
		return nil
	}
	var names []string
	if err := json.Unmarshal(raw.Unknown, &names); err == nil {
		r.Unknown = names
		return nil
	}
	var vals []Unknown
	if err := json.Unmarshal(raw.Unknown, &vals); err != nil {
		return err
	}
	r.Unknown = make([]string, len(vals))
	fields := map[string]any{}
	for i, u := range vals {
		r.Unknown[i] = u.Name
		if u.Field != "" {
			fields[u.Name] = u.Field
		}
	}
	if len(fields) > 0 {
		if r.Context == nil {
			r.Context = map[string]any{}
		}
		r.Context["unknownFields"] = fields
	}
	return nil
}

// PlanOutcome is the overall answer of a plan.
type PlanOutcome string

const (
	// PlanAllowAll means every resource of the type is allowed.
	PlanAllowAll PlanOutcome = "allow"
	// PlanDenyAll means no resource is allowed; reject the query. If there
	// are Permits, they might allow some, but can't be turned into a filter.
	PlanDenyAll PlanOutcome = "deny"
	// PlanConditional means the residuals must be turned into a filter.
	PlanConditional PlanOutcome = "conditional"
)

// Residual is a policy whose outcome depends on the unknown resource.
// Cedar holds the residual in Cedar syntax for display and debugging.
// Filter is the same condition over document fields, for a query engine to
// apply; when the residual cannot be expressed that way (a cross-document
// lookup, a datetime comparison), Filter is nil and Untranslatable says why.
type Residual struct {
	PolicyID       string  `json:"policyId"`
	Effect         string  `json:"effect"`
	Cedar          string  `json:"cedar"`
	Filter         *Filter `json:"filter,omitempty"`
	Untranslatable string  `json:"untranslatable,omitempty"`
	// Narrowed says what Filter leaves out: a side of an || that can't be
	// expressed, so that the policy allows more than Filter finds.
	Narrowed string `json:"narrowed,omitempty"`
}

// Plan is the result of partial evaluation.
type Plan struct {
	Outcome   PlanOutcome `json:"outcome"`
	Revision  string      `json:"rulesetRevision"`
	Permits   []Residual  `json:"permits,omitempty"`
	Forbids   []Residual  `json:"forbids,omitempty"`
	AllowedBy []string    `json:"allowedBy,omitempty"`
}

// Plan partially evaluates every policy with the resource unknown. Policies
// that cannot apply to the request are dropped; those that always apply
// decide the outcome; the rest come back as residuals.
//
// Partial evaluation in cedar-go is experimental (x/exp). A plan is only a
// way to build a filter: each returned document is still subject to normal
// evaluation by callers that need a hard guarantee.
func (e *Engine) Plan(ctx context.Context, r PlanRequest) (Plan, error) {
	rs := e.current.Load()
	p := Plan{Revision: rs.Revision}
	action := types.NewEntityUID("Action", types.String(r.Action))
	act, ok := rs.Schema.Actions[action]
	if !ok || act.AppliesTo == nil {
		return p, fmt.Errorf("%w: unknown action %q", ErrBadInput, r.Action)
	}
	if !slices.Contains(act.AppliesTo.Resources, types.EntityType(r.ResourceType)) {
		return p, fmt.Errorf("%w: action %q does not apply to %s", ErrBadInput, r.Action, r.ResourceType)
	}
	ctxMap := map[string]any{}
	for k, v := range r.Context {
		ctxMap[k] = v
	}
	unknowns := unknownValues(r)
	for _, u := range unknowns {
		// A policy asks for the part before it asks for what is in it.
		if part, _, ok := strings.Cut(u.Name, "."); ok && ctxMap[part] == nil {
			ctxMap[part] = map[string]any{}
		}
	}
	ctxMap["now"] = e.Now().UTC().Format(time.RFC3339Nano)
	var refs []types.EntityUID
	cctx, err := toRecord(act.AppliesTo.Context, ctxMap, &refs)
	if err != nil {
		return p, fmt.Errorf("%w: context: %w", ErrBadInput, err)
	}
	// What the context names is loaded, as for a decision about one document.
	given := []Ref{r.Subject}
	for _, uid := range refs {
		given = append(given, Ref{Type: string(uid.Type), ID: string(uid.ID)})
	}
	ents, err := e.entities(ctx, rs, given)
	if err != nil {
		return p, err
	}

	env := eval.Env{
		Entities:  ents,
		Principal: r.Subject.uid(),
		Action:    action,
		Resource:  eval.Variable("resource"),
		Context:   cctx,
	}
	var shape resolved.RecordType
	if def, ok := rs.Schema.Entities[types.EntityType(r.ResourceType)]; ok {
		shape = def.Shape
	}
	doc := shapeOf(shape, unknowns, r.Fitted)
	unconditionalPermit, unconditionalForbid := false, false
	for id, pol := range rs.Policies.All() {
		residual, keep := eval.PartialPolicy(env, doc.withUnknowns((*xast.Policy)(pol.AST())))
		if !keep {
			continue
		}
		residual = pinResourceType(residual, r.ResourceType)
		if residual != nil && len(r.Parents) > 0 {
			residual = pinParents(residual, r.Parents)
		}
		if residual == nil {
			continue
		}
		always := len(residual.Conditions) == 0 && isAllScope(residual)
		forbid := residual.Effect == xast.EffectForbid
		switch {
		case always && forbid:
			unconditionalForbid = true
		case always:
			unconditionalPermit = true
			p.AllowedBy = append(p.AllowedBy, string(id))
		default:
			text := strings.TrimSpace(string(cedar.NewPolicyFromAST((*cast.Policy)(residual)).MarshalCedar()))
			res := Residual{PolicyID: string(id), Effect: map[bool]string{true: "forbid", false: "permit"}[forbid], Cedar: text}
			f, lost, err := filterOf(residual, doc)
			if err != nil {
				res.Untranslatable = err.Error()
			} else {
				res.Filter = &f
			}
			if lost != nil {
				res.Narrowed = lost.Error()
			}
			if f.Const != nil && lost == nil {
				if *f.Const {
					unconditionalForbid = unconditionalForbid || forbid
					if !forbid {
						unconditionalPermit = true
						p.AllowedBy = append(p.AllowedBy, string(id))
					}
				}
				continue
			}
			if forbid {
				p.Forbids = append(p.Forbids, res)
			} else {
				p.Permits = append(p.Permits, res)
			}
		}
	}
	sortRes := func(rs []Residual) {
		slices.SortFunc(rs, func(a, b Residual) int { return strings.Compare(a.PolicyID, b.PolicyID) })
	}
	sortRes(p.Permits)
	sortRes(p.Forbids)
	slices.Sort(p.AllowedBy)

	switch {
	case unconditionalForbid:
		p = Plan{Outcome: PlanDenyAll, Revision: rs.Revision}
	case unconditionalPermit && len(p.Forbids) == 0:
		p.Outcome = PlanAllowAll
		p.Permits = nil
	case !unconditionalPermit && r.Fitted && !slices.ContainsFunc(p.Permits, func(r Residual) bool { return r.Filter != nil }):
		// What is left allows no document that a query could find. The permits
		// say why.
		p.Outcome = PlanDenyAll
	case unconditionalPermit || len(p.Permits) > 0:
		p.Outcome = PlanConditional
	default:
		p = Plan{Outcome: PlanDenyAll, Revision: rs.Revision}
	}
	return p, nil
}

// pinParents decides a `resource in X` scope when X is one of the known
// direct parents: the policy then applies to every candidate. Any other
// `in` scope is left as it is (and will not translate to a filter).
func pinParents(p *xast.Policy, parents []Ref) *xast.Policy {
	in, ok := p.Resource.(xast.ScopeTypeIn)
	if !ok {
		return p
	}
	for _, par := range parents {
		if par.uid() == in.Entity {
			cp := *p
			cp.Resource = xast.ScopeTypeAll{}
			return &cp
		}
	}
	return p
}

func isAllScope(p *xast.Policy) bool {
	_, pa := p.Principal.(xast.ScopeTypeAll)
	_, aa := p.Action.(xast.ScopeTypeAll)
	_, ra := p.Resource.(xast.ScopeTypeAll)
	return pa && aa && ra
}

// pinResourceType resolves `resource is T` scopes and conditions now that the
// resource type is known: it drops policies scoped to another type and
// removes the type test from those scoped to this one. It returns nil when
// the policy cannot apply.
func pinResourceType(p *xast.Policy, typ string) *xast.Policy {
	cp := *p
	switch s := p.Resource.(type) {
	case xast.ScopeTypeIs:
		if string(s.Type) != typ {
			return nil
		}
		cp.Resource = xast.ScopeTypeAll{}
	case xast.ScopeTypeIsIn:
		if string(s.Type) != typ {
			return nil
		}
		cp.Resource = xast.ScopeTypeIn{Entity: s.Entity}
	}
	var conds []xast.ConditionType
	for _, c := range cp.Conditions {
		body, ok := simplify(c.Body, typ)
		if !ok {
			continue
		}
		if v, isVal := body.(xast.NodeValue); isVal {
			if b, isBool := v.Value.(types.Boolean); isBool {
				truth := bool(b) == (c.Condition == xast.ConditionWhen)
				if !truth {
					return nil // condition can never hold
				}
				continue // condition always holds
			}
		}
		conds = append(conds, xast.ConditionType{Condition: c.Condition, Body: body})
	}
	cp.Conditions = conds
	return &cp
}

// simplify folds `resource is T` and boolean constants in && and || chains.
// It returns ok=false if the node is not something it understands, in which
// case the caller keeps the node unchanged.
func simplify(n xast.IsNode, typ string) (xast.IsNode, bool) {
	switch x := n.(type) {
	case xast.NodeTypeIs:
		if isResourceVar(x.Left) {
			return xast.NodeValue{Value: types.Boolean(string(x.EntityType) == typ)}, true
		}
	case xast.NodeTypeAnd:
		l, _ := simplify(x.Left, typ)
		r, _ := simplify(x.Right, typ)
		if lv, ok := boolOf(l); ok {
			if !lv {
				return xast.NodeValue{Value: types.False}, true
			}
			return r, true
		}
		if rv, ok := boolOf(r); ok {
			if !rv {
				return xast.NodeValue{Value: types.False}, true
			}
			return l, true
		}
		return xast.NodeTypeAnd{BinaryNode: xast.BinaryNode{Left: l, Right: r}}, true
	case xast.NodeTypeOr:
		l, _ := simplify(x.Left, typ)
		r, _ := simplify(x.Right, typ)
		if lv, ok := boolOf(l); ok {
			if lv {
				return xast.NodeValue{Value: types.True}, true
			}
			return r, true
		}
		if rv, ok := boolOf(r); ok {
			if rv {
				return xast.NodeValue{Value: types.True}, true
			}
			return l, true
		}
		return xast.NodeTypeOr{BinaryNode: xast.BinaryNode{Left: l, Right: r}}, true
	case xast.NodeTypeNot:
		a, _ := simplify(x.Arg, typ)
		if v, ok := boolOf(a); ok {
			return xast.NodeValue{Value: types.Boolean(!v)}, true
		}
		return xast.NodeTypeNot{UnaryNode: xast.UnaryNode{Arg: a}}, true
	}
	return n, true
}

func boolOf(n xast.IsNode) (bool, bool) {
	if v, ok := n.(xast.NodeValue); ok {
		if b, ok := v.Value.(types.Boolean); ok {
			return bool(b), true
		}
	}
	return false, false
}

// unknownValues is r.Unknown as the planner's values. A name is enough,
// and a field path for a stored value can sit in Context.
func unknownValues(r PlanRequest) []Unknown {
	fields, _ := r.Context["unknownFields"].(map[string]any)
	out := make([]Unknown, 0, len(r.Unknown))
	for _, name := range r.Unknown {
		u := Unknown{Name: name}
		if fields != nil {
			if f, ok := fields[name].(string); ok {
				u.Field = f
			}
		}
		out = append(out, u)
	}
	return out
}

func isResourceVar(n xast.IsNode) bool {
	if v, ok := n.(xast.NodeValue); ok {
		if uid, ok := v.Value.(types.EntityUID); ok {
			name, isVar := eval.ToVariable(uid)
			return isVar && name == "resource"
		}
	}
	v, isVar := n.(xast.NodeTypeVariable)
	return isVar && v.Name == "resource"
}
