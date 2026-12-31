package firestore

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// List returns the entity type and context for a query on a collection,
// such as users/alice/posts. The document id is unknown, so wildcards that
// name it stay unbound.
func (m *Manifest) List(collection string, uid string) (string, map[string]any, error) {
	return m.ListAs(collection, Op{UID: uid})
}

// ListAs is List for the caller of op (UID and Token): the values the rules
// need are worked out with their claims. op.Path is ignored.
func (m *Manifest) ListAs(collection string, op Op) (string, map[string]any, error) {
	r, err := m.PlanQuery(collection, op)
	return r.ResourceType, r.Context, err
}

// PlanQuery is the plan request for a query on a collection by the caller of op
// (UID, Token and Read): what is the same for all of its documents, and in
// Unknown what follows from the document. The caller adds who asks.
func (m *Manifest) PlanQuery(collection string, op Op) (rules.PlanRequest, error) {
	probe := strings.Trim(collection, "/") + "/\x00"
	ti, ok := m.Resolve(probe)
	if !ok {
		return rules.PlanRequest{}, fmt.Errorf("%w: %s", ErrNoMatch, collection)
	}
	params := m.Params(probe)
	unbound := map[string]bool{} // the wildcards that the document's id is in
	for k, v := range params {
		if s, _ := v.(string); strings.Contains(s, "\x00") {
			delete(params, k)
			unbound[k] = true
		}
	}
	r := m.planRequest(ti, params, unbound, op)
	if m.usesMatches() {
		r.Context["matches"] = m.matchingKeys(strings.Split(probe, "/"))
	}
	return r, nil
}

// ListDoc is ListAs for one document that a match statement covers: the
// entity type and context for a list of that document.
func (m *Manifest) ListDoc(docPath string, op Op) (string, map[string]any, error) {
	r, err := m.PlanDocument(docPath, op)
	return r.ResourceType, r.Context, err
}

// PlanDocument is PlanQuery for the one document docPath of a collection.
func (m *Manifest) PlanDocument(docPath string, op Op) (rules.PlanRequest, error) {
	path := strings.Trim(docPath, "/")
	ti, ok := m.Resolve(path)
	if !ok {
		return rules.PlanRequest{}, fmt.Errorf("%w: %s", ErrNoMatch, path)
	}
	return m.planRequest(ti, m.Params(path), nil, op), nil
}

// planRequest works out what the rules of ti read of the context. unbound are the
// wildcards that the document's id is in.
func (m *Manifest) planRequest(ti *TypeInfo, params map[string]any, unbound map[string]bool, op Op) rules.PlanRequest {
	op.Path, op.Old, op.Next, op.After = "", nil, nil, nil
	op = op.withDoubles()
	ctx := map[string]any{"params": params, "paramSizes": paramSizes(params)}
	r := rules.PlanRequest{Action: "list", ResourceType: ti.Name, Context: ctx, Fitted: true}
	unknown := func(name, why string) {
		r.Unknown = append(r.Unknown, rules.Unknown{Name: name, Why: why})
	}
	for name := range unbound {
		unknown("params."+name, "it reads the document's id")
		unknown("paramSizes."+name, "it reads the length of the document's id")
	}

	d := fromDocument{unbound: unbound, lookups: map[string]bool{}}
	for i := range m.Lookups {
		l := &m.Lookups[i]
		if !slices.Contains(ti.Lookups, l.Name) || !slices.ContainsFunc(l.Path, d.part) {
			continue
		}
		d.lookups[l.Name] = true
		why := "it looks up a document whose path has something of the document in it"
		if l.After {
			unknown("after."+l.Name, why)
			continue
		}
		unknown("lookups."+l.Name, why)
		unknown("counts."+l.Name, why)
	}
	looks, after := m.lookups(ti, params, op)
	// A list plan cannot bind the document's id. Leaving that lookup out
	// would make !exists() a no once the lookup unknowns are set aside, and
	// a query would refuse the whole list. Name none instead: the first plan
	// still treats the lookup as unknown, and the wider plan lets documents
	// through so each one can be held against the rules.
	for name := range d.lookups {
		if _, ok := looks[name]; !ok {
			looks[name] = lookupNoneID
		}
	}
	counted := m.lookupCounts(ti, looks, params, op)
	vals := m.values(ti, params, op)
	for i := range m.Values {
		vi := &m.Values[i]
		if !slices.Contains(ti.Values, vi.Name) || !d.value(vi) {
			continue
		}
		delete(vals, vi.Name)
		if p := vi.Parts; vi.Kind == "json" && len(p) == 1 && p[0].Doc == "resource" && p[0].Field != "" {
			r.Unknown = append(r.Unknown, rules.Unknown{Name: "values." + vi.Name,
				Field: rules.FieldPath(append([]string{p[0].Field}, p[0].Sub...)...)})
			continue
		}
		unknown("values."+vi.Name, "it works something out from the document")
	}
	for name, part := range map[string]map[string]any{"lookups": looks, "counts": counted, "after": after, "values": vals} {
		// The rules ask for the part before they ask for what is in it.
		if len(part) > 0 || slices.ContainsFunc(r.Unknown, func(u rules.Unknown) bool { return strings.HasPrefix(u.Name, name+".") }) {
			ctx[name] = part
		}
	}
	slices.SortFunc(r.Unknown, func(a, b rules.Unknown) int { return strings.Compare(a.Name, b.Name) })
	return r
}

// IsLookup reports whether the name of an Unknown is of a document that the rules
// look up.
func IsLookup(name string) bool {
	return strings.HasPrefix(name, "lookups.") || strings.HasPrefix(name, "counts.") || strings.HasPrefix(name, "after.")
}

// UnknownLookups are the lookups of resourceType whose path follows from the
// document, so a list plan cannot decide them up front.
func (m *Manifest) UnknownLookups(resourceType string, ctx map[string]any) []string {
	var ti *TypeInfo
	for i := range m.Types {
		if m.Types[i].Name == resourceType {
			ti = &m.Types[i]
			break
		}
	}
	if ti == nil {
		return nil
	}
	params, _ := ctx["params"].(map[string]any)
	unbound := map[string]bool{}
	for k, v := range params {
		if s, _ := v.(string); strings.Contains(s, "\x00") {
			unbound[k] = true
		}
	}
	d := fromDocument{unbound: unbound, lookups: map[string]bool{}}
	var out []string
	for i := range m.Lookups {
		l := &m.Lookups[i]
		if !slices.Contains(ti.Lookups, l.Name) || !slices.ContainsFunc(l.Path, d.part) {
			continue
		}
		d.lookups[l.Name] = true
		if l.After {
			out = append(out, "after."+l.Name)
			continue
		}
		out = append(out, "lookups."+l.Name)
		if l.counted() {
			out = append(out, "counts."+l.Name)
		}
	}
	return out
}

// fromDocument tells what follows from a document that isn't known.
type fromDocument struct {
	unbound map[string]bool
	lookups map[string]bool // whose path does
}

func (d fromDocument) part(p LookupPart) bool {
	if slices.ContainsFunc(p.Join, d.part) {
		return true
	}
	return d.unbound[p.Param] || p.Doc == "resource" || p.Lookup != "" && d.lookups[p.Lookup]
}

func (d fromDocument) value(v *ValueInfo) bool {
	if slices.ContainsFunc(v.Parts, d.part) || d.steps(v.Calc) {
		return true
	}
	if v.Key != nil && d.part(*v.Key) {
		return true
	}
	return v.List != nil && d.part(*v.List)
}

func (d fromDocument) steps(steps []CalcStep) bool {
	return slices.ContainsFunc(steps, func(s CalcStep) bool {
		return s.Part != nil && d.part(*s.Part) || d.steps(s.Default)
	})
}
