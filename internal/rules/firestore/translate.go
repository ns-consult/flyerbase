package firestore

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// Options tune a translation.
type Options struct {
	// Source names the rules file in comments and the report.
	Source string
	// Workloads permits Flyerbase workloads everything, as Firebase's server
	// SDKs bypass Security Rules.
	Workloads bool
	// DelegatedAgents lets an agent acting for a user do what the rules let
	// that user do. The Data API evaluates the user too, so this never
	// widens anything (docs/rules.md, "Agents").
	DelegatedAgents bool
}

// DefaultOptions match Firebase: server code bypasses the rules, and an
// agent acting for a user gets that user's access.
func DefaultOptions() Options {
	return Options{Source: "firestore.rules", Workloads: true, DelegatedAgents: true}
}

// Result is a translated ruleset.
type Result struct {
	Schema   string
	Policies string
	Manifest *Manifest
	Report   *Report
}

// Translate parses and translates a firestore.rules source.
func Translate(src string, opts Options) (*Result, error) {
	f, err := Parse(src)
	if err != nil {
		return nil, err
	}
	return TranslateFile(f, opts)
}

type rule struct {
	allow *Allow
	tmpl  Template
	sc    *scope
}

type scope struct {
	parent *scope
	funcs  map[string]*Func
	wild   map[string]bool
	rec    map[string]bool // =** wildcards
	dbVar  string
}

func (s *scope) fn(name string) (*Func, *scope) {
	for c := s; c != nil; c = c.parent {
		if f, ok := c.funcs[name]; ok {
			return f, c
		}
	}
	return nil, nil
}

func (s *scope) isWild(name string) bool {
	for c := s; c != nil; c = c.parent {
		if c.wild[name] {
			return true
		}
	}
	return false
}

func (s *scope) isRecursive(name string) bool {
	for c := s; c != nil; c = c.parent {
		if c.rec[name] {
			return true
		}
	}
	return false
}

func (s *scope) db() string {
	for c := s; c != nil; c = c.parent {
		if c.dbVar != "" {
			return c.dbVar
		}
	}
	return ""
}

type entityType struct {
	Name   string
	Tmpl   Template
	Fields *Type
	// Lookups the type's policies read, by name.
	lookups map[string]bool
	// Fields whose size() the rules read, from __sizes__.
	sizes map[string]bool
	// Fields whose toSet().size() the rules read, from __distinct__.
	distinct map[string]bool
	// Fields that the rules count in a document that get() finds.
	counted map[string]bool
	// Fields, at any depth, that the rules compare with a text, by valuePath.
	texts map[string][]string
	// Values the type's policies read, by name.
	values map[string]bool
}

type lookup struct {
	Name  string
	Type  *entityType
	Parts []LookupPart
	// After is a getAfter() or existsAfter() target: the document as it
	// will be once the request's writes are done.
	After bool
	// depth is how many documents a chain of get() looks up, counting this
	// one. A chain of more than five stays untranslated.
	depth int
	// Fields whose size() and toSet().size() the rules read, from
	// context.counts.
	sizes, distinct map[string]bool
}

type translator struct {
	opts Options
	// listing is set while a rule that covers list is translated: the
	// enforcement point plans a query before it has any document, so
	// context.values can't stand for a document's fields there.
	listing bool
	// inPath is set while a get() or exists() path segment is translated,
	// so a joined text may use stored document fields.
	inPath bool
	infer  bool
	types  map[string]*entityType
	byKey  map[string]*entityType
	token  *Type
	params map[string]bool
	// Wildcards whose size() the rules read.
	paramSizes map[string]bool
	lookups    map[string]*lookup // by key
	looked     []*lookup
	// Texts the enforcement point works out (context.values), by key.
	values  map[string]*ValueInfo
	valued  []*ValueInfo
	rules   []rule
	matches map[string]Template
	issues  map[string]Issue
	report  *Report

	cur          *entityType
	depth        int
	untranslated int
	usesMatches  bool
	usesDiff     bool
	// intoDoc tells whether the value that is translated looks into resource
	// (resource.data or resource.id), however deep inside it.
	intoDoc bool
	// emitted are the policies of the allow statements.
	emitted []emittedPolicy
	// partial are the allow statements of which something isn't translated.
	partial map[int]bool
	// negated tells whether the opposite of the condition is what counts.
	negated bool
	// line is that of the allow statement that is translated.
	line int
	// pickDepth is set while a side of `c ? a : b` is used, so a kind that
	// Firestore refuses is a no rather than an untranslated rule.
	pickDepth int
	// elements are the types of what anyList looks for, by the list.
	elements  map[string]map[string]bool
	listTypes map[string]*Type
	// plain is set while a list is searched as Cedar does it.
	plain bool
	// fallibleBool keeps an error in a yes-or-no, so `==` and `!=` of it
	// stay a no, as when that yes-or-no is a side of a choice.
	fallibleBool bool
}

type bail struct{ msg string }

func fail(format string, args ...any) { panic(bail{fmt.Sprintf(format, args...)}) }

// TranslateFile translates a parsed rules file.
func TranslateFile(f *File, opts Options) (*Result, error) {
	t := &translator{
		opts: opts, types: map[string]*entityType{}, byKey: map[string]*entityType{},
		token: tRecord(), params: map[string]bool{}, paramSizes: map[string]bool{}, lookups: map[string]*lookup{},
		values: map[string]*ValueInfo{}, matches: map[string]Template{}, elements: map[string]map[string]bool{}, listTypes: map[string]*Type{}, issues: map[string]Issue{},
		report: &Report{Source: opts.Source},
	}
	if f.Version != "2" && strings.Contains(fmtFile(f), "=**") {
		t.issue(1, SevApprox, "rules_version is not '2': recursive wildcards are read with version 2 semantics (zero or more segments)")
	}
	for _, s := range f.Services {
		if s.Name != "cloud.firestore" {
			t.issue(s.Line, SevSkipped, "service %s is not translated; only cloud.firestore is", s.Name)
			continue
		}
		t.collect(s.Body, nil, &scope{})
	}
	if len(t.rules) == 0 {
		return nil, fmt.Errorf("no allow statements for cloud.firestore found")
	}
	// Types: one per match template, including leading and trailing recursive
	// wildcards so a rule such as /{path=**}/items/{item} covers every depth.
	for _, r := range t.rules {
		if len(r.tmpl) > 0 {
			t.typeFor(r.tmpl)
		}
	}

	// Pass 1 infers attribute types; pass 2 writes policies with them.
	static := map[string]Issue{}
	for k, v := range t.issues {
		static[k] = v
	}
	t.infer = true
	for known := 0; known < len(t.types); {
		// A document that get() finds can be of a new type, whose fields the
		// rules before it haven't seen.
		known = len(t.types)
		t.emitAll()
	}
	t.settleLists()
	for _, et := range t.types {
		et.Fields.settle()
	}
	t.token.settle()
	t.infer = false
	t.issues = static
	for _, et := range t.types {
		et.lookups = map[string]bool{}
		et.values = map[string]bool{}
	}
	policies := t.emitAll()
	t.pruneValues(policies)
	// Claims that only the enforcement point reads (context.values) stay
	// out of the principal's token, so a claim of another type is no error.
	for name := range t.token.Fields {
		if !mentions(policies, attr("principal.token", name)) && !mentions(policies, has("principal.token", name)) {
			delete(t.token.Fields, name)
		}
	}
	// So do the fields of a document that get() finds if the enforcement point
	// only counts or compares them: a list with values of several types is no error then.
	code := withoutComments(policies)
	for _, et := range t.types {
		uncounted := code
		for name := range et.counted {
			for _, rec := range []string{sizesAttr, distinctAttr} {
				uncounted = strings.ReplaceAll(uncounted, attr(rec, name), rec)
				uncounted = strings.ReplaceAll(uncounted, has(rec, name), rec)
			}
			if !t.readBy(uncounted, et, name) {
				delete(et.Fields.Fields, name)
			}
		}
	}

	schema := t.schema()
	policies = t.onlyValid(policies, schema)
	res := &Result{Policies: policies, Schema: schema, Manifest: t.manifest(), Report: t.report}
	for _, is := range t.issues {
		res.Report.Issues = append(res.Report.Issues, is)
	}
	sort.Slice(res.Report.Issues, func(i, j int) bool {
		a, b := res.Report.Issues[i], res.Report.Issues[j]
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Msg < b.Msg
	})
	return res, nil
}

func (t *translator) issue(line int, sev, format string, args ...any) {
	if t.infer {
		return
	}
	is := Issue{Line: line, Severity: sev, Msg: fmt.Sprintf(format, args...)}
	t.issues[fmt.Sprintf("%d\x00%s\x00%s", is.Line, is.Severity, is.Msg)] = is
}

func (t *translator) collect(b *Block, prefix Template, parent *scope) {
	sc := &scope{parent: parent, funcs: map[string]*Func{}, wild: map[string]bool{}}
	for _, f := range b.Funcs {
		sc.funcs[f.Name] = f
	}
	for _, m := range b.Matches {
		inner := &scope{parent: sc, wild: map[string]bool{}, funcs: map[string]*Func{}}
		path := append(append(Template{}, prefix...), m.Path...)
		for _, s := range m.Path {
			if s.Var != "" {
				inner.wild[s.Var] = true
			}
			if s.Recursive {
				if inner.rec == nil {
					inner.rec = map[string]bool{}
				}
				inner.rec[s.Var] = true
			}
		}
		// Strip /databases/{db}/documents.
		if len(prefix) == 0 && len(path) >= 3 && path[0].Lit == "databases" && path[1].Var != "" && path[2].Lit == "documents" {
			inner.dbVar = path[1].Var
			delete(inner.wild, path[1].Var)
			path = path[3:]
		} else if len(prefix) == 0 {
			t.issue(m.Line, SevSkipped, "match %s is not under /databases/{database}/documents", Template(m.Path))
			continue
		}
		t.collectMatch(m, path, inner)
	}
}

func (t *translator) collectMatch(m *Match, path Template, sc *scope) {
	for _, f := range m.Body.Funcs {
		sc.funcs[f.Name] = f
	}
	if len(path) > 0 {
		t.matches[path.String()] = path
		for _, a := range m.Body.Allows {
			t.rules = append(t.rules, rule{allow: a, tmpl: path, sc: sc})
		}
	} else if len(m.Body.Allows) > 0 {
		t.issue(m.Line, SevSkipped, "allow directly under /databases/{database}/documents matches no document")
	}
	for _, sub := range m.Body.Matches {
		inner := &scope{parent: sc, wild: map[string]bool{}, funcs: map[string]*Func{}}
		for _, s := range sub.Path {
			if s.Var != "" {
				inner.wild[s.Var] = true
			}
			if s.Recursive {
				if inner.rec == nil {
					inner.rec = map[string]bool{}
				}
				inner.rec[s.Var] = true
			}
		}
		t.collectMatch(sub, append(append(Template{}, path...), sub.Path...), inner)
	}
}

// reservedType are names that the schema already uses, or that Cedar keeps
// for its own types: a collection named so gets a number.
var reservedType = map[string]bool{
	"User": true, "Guest": true, "Agent": true, "Workload": true, "Collection": true, "Action": true,
	"FirestoreContext": true, "Bool": true, "Boolean": true, "Long": true, "String": true, "Set": true,
	"Record": true, "Entity": true, "Extension": true, "Datetime": true, "Decimal": true, "Duration": true, "Ipaddr": true,
}

func (t *translator) typeFor(tmpl Template) *entityType {
	if et, ok := t.byKey[tmpl.key()]; ok {
		return et
	}
	name := typeName(tmpl)
	for i := 2; t.types[name] != nil || reservedType[name]; i++ {
		name = fmt.Sprintf("%s%d", typeName(tmpl), i)
	}
	et := &entityType{Name: name, Tmpl: tmpl, Fields: tRecord(), lookups: map[string]bool{}, sizes: map[string]bool{}, distinct: map[string]bool{}, counted: map[string]bool{}, texts: map[string][]string{}, values: map[string]bool{}}
	t.types[name] = et
	t.byKey[tmpl.key()] = et
	return et
}

func (t *translator) sortedTypes() []*entityType {
	out := make([]*entityType, 0, len(t.types))
	for _, et := range t.types {
		out = append(out, et)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var methodActions = map[string][]string{
	"read": {"get", "list"}, "write": {"create", "update", "delete"},
	"get": {"get"}, "list": {"list"}, "create": {"create"}, "update": {"update"}, "delete": {"delete"},
}

var actionOrder = []string{"get", "list", "create", "update", "delete"}

func (t *translator) emitAll() string {
	var b strings.Builder
	src := t.opts.Source
	fmt.Fprintf(&b, "// Generated by `flyerbase rules import` from %s.\n// Edit the rules file and import again rather than editing this file.\n", src)
	rep := t.report
	*rep = Report{Source: src}
	t.emitted, t.partial = nil, map[int]bool{}
	ids := map[string]int{}
	for _, r := range t.rules {
		a := r.allow
		rep.Allows++
		acts := map[string]bool{}
		for _, m := range a.Methods {
			as, ok := methodActions[m]
			if !ok {
				t.issue(a.Line, SevUntranslated, "unknown method %q", m)
				continue
			}
			for _, x := range as {
				acts[x] = true
			}
		}
		var actList []string
		for _, x := range actionOrder {
			if acts[x] {
				actList = append(actList, `Action::"`+x+`"`)
			}
		}
		if len(actList) == 0 {
			rep.Dropped++
			continue
		}
		before := t.untranslated
		t.listing, t.line = acts["list"], a.Line
		emitted, covered := 0, 0
		for _, et := range t.sortedTypes() {
			cs, ok := covers(r.tmpl, et.Tmpl)
			needMatch := false
			if ok && len(cs) > 0 && r.tmpl.recursives() > 1 {
				// The constraints are of one way to split the path; there can be more.
				cs, ok = nil, false
			}
			if !ok {
				if !overlaps(r.tmpl, et.Tmpl) {
					continue
				}
				needMatch = true
			}
			covered++
			t.cur = et
			cond := "true"
			if a.Cond != nil {
				cond = t.cond(a.Cond, &env{sc: r.sc}, false)
			}
			var guards []string
			if needMatch {
				t.usesMatches = true
				guards = append(guards, "context has matches", "context.matches.contains("+cedarString(r.tmpl.key())+")")
			}
			for _, c := range cs {
				t.params[c.Var] = true
				p := attr("context.params", c.Var)
				guards = append(guards, "context has params", has("context.params", c.Var), p+" == "+cedarString(c.Lit))
			}
			cond = and(append(guards, cond)...)
			if cond == "false" {
				continue
			}
			id := fmt.Sprintf("fs-L%d-%s", a.Line, et.Name)
			ids[id]++
			if n := ids[id]; n > 1 {
				id = fmt.Sprintf("%s-%d", id, n)
			}
			at := b.Len()
			fmt.Fprintf(&b, "\n// %s:%d (match /%s): %s\n", src, a.Line, r.tmpl, a.Src)
			fmt.Fprintf(&b, "@id(%s)\npermit (\n  principal,\n  action in [%s],\n  resource is %s\n)", cedarString(id), strings.Join(actList, ", "), et.Name)
			if cond != "true" {
				fmt.Fprintf(&b, "\nwhen {\n  %s\n}", cond)
			}
			b.WriteString(";\n")
			t.emitted = append(t.emitted, emittedPolicy{rep.Allows, a.Line, b.String()[at:]})
			emitted++
		}
		if covered == 0 {
			t.issue(a.Line, SevSkipped, "match /%s covers no document type", r.tmpl)
		}
		switch {
		case emitted == 0 && (t.untranslated > before || covered == 0):
			rep.Dropped++
		case emitted == 0:
			rep.Translated++ // allow ... if false: nothing to permit
		case t.untranslated > before:
			rep.Partial++
			t.partial[rep.Allows] = true
		default:
			rep.Translated++
		}
	}
	if t.opts.Workloads {
		b.WriteString("\n// Firebase server SDKs bypass Security Rules; Flyerbase workloads do too.\n@id(\"fs-workloads\")\npermit (principal is Workload, action, resource);\n")
	}
	if t.opts.DelegatedAgents {
		b.WriteString("\n// An agent acting for a user gets that user's access: the user is\n// evaluated as well, so this never widens it.\n@id(\"fs-delegated-agents\")\npermit (principal is Agent, action, resource)\nwhen { principal has onBehalfOf };\n")
	}
	return b.String()
}

// and joins conditions, folding constants.
func and(xs ...string) string {
	var out []string
	for _, x := range xs {
		switch x {
		case "true", "":
			continue
		case "false":
			return "false"
		}
		out = append(out, x)
	}
	if len(out) == 0 {
		return "true"
	}
	if len(out) == 1 {
		return out[0]
	}
	return strings.Join(out, " && ")
}

func or(x, y string) string {
	switch {
	case x == "true" || y == "true":
		return "true"
	case x == "false":
		return y
	case y == "false":
		return x
	}
	// The brackets around the whole keep an && that joins it from binding
	// tighter: a && (b || c) must not read as (a && b) || c.
	return "((" + x + ") || (" + y + "))"
}

type thunk struct {
	e   Expr
	env *env
}

type env struct {
	sc     *scope
	vars   map[string]thunk
	parent *env // the env of the function's caller
}

func (en *env) lookup(name string) (thunk, bool) {
	th, ok := en.vars[name]
	return th, ok
}

// cond translates a boolean expression so that an error, which denies in
// Firestore, reads as false. Negation is pushed down to the atoms, where
// guards and errors are handled.
func (t *translator) cond(e Expr, en *env, neg bool) string {
	switch x := e.(type) {
	case *Binary:
		if x.Op == "&&" || x.Op == "||" {
			l, r := t.cond(x.X, en, neg), t.cond(x.Y, en, neg)
			if (x.Op == "&&") != neg {
				return paren(and(l, r))
			}
			return or(l, r)
		}
	case *Unary:
		if x.Op == "!" {
			return t.cond(x.X, en, !neg)
		}
	case *Lit:
		if b, ok := x.Value.(bool); ok {
			return strconv.FormatBool(b != neg)
		}
	case *Ternary:
		c, nc := t.cond(x.C, en, false), t.cond(x.C, en, true)
		return or(paren(and(c, t.cond(x.T, en, neg))), paren(and(nc, t.cond(x.F, en, neg))))
	case *Ident:
		if th, ok := en.lookup(x.Name); ok {
			return t.cond(th.e, th.env, neg)
		}
	case *Call:
		if id, ok := x.Fn.(*Ident); ok {
			if f, def := en.sc.fn(id.Name); f != nil {
				inner, ok := t.inline(f, def, x, en)
				if ok {
					t.depth++
					defer func() { t.depth-- }()
					return t.cond(f.Return, inner, neg)
				}
			}
		}
	}
	return t.atom(e, en, neg)
}

func paren(s string) string {
	if s == "true" || s == "false" || !strings.Contains(s, " ") {
		return s
	}
	return "(" + s + ")"
}

func (t *translator) inline(f *Func, def *scope, c *Call, en *env) (*env, bool) {
	if t.depth > 20 {
		t.issue(c.L, SevUntranslated, "function %s: calls nest deeper than 20", f.Name)
		return nil, false
	}
	if len(c.Args) != len(f.Params) {
		t.issue(c.L, SevUntranslated, "function %s takes %d arguments, called with %d", f.Name, len(f.Params), len(c.Args))
		return nil, false
	}
	inner := &env{sc: def, vars: map[string]thunk{}, parent: en}
	for i, p := range f.Params {
		inner.vars[p] = thunk{c.Args[i], en}
	}
	for _, l := range f.Lets {
		inner.vars[l.Name] = thunk{l.Value, &env{sc: def, vars: cloneVars(inner.vars), parent: en}}
	}
	return inner, true
}

func cloneVars(m map[string]thunk) map[string]thunk {
	out := make(map[string]thunk, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// atom translates one non-logical boolean expression. Anything it cannot
// translate becomes false, which narrows access and is reported.
func (t *translator) atom(e Expr, en *env, neg bool) (out string) {
	defer func() {
		if r := recover(); r != nil {
			b, ok := r.(bail)
			if !ok {
				panic(r)
			}
			t.issue(e.line(), SevUntranslated, "%s (treated as false)", b.msg)
			t.untranslated++
			out = "false"
		}
	}()
	t.negated = neg
	v := t.val(e, en)
	if v.k == kPick || v.k == kError {
		return whole(t.pickAsBool(v), neg)
	}
	if v.k == kGetVal {
		v = t.askBool("flag", v)
	}
	if v.k != kExpr {
		fail("not a boolean: %s", v.describe())
	}
	if !unify(v.t, tBool(), t.infer) {
		fail("not a boolean: %s", v.t)
	}
	return whole(v, neg)
}

// resourceThere is true when the stored document is there. A list only
// ever sees documents that are there, so a list does not ask __keys__:
// query filters match stored documents, which have no such field.
const resourceThere = `(action == Action::"list" || resource has __keys__)`

const notList = `action != Action::"list"`

// whole is a boolean value with its guards, negated if neg. A value with
// its own negated form (neg) carries its guards inside both forms.
// Looking into a missing resource is an error, so both sides are a no.
func whole(v *val, neg bool) string {
	var out string
	if neg && v.neg != "" {
		out = paren(v.neg)
	} else {
		body := v.cedar
		if neg {
			body = "!" + paren(body)
		}
		out = paren(and(append(append([]string{}, v.guards...), body)...))
	}
	if v.needsDoc {
		out = paren(and(resourceThere, out))
	}
	return out
}

// withNeeds marks v as looking into resource when any of xs does.
func withNeeds(v *val, xs ...*val) *val {
	if v == nil {
		return v
	}
	for _, x := range xs {
		if x != nil && x.needsDoc {
			v.needsDoc = true
			return v
		}
	}
	return v
}

// boolPair is a boolean whose negation is not its plain opposite, as when
// an error (false) is possible on both sides.
func boolPair(pos, neg string) *val {
	v := expr(paren(pos), tBool())
	v.neg = paren(neg)
	return v
}

type kind int

const (
	kExpr kind = iota
	kNull
	kRequest
	kAuth
	kQuery
	kMethod
	kResource
	kReqResource
	kPath
	kGet
	kDiff
	kNS
	kSize
	kChoice
	kSplit
	kWild    // a =** wildcard, which is a path and no text
	kLiteral // a list or map of the rules file that only == and != read
	kPick
	kError
	kGetVal // a map.get() that the enforcement point works out, in operand
)

// val is a translated value. A kExpr carries Cedar text, its type and the
// guards (has tests) that must hold for it to evaluate without error.
type val struct {
	k      kind
	cedar  string
	t      *Type
	guards []string

	// Document roots: resource.data, request.resource.data, get().data.
	docRoot    string // "resource", "next" or "lookup"
	keys       string
	keysGuards []string

	// For fields: the guards of the parent, and the presence test.
	parentGuards []string
	presence     string

	// For path segments in get() and exists(), and parts of values.
	param    string
	authUID  bool
	docField *LookupPart
	claim    string
	// inLook is the name of a top-level field of the document that look finds.
	inLook string
	// distinct marks a list that toSet() made a set.
	distinct bool
	// set marks the fields that diff() finds, which are a set too.
	set bool
	// count is the size() of a kSize as a number, if there is one.
	count *val
	// deep is a field or claim below the top level, for values.
	deep *LookupPart
	str  *string
	// neg is the negated form of a boolean, guards included, when it is not
	// the plain opposite.
	neg string
	// A kChoice is `c ? value : null` or `c ? null : value`: pick holds when
	// the value is chosen, null when null is.
	pick, null string
	choice     *val
	// A kPick is `c ? a : b`: pickIf holds when a is chosen, pickElse when b is.
	pickIf, pickElse string
	pickT, pickF     *val
	// computed marks a text from context.values, which only == and !=
	// may compare.
	computed bool
	// joined marks a computed text joined with +, which only a part of
	// the path may be compared with.
	joined    bool
	joinParts []LookupPart

	look  *lookup
	parts []LookupPart
	// pathPart is a map.get() that can stand in a get() or exists() path.
	pathPart *LookupPart
	ns       string
	durLit   string
	// keySet marks a keys() result: keys are unique and sorted, so set
	// equality is list equality.
	keySet bool
	// empty is the list [], which Cedar cannot write in a policy.
	empty bool
	// lookField is a field of a get() document, for matches(), trim() and the
	// numbers that the enforcement point works out.
	lookField *LookupPart
	// num is a number in the rules file, an int64 or a rules.Double.
	num any
	// calc is how the enforcement point works a number out, if it isn't a
	// document field, a claim or num.
	calc []CalcStep
	// split is what split() of a text gives, as the step that reads a whole
	// number from one part.
	split *CalcStep
	// form is Cedar text for a number that a map's get() reads.
	form *numberForm
	// trimmed is a trim() result, whose size() and matches() the
	// enforcement point works out.
	trimmed bool
	formSrc *LookupPart
	// trimSize is trim().size(), a Long the enforcement point counts.
	trimSize bool
	// operand is v as the enforcement point compares it, where that doesn't
	// follow from the rest.
	operand *Operand
	// counted is a size() whose count is always used, also for size() == 0:
	// Cedar has no list to ask isEmpty() of.
	counted bool
	// tokenRoot is request.auth.token as a whole.
	tokenRoot bool
	// of is the field alone, if v is map.get() with a default that Cedar has no form for.
	of *val
	// needsDoc is set when the value looks into resource: resource.data,
	// resource.id, or a field of them. A missing document makes that an
	// error, so the condition is a no even under !.
	needsDoc bool
	// dyn is a map lookup whose key is known at request time.
	dyn *pickInfo
	// listLit is a list of literals, encoded as listLits for `in`.
	listLit  bool
	listLits []string
}

func (v *val) describe() string {
	switch v.k {
	case kNull:
		return "null"
	case kRequest:
		return "request"
	case kAuth:
		return "request.auth"
	case kResource:
		return "resource"
	case kReqResource:
		return "request.resource"
	case kPath:
		return "a path"
	case kGet:
		return "a get() result"
	case kDiff:
		return "a map diff"
	case kNS:
		return v.ns
	case kSize:
		return "size()"
	case kChoice:
		return "a conditional value"
	case kPick:
		return "a choice of two values"
	case kError:
		return "an unreadable value"
	case kSplit:
		return "a part of split()"
	case kGetVal:
		if isEntry(v) {
			return "an entry of a list"
		}
		return "what get() with a default gives"
	case kWild:
		return "the =** wildcard " + v.param + ", which is a path"
	}
	return v.cedar
}

// source is where the enforcement point finds the value of v, for a
// value it works out: nil when v is not a path part, a top-level document
// field, request.auth.uid, a top-level claim or a text literal.
func (v *val) source() *LookupPart {
	switch {
	case v.k != kExpr || v.computed:
		return nil
	case v.param != "":
		return &LookupPart{Param: v.param}
	case v.deep != nil:
		p := *v.deep
		p.Sub = append([]string{}, p.Sub...)
		return &p
	case v.authUID:
		return &LookupPart{Auth: "uid"}
	case v.docField != nil:
		p := *v.docField
		return &p
	case v.claim != "":
		return &LookupPart{Claim: v.claim}
	case v.str != nil:
		return &LookupPart{Lit: *v.str}
	}
	return nil
}

// formSource is the text matches() and trim() read: a path part, a
// document field, a get() field, a claim or request.auth.uid. A trim()
// result keeps the same source; ranges and joined texts are refused.
func (v *val) formSource() *LookupPart {
	if v.trimmed && v.formSrc != nil {
		p := *v.formSrc
		p.Sub = append([]string{}, p.Sub...)
		return &p
	}
	return v.textSource()
}

// textSource is where the enforcement point finds v: a path part, a document's
// field, one of a get() document, a claim or request.auth.uid. It is nil for
// anything else.
func (v *val) textSource() *LookupPart {
	if v.computed {
		return nil
	}
	if v.lookField != nil {
		p := *v.lookField
		p.Sub = append([]string{}, p.Sub...)
		return &p
	}
	return v.source()
}

// plain refuses values from context.values where something other than a
// comparison by == or != would read them.
func plain(what string, vs ...*val) {
	for _, v := range vs {
		if v.computed {
			fail("%s of a range or a joined text: only == and != are translated", what)
		}
	}
}

func intLit(e Expr) (*int, bool) {
	neg := false
	if u, ok := e.(*Unary); ok && u.Op == "-" {
		neg, e = true, u.X
	}
	switch x := e.(type) {
	case nil:
		return nil, !neg
	case *Lit:
		if n, ok := x.Value.(int64); ok {
			i := int(n)
			if neg {
				i = -i
			}
			return &i, true
		}
	}
	return nil, false
}

// isText tells whether v is a text whatever the request is, such as a part of the
// path, a text in the rules or request.auth.uid.
func isText(v *val) bool {
	return v.k == kExpr && (v.param != "" || v.str != nil || v.authUID)
}

// maxJoin is how many parts a joined text may have.
const maxJoin = 8

// join translates a + b + ... that joins texts, nil when it adds numbers.
// The enforcement point joins them (context.values); a part that is
// missing or not a text leaves the value out, so the rule says no.
func (t *translator) join(b *Binary, en *env, force bool) *val {
	type part struct {
		e  Expr
		en *env
	}
	var flat []part
	var walk func(Expr, *env)
	walk = func(e Expr, en *env) {
		if x, xen, ok := t.plusOf(e, en); ok {
			walk(x.X, xen)
			walk(x.Y, xen)
			return
		}
		flat = append(flat, part{e, en})
	}
	walk(b, en)
	vals := make([]*val, len(flat))
	text := false
	for i, p := range flat {
		vals[i] = t.val(p.e, p.en)
		if v := vals[i]; v.k == kExpr && (v.str != nil || v.t.Kind == "String") {
			text = true
		}
	}
	if !text && !force {
		return nil
	}
	parts := make([]LookupPart, 0, len(vals))
	for _, v := range vals {
		if v.joined {
			// A joined text from a function or a let: its own parts.
			parts = append(parts, v.joinParts...)
			continue
		}
		if v.k == kWild {
			fail("joining the =** wildcard %s, which is a path", v.param)
		}
		src := v.source()
		storedOK := t.inPath && src != nil && src.Doc == "resource"
		if src == nil || (src.Field != "" && src.Doc != "request" && !storedOK) {
			fail("joining %s: only texts, request.auth.uid, claims, parts of the path and top-level fields of the new document are joined", v.describe())
		}
		if !unify(v.t, tString(), t.infer) {
			fail("joining %s: only texts are joined", v.t)
		}
		parts = append(parts, *src)
	}
	if len(parts) > maxJoin {
		fail("joining %d parts: up to eight parts are translated", len(parts))
	}
	v := t.value(ValueInfo{Kind: "join", Parts: parts})
	v.joined, v.joinParts = true, parts
	return v
}

// plusOf finds the a + b that e is, also through a let or a function
// call, with the env its parts are read in.
func (t *translator) plusOf(e Expr, en *env) (*Binary, *env, bool) {
	e, en = t.behind(e, en)
	b, ok := e.(*Binary)
	return b, en, ok && b.Op == "+"
}

// behind is what e stands for where it is the name of a let or a parameter, or
// calls a function of the rules, with the env that it is read in.
func (t *translator) behind(e Expr, en *env) (Expr, *env) {
	for range 20 {
		switch x := e.(type) {
		case *Ident:
			th, ok := en.lookup(x.Name)
			if !ok {
				return e, en
			}
			e, en = th.e, th.env
		case *Call:
			id, ok := x.Fn.(*Ident)
			if !ok {
				return e, en
			}
			f, def := en.sc.fn(id.Name)
			if f == nil {
				return e, en
			}
			inner, ok := t.inline(f, def, x, en)
			if !ok {
				return e, en
			}
			e, en = f.Return, inner
		default:
			return e, en
		}
	}
	return e, en
}

// value asks the enforcement point to work out a text for the rules.
func (t *translator) value(vi ValueInfo) *val {
	var key strings.Builder
	fmt.Fprintf(&key, "%s|", vi.Kind)
	for _, n := range []*int{vi.Start, vi.End} {
		if n == nil {
			key.WriteString("-|")
		} else {
			fmt.Fprintf(&key, "%d|", *n)
		}
	}
	for _, p := range vi.Parts {
		fmt.Fprintf(&key, "%q|%s|%s|%s|%s|%s|%s|%t|%q/", p.Lit, p.Param, p.Auth, p.Claim, p.Field, p.Doc, p.Lookup, p.After, p.Sub)
	}
	fmt.Fprintf(&key, "%s|%t|%s|%s", vi.Pat, vi.Trim, calcKey(vi.Calc)+sidesKey(vi.Sides), pickKey(vi))
	d, ok := t.values[key.String()]
	if !ok {
		vi.Name = fmt.Sprintf("v%d", len(t.valued))
		d = &vi
		t.values[key.String()] = d
		t.valued = append(t.valued, d)
	}
	t.cur.values[d.Name] = true
	typ := tString()
	switch d.Kind {
	case "match", "equal", "flag", "within", "hasAny", "hasAll", "hasOnly":
		typ = tBool()
	case "trimSize", "size", "listSize", "distinct":
		typ = tLong()
	case "keys", "keysOf":
		typ = tSet(tString())
	case "calc", "number", "pickNum":
		typ = tNumber()
	case "date":
		typ = tDatetime()
	case "duration":
		typ = tDuration()
	case "pickIn", "pickWithin", "pickMatch":
		typ = tBool()
	}
	v := expr("context.values."+d.Name, typ, []string{"context has values", "context.values has " + d.Name})
	v.computed, v.calc = d.Calc == nil, d.Calc
	switch d.Kind {
	case "pick", "pickKind", "pickNum", "pickIn", "pickWithin", "pickMatch", "enc":
		v.computed = false
	}
	if d.Kind == "trim" {
		v.trimmed = true
	}
	if d.Kind == "trimSize" {
		v.trimSize = true
	}
	if d.Kind == "size" || d.Kind == "keys" {
		// These are a count and a set of names, not a worked-out text:
		// size() is ordered and keys() is used with hasOnly and in.
		v.computed = false
		if d.Kind == "keys" {
			v.keySet = true
		}
		if d.Kind == "size" && len(d.Parts) == 1 {
			p := d.Parts[0]
			v.calc = []CalcStep{{Op: "size", Part: &p}}
		}
	}
	return v
}

func expr(cedar string, t *Type, guards ...[]string) *val {
	v := &val{k: kExpr, cedar: cedar, t: t}
	for _, g := range guards {
		v.guards = appendGuards(v.guards, g...)
	}
	return v
}

func appendGuards(gs []string, more ...string) []string {
	out := append([]string{}, gs...)
outer:
	for _, m := range more {
		for _, g := range out {
			if g == m {
				continue outer
			}
		}
		out = append(out, m)
	}
	return out
}

// val translates an expression to a value, and marks it if working it out
// looks into resource. A condition inside it asks for the document itself, so
// that `c ? resource.data.a : null` stays a value where c is false.
func (t *translator) val(e Expr, en *env) *val {
	outside := t.intoDoc
	t.intoDoc = false
	v := t.valOf(e, en)
	switch x := e.(type) {
	case *Ternary:
		t.intoDoc = false
	case *Unary:
		t.intoDoc = t.intoDoc && x.Op != "!"
	case *Binary:
		t.intoDoc = t.intoDoc && x.Op != "&&" && x.Op != "||"
	}
	if v.k == kPick || v.k == kChoice || v.k == kError {
		// Each side keeps its own needsDoc; the unpicked side must not
		// make a missing resource fail the choice.
		t.intoDoc = false
	} else {
		v.needsDoc = v.needsDoc || t.intoDoc
	}
	t.intoDoc = t.intoDoc || outside
	return v
}

func (t *translator) valOf(e Expr, en *env) *val {
	switch x := e.(type) {
	case *Lit:
		switch v := x.Value.(type) {
		case string:
			s := v
			return &val{k: kExpr, cedar: cedarString(v), t: tString(), str: &s}
		case int64:
			return numLit(v)
		case float64:
			return numLit(rules.Double(v))
		case bool:
			b := expr(strconv.FormatBool(v), tBool())
			b.operand = &Operand{Kind: "bool", Bool: v}
			return b
		case nil:
			return &val{k: kNull}
		}
	case *Ident:
		return t.ident(x, en)
	case *ListLit:
		elem := &Type{}
		var parts []string
		var guards []string
		var elems []*val
		// Cedar has no list of values of several types, of maps or of null.
		mixed := ""
		operand := &Operand{Kind: "list"}
		for _, el := range x.Elems {
			v := t.val(el, en)
			if v.dyn != nil {
				// Its text in context.values says the kind too, as in "\"a\"".
				fail("a list with a value whose key is only known when the request comes")
			}
			if o := t.operandOf(v); o == nil {
				operand = nil
			} else if operand != nil {
				operand.Items = append(operand.Items, *o)
			}
			if v.set || v.distinct {
				fail("a list with a set in it")
			}
			elems = append(elems, v)
			if operand != nil && (mixed != "" || v.k != kExpr) {
				mixed = "a list with " + v.describe()
				continue
			}
			if v.k != kExpr {
				fail("list element is %s", v.describe())
			}
			plain("a list", v)
			if elem.Kind == "" && v.t.Kind != "" {
				elem = v.t
			} else if !unify(v.t, elem, t.infer) {
				if mixed = fmt.Sprintf("a list that mixes %s and %s", elem, v.t); operand != nil {
					continue
				}
				fail("%s", mixed)
			}
			if v.t.numeric() {
				elem = tNumber()
				f := formOf(v)
				parts, guards = append(parts, f.parts), appendGuards(guards, f.guards...)
				continue
			}
			parts = append(parts, v.cedar)
			guards = appendGuards(guards, v.guards...)
		}
		if mixed != "" {
			if operand == nil {
				fail("%s", mixed)
			}
			lv := literal(mixed, operand)
			if lits, ok := literalEncodings(elems); ok {
				lv.listLit, lv.listLits = true, lits
			}
			return lv
		}
		if len(parts) == 0 {
			// Cedar forbids [] in a policy. Uses of an empty list fold away.
			v := expr("[]", tSet(elem), guards)
			v.empty = true
			v.operand = operand
			return v
		}
		l := expr("["+strings.Join(parts, ", ")+"]", tSet(elem), guards)
		l.operand = operand
		if lits, ok := literalEncodings(elems); ok {
			l.listLit, l.listLits = true, lits
		}
		return l
	case *Slice:
		base := t.val(x.X, en)
		src := base.source()
		if src == nil || base.str != nil {
			fail("a range of %s: only ranges of a path part, a document field, request.auth.uid or a claim are translated", base.describe())
		}
		if !unify(base.t, tString(), t.infer) {
			fail("a range of %s: only ranges of a text are translated", base.t)
		}
		lo, ok1 := intLit(x.Lo)
		hi, ok2 := intLit(x.Hi)
		if !ok1 || !ok2 {
			fail("a range with a computed start or end")
		}
		return t.value(ValueInfo{Kind: "cut", Parts: []LookupPart{*src}, Start: lo, End: hi})
	case *MapLit:
		return t.mapLit(x, en)
	case *Member:
		return t.member(t.val(x.X, en), x.Name)
	case *Index:
		base := t.val(x.X, en)
		if t.isLast(x, base, en) {
			return t.entryAt(base, GetOp{Entry: true, Last: true})
		}
		i := t.val(x.Index, en)
		if n, ok := i.num.(int64); ok {
			if base.k == kSplit {
				return t.splitPart(base, n)
			}
			return t.entryAt(base, GetOp{Entry: true, At: n})
		}
		if i.t != nil && i.t.numeric() {
			fail("index with a computed position")
		}
		if i.str != nil {
			return t.member(base, *i.str)
		}
		if v := t.pickIndex(base, i, nil); v != nil {
			return v
		}
		fail("index with a computed key")
	case *Unary:
		if x.Op == "!" {
			if t.fallibleBool {
				return boolPair(t.cond(x.X, en, true), t.cond(x.X, en, false))
			}
			return expr(paren(t.cond(x.X, en, true)), tBool())
		}
		v := t.val(x.X, en)
		if v.k != kExpr || !unify(v.t, tLong(), t.infer) {
			fail("negating %s", v.describe())
		}
		if v.durLit != "" {
			d := strings.TrimPrefix(v.durLit, "-")
			if d == v.durLit {
				d = "-" + d
			}
			return &val{k: kExpr, cedar: `duration("` + d + `")`, t: tDuration(), durLit: d}
		}
		switch n := v.num.(type) {
		case int64:
			return numLit(-n)
		case rules.Double:
			return numLit(-n)
		}
		if v.t.Kind != "Long" {
			return t.calculate("neg", v)
		}
		return expr("-"+paren(v.cedar), tLong(), v.guards)
	case *Binary:
		switch x.Op {
		case "&&", "||":
			if t.fallibleBool {
				return boolPair(t.cond(x, en, false), t.cond(x, en, true))
			}
			return expr(paren(t.cond(x, en, false)), tBool())
		case "==", "!=":
			// A text compared with a + b joins texts, also when the parts' types
			// aren't known yet.
			if b, ben, ok := t.plusOf(x.X, en); ok {
				if yv := t.val(x.Y, en); isText(yv) {
					if v := t.join(b, ben, true); v != nil {
						return t.compare(v, yv, x.Op)
					}
				}
			}
			if b, ben, ok := t.plusOf(x.Y, en); ok {
				if xv := t.val(x.X, en); isText(xv) {
					if v := t.join(b, ben, true); v != nil {
						return t.compare(xv, v, x.Op)
					}
				}
			}
			return t.compare(t.val(x.X, en), t.val(x.Y, en), x.Op)
		case "<", "<=", ">", ">=":
			return t.order(t.val(x.X, en), t.val(x.Y, en), x.Op)
		case "in":
			return t.in(t.val(x.X, en), t.val(x.Y, en))
		case "is":
			if l, ok := x.Y.(*Lit); ok && l.Value == nil {
				return t.is(t.val(x.X, en), "null")
			}
			id, ok := x.Y.(*Ident)
			if !ok {
				fail("is needs a type name")
			}
			return t.is(t.val(x.X, en), id.Name)
		case "+", "-", "*":
			if x.Op == "+" {
				if v := t.join(x, en, t.inPath); v != nil {
					return v
				}
			}
			return t.arith(t.val(x.X, en), t.val(x.Y, en), x.Op)
		}
		fail("operator %s is not translated", x.Op)
	case *Ternary:
		oldFallible := t.fallibleBool
		t.fallibleBool = true
		tv := t.val(x.T, en)
		fv := t.val(x.F, en)
		t.fallibleBool = oldFallible
		c, nc := t.cond(x.C, en, false), t.cond(x.C, en, true)
		switch {
		case tv.k == kNull && fv.k == kExpr && !fv.computed:
			return &val{k: kChoice, pick: nc, null: c, choice: fv}
		case fv.k == kNull && tv.k == kExpr && !tv.computed:
			return &val{k: kChoice, pick: c, null: nc, choice: tv}
		case tv.k == kNull || fv.k == kNull:
			fail("conditional expression that is not a boolean, nor a value or null")
		}
		return t.pickOf(c, nc, tv, fv)
	case *PathLit:
		return t.path(x, en)
	case *Call:
		return t.call(x, en)
	}
	fail("expression is not translated")
	return nil
}

var namespaces = map[string]bool{"duration": true, "timestamp": true, "math": true, "hashing": true, "latlng": true, "string": true, "int": true, "float": true, "bool": true, "path": true, "debug": true, "get": true, "exists": true, "getAfter": true, "existsAfter": true}

func (t *translator) ident(x *Ident, en *env) *val {
	if th, ok := en.lookup(x.Name); ok {
		return t.val(th.e, th.env)
	}
	if en.sc.isWild(x.Name) {
		if en.sc.isRecursive(x.Name) {
			return &val{k: kWild, param: x.Name, t: &Type{Kind: "path"}}
		}
		t.params[x.Name] = true
		v := expr(attr("context.params", x.Name), tString(), []string{"context has params", has("context.params", x.Name)})
		v.param = x.Name
		return v
	}
	switch x.Name {
	case "request":
		return &val{k: kRequest}
	case "resource":
		return &val{k: kResource}
	}
	if x.Name == en.sc.db() {
		fail("the database wildcard %s is only translated inside paths", x.Name)
	}
	if namespaces[x.Name] {
		return &val{k: kNS, ns: x.Name}
	}
	fail("unknown name %s", x.Name)
	return nil
}

func (t *translator) docRoot(which string) *val {
	switch which {
	case "resource":
		t.intoDoc = true
		return &val{k: kExpr, cedar: "resource", t: t.cur.Fields, docRoot: which,
			keys: "resource.__keys__", keysGuards: []string{"resource has __keys__"}}
	case "next":
		return &val{k: kExpr, cedar: "resource.__next__", t: t.cur.Fields, docRoot: which,
			guards: []string{"resource has __next__"}, keys: "resource.__next__.__keys__",
			keysGuards: []string{"resource has __next__", "resource.__next__ has __keys__"}}
	}
	return nil
}

func (t *translator) member(x *val, name string) *val {
	if x.k == kPick {
		return t.mapPick(x, func(v *val) *val { return t.member(v, name) })
	}
	if x.k == kError {
		return x
	}
	if x.dyn != nil {
		return t.pickMember(x, name)
	}
	if isEntry(x) {
		return x.then(GetOp{Field: name})
	}
	if x.t != nil && x.t.Kind == "DynMap" {
		s := name
		if v := t.pickIndex(x, &val{k: kExpr, cedar: cedarString(name), t: tString(), str: &s}, nil); v != nil {
			return v
		}
	}
	switch x.k {
	case kRequest:
		switch name {
		case "auth":
			return &val{k: kAuth}
		case "time":
			return expr("context.now", tDatetime())
		case "resource":
			return &val{k: kReqResource}
		case "method":
			return &val{k: kMethod}
		case "query":
			return &val{k: kQuery}
		}
		fail("request.%s is not translated", name)
	case kAuth:
		g := []string{"principal is User"}
		switch name {
		case "uid":
			v := expr("principal.uid", tString(), g, []string{"principal has uid"})
			v.authUID = true
			return v
		case "token":
			v := expr("principal.token", t.token, g, []string{"principal has token"})
			v.tokenRoot = true
			return v
		}
		fail("request.auth.%s is not translated", name)
	case kQuery:
		if name == "limit" {
			return expr("context.limit", tLong(), []string{"context has limit"})
		}
		if name == "offset" {
			return expr("context.offset", tLong(), []string{"context has offset"})
		}
		fail("request.query.%s is not translated", name)
	case kResource, kReqResource:
		switch name {
		case "data":
			if x.k == kResource {
				return t.docRoot("resource")
			}
			return t.docRoot("next")
		case "id":
			t.params["__id__"] = true
			v := expr("context.params.__id__", tString(), []string{"context has params", "context.params has __id__"})
			v.param = "__id__"
			t.intoDoc = t.intoDoc || x.k == kResource
			return v
		}
		fail("resource.%s is not translated", name)
	case kGet:
		if name == "data" && x.look.After {
			c := "context.after." + x.look.Name
			return (&val{k: kExpr, cedar: c + ".data", t: x.look.Type.Fields, docRoot: "lookup", look: x.look,
				guards: appendGuards(x.guards, "context has after", "context.after has "+x.look.Name, c+" has data")}).withKeys()
		}
		if name == "data" {
			c := "context.lookups." + x.look.Name
			return (&val{k: kExpr, cedar: c, t: x.look.Type.Fields, docRoot: "lookup", look: x.look,
				guards: appendGuards(x.guards, "context has lookups", "context.lookups has "+x.look.Name)}).withKeys()
		}
		fail("get().%s is not translated", name)
	case kNS:
		return &val{k: kNS, ns: x.ns + "." + name}
	case kExpr:
		if !unify(x.t, tRecord(), t.infer) {
			if t.pickDepth > 0 {
				return errVal()
			}
			fail("%s is not a map", x.cedar)
		}
		slot := x.t.field(name)
		v := expr(attr(x.cedar, name), slot, x.guards, []string{has(x.cedar, name)})
		v.parentGuards = x.guards
		v.presence = has(x.cedar, name)
		if x.cedar == "principal.token" {
			v.claim = name
		}
		var base *LookupPart
		switch {
		case x.deep != nil:
			base = x.deep
		case x.docField != nil:
			base = x.docField
		case x.claim != "":
			base = &LookupPart{Claim: x.claim}
		}
		if base != nil {
			d := *base
			d.Sub = append(append([]string{}, base.Sub...), name)
			v.deep = &d
		}
		if x.keys != "" {
			// Root fields: presence through __keys__, which works whatever
			// the value's type.
			v.parentGuards = x.keysGuards
			v.presence = x.keys + ".contains(" + cedarString(name) + ")"
		}
		if x.docRoot == "resource" || x.docRoot == "next" {
			doc := x.docRoot
			if doc == "next" {
				doc = "request"
			}
			v.docField = &LookupPart{Field: name, Doc: doc}
		}
		if x.lookField != nil {
			d := *x.lookField
			d.Sub = append(append([]string{}, x.lookField.Sub...), name)
			v.lookField = &d
			v.look = x.look
		} else if x.docRoot == "lookup" && x.look != nil {
			v.lookField = &LookupPart{Lookup: x.look.Name, Field: name, After: x.look.After}
			v.look, v.inLook = x.look, name
		}
		return v
	}
	fail("%s.%s is not translated", x.describe(), name)
	return nil
}

func (t *translator) compare(x, y *val, op string) *val {
	if gets(x, y) {
		return t.compareGet(x, y, op)
	}
	if isPick(x) || isPick(y) || t.pickDepth > 0 {
		return withNeeds(t.comparePick(x, y, op), x, y)
	}
	return withNeeds(t.compareValue(x, y, op), x, y)
}

// compareWild compares a =** wildcard. Its value is a path, so it never equals a
// text, however alike the two look.
func compareWild(w, o *val, op string) *val {
	switch {
	case o.k == kNull || o.k == kExpr && !o.computed && (o.str != nil || o.authUID || o.param != ""):
	case o.k == kWild && o.param == w.param:
		op = map[string]string{"==": "!=", "!=": "=="}[op]
	default:
		fail("comparing %s with %s", w.describe(), o.describe())
	}
	if op == "==" {
		return boolPair("false", and(o.guards...))
	}
	return boolPair(and(o.guards...), "false")
}

func (t *translator) compareValue(x, y *val, op string) *val {
	if x.k == kWild {
		return compareWild(x, y, op)
	}
	if y.k == kWild {
		return compareWild(y, x, op)
	}
	if x.dyn != nil || y.dyn != nil {
		return t.compareKeyed(x, y, op)
	}
	if x.computed || y.computed {
		o := y
		if y.computed {
			o = x
		}
		if o.k != kExpr {
			fail("a range or a joined text compared with %s", o.describe())
		}
		if (x.joined || y.joined) && o.param == "" {
			fail("a joined text compared with %s: only a part of the path is", o.describe())
		}
		if (x.trimmed || y.trimmed || x.trimSize || y.trimSize) && !x.joined && !y.joined {
			return t.compareForm(x, y, op)
		}
	}
	if x.k == kChoice || y.k == kChoice {
		return t.compareChoice(x, y, op)
	}
	if x.k == kNull {
		x, y = y, x
	}
	if y.empty {
		x, y = y, x
	}
	if x.empty && y.keySet {
		return t.askList("hasOnly", y, x).negatedIf(op == "!=")
	}
	if v := t.equalSides(x, y, op); v != nil {
		return v
	}
	if x.k == kMethod || y.k == kMethod {
		if y.k == kMethod {
			x, y = y, x
		}
		if y.str == nil || methodActions[*y.str] == nil {
			fail("request.method compared with something other than a method name")
		}
		var parts []string
		for _, a := range methodActions[*y.str] {
			parts = append(parts, `action == Action::"`+a+`"`)
		}
		c := strings.Join(parts, " || ")
		if op == "!=" {
			c = "!" + paren(c)
		}
		return expr(paren(c), tBool())
	}
	if y.k == kNull && x.k == kExpr && x.str == nil {
		if isNull, nonNull, ok := t.nullable(x); ok {
			if op == "==" {
				return boolPair(isNull, nonNull)
			}
			return boolPair(nonNull, isNull)
		}
	}
	if y.k == kNull && x.calc != nil && x.t.Kind != "Long" {
		// What is worked out is never null, and nothing if that fails.
		if op == "==" {
			return boolPair("false", and(x.guards...))
		}
		return boolPair(and(x.guards...), "false")
	}
	if y.k == kNull {
		var present string
		var guards []string
		switch {
		case x.k == kNull:
			present = "false"
		case x.param != "":
			// A part of the path is a text, but a query doesn't have them all.
			return map[bool]*val{true: boolPair("false", and(x.guards...)), false: boolPair(and(x.guards...), "false")}[op == "=="]
		case x.k == kAuth:
			present = "principal is User"
		case x.k == kResource:
			// On get of a missing document and on create, resource is null.
			present = resourceThere
		case x.docRoot == "resource":
			// resource.data is a map when the document is there, never null.
			// When it is missing, looking into resource is an error.
			if op == "==" {
				return boolPair("false", resourceThere)
			}
			return boolPair(resourceThere, "false")
		case x.k == kReqResource || x.docRoot == "next":
			present = "resource has __next__"
		case x.k == kGet:
			if x.look.After {
				ready, found := t.existsAfterParts(x.look)
				g := appendGuards(x.guards, ready)
				if op == "==" {
					return boolPair(and(append(g, "!("+found+")")...), and(append(g, found)...))
				}
				return boolPair(and(append(g, found)...), and(append(g, "!("+found+")")...))
			}
			ready, found := t.existsParts(x.look)
			if op == "==" {
				return boolPair(and(ready, "!("+found+")"), and(ready, found))
			}
			return boolPair(and(ready, found), and(ready, "!("+found+")"))
		case x.k == kExpr && x.presence != "":
			present, guards = x.presence, x.parentGuards
		case x.k == kExpr && len(x.guards) > 0:
			present = and(x.guards...)
		case x.k == kExpr:
			present = "true"
		default:
			fail("%s compared with null", x.describe())
		}
		if op == "==" {
			present = "!" + paren(present)
		}
		return expr(paren(present), tBool(), guards)
	}
	if x.k == kSize || y.k == kSize {
		return t.sizeCmp(x, y, op)
	}
	if x.k != kExpr || y.k != kExpr {
		fail("comparing %s with %s", x.describe(), y.describe())
	}
	t.unifyPair(x, y)
	if x.t.Kind == "Bool" && (x.neg != "" || y.neg != "") {
		return compareBools(x, y, op)
	}
	if (x.t.Kind == "Set" && (!x.keySet || !y.keySet)) || x.t.Kind == "Record" {
		fail("comparing whole lists or maps")
	}
	var v *val
	if fractional(x, y) {
		v = compareNumbers(x, y, op)
	} else {
		v = expr("("+x.cedar+" "+op+" "+y.cedar+")", tBool(), x.guards, y.guards)
	}
	for _, p := range [][2]*val{{x, y}, {y, x}} {
		if c, o := p[0], p[1]; isClaim(c) && !isClaim(o) && (o.docField == nil && o.deep == nil) {
			if fractional(x, y) {
				return t.compareClaim(c, o, compareNumbers(x, y, "=="), compareNumbers(x, y, "!="), op)
			}
			eq := expr("("+x.cedar+" == "+y.cedar+")", tBool(), x.guards, y.guards)
			ne := expr("("+x.cedar+" != "+y.cedar+")", tBool(), x.guards, y.guards)
			return t.compareClaim(c, o, eq, ne, op)
		}
	}
	if oneKind(x) != oneKind(y) || anyKind(x) && anyKind(y) && fractional(x, y) {
		// A field and a text or the like: one of another kind, also null, isn't
		// equal to it, where a missing one fails.
		eq, ne := *v, *v
		if fractional(x, y) {
			eq, ne = *compareNumbers(x, y, "=="), *compareNumbers(x, y, "!=")
		} else {
			eq.cedar, ne.cedar = "("+x.cedar+" == "+y.cedar+")", "("+x.cedar+" != "+y.cedar+")"
		}
		t.markText(x, y)
		eqForm, neForm := whole(&eq, false), t.unlike(x, y, whole(&ne, false))
		if op == "==" {
			return boolPair(eqForm, neForm)
		}
		return boolPair(neForm, eqForm)
	}
	return v
}

// compareForm compares a trim() text or trim().size() with the other side.
// A missing or non-text source leaves the value out, so both == and !=
// (and both sides of an order) say no.
func (t *translator) compareForm(x, y *val, op string) *val {
	if x.k != kExpr || y.k != kExpr {
		fail("comparing %s with %s", x.describe(), y.describe())
	}
	t.unifyPair(x, y)
	if fractional(x, y) {
		return compareNumbers(x, y, op)
	}
	g := and(append(append([]string{}, x.guards...), y.guards...)...)
	pos := and(g, "("+x.cedar+" "+op+" "+y.cedar+")")
	flip := map[string]string{"==": "!=", "!=": "==", "<": ">=", "<=": ">", ">": "<=", ">=": "<"}
	negOp, ok := flip[op]
	if !ok {
		fail("comparing trim() with %s", op)
	}
	neg := and(g, "("+x.cedar+" "+negOp+" "+y.cedar+")")
	return boolPair(pos, neg)
}

// jsonOf asks the enforcement point to encode a top-level document field
// or a top-level claim (context.values), so that its type and null can be
// told: false for anything else.
func (t *translator) jsonOf(v *val) (*val, bool) {
	p, ok := fieldPart(v)
	if !ok {
		return nil, false
	}
	return t.value(ValueInfo{Kind: "json", Parts: []LookupPart{p}}), true
}

// fieldPart is where the enforcement point finds a document field or a
// claim, at any depth.
func fieldPart(v *val) (LookupPart, bool) {
	switch {
	case v.computed || v.k != kExpr:
		return LookupPart{}, false
	case v.deep != nil:
		p := *v.deep
		p.Sub = append([]string{}, p.Sub...)
		return p, true
	case v.docField != nil:
		return *v.docField, true
	case v.claim != "":
		return LookupPart{Claim: v.claim}, true
	}
	return LookupPart{}, false
}

// mentions tells whether text holds s as a whole name: principal.token.team
// is not in principal.token.teamWord.
// withoutComments is Cedar text without the lines that hold the rules file's
// own words.
func withoutComments(text string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(text, "\n"), func(l string) bool { return strings.HasPrefix(l, "//") }), "\n")
}

func mentions(text, s string) bool {
	for i := 0; ; {
		j := strings.Index(text[i:], s)
		if j < 0 {
			return false
		}
		end := i + j + len(s)
		if end == len(text) || !isNameChar(text[end]) {
			return true
		}
		i = i + j + 1
	}
}

func isNameChar(c byte) bool {
	return c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func isClaim(v *val) bool {
	p, ok := fieldPart(v)
	return ok && p.Claim != ""
}

// nullable tells whether a top-level document field or a top-level claim
// is null, and whether it is there and not null, from context.values that
// the enforcement point works out. A missing one is neither, so a
// comparison with it fails, as in Firestore.
func (t *translator) nullable(v *val) (isNull, nonNull string, ok bool) {
	p, ok := fieldPart(v)
	if !ok {
		return "", "", false
	}
	n := t.value(ValueInfo{Kind: "json", Parts: []LookupPart{p}})
	g := and(n.guards...)
	return and(g, n.cedar+` == "null"`), and(g, n.cedar+` != "null"`), true
}

// compareChoice compares with `c ? value : null`: only the side that c
// picks counts, and an error on it, or in c, is a no for == and != alike.
func (t *translator) compareChoice(x, y *val, op string) *val {
	if x.k == kChoice {
		x, y = y, x
	}
	if x.k == kChoice {
		fail("comparing two conditional values")
	}
	rv := t.compare(x, y.choice, op)
	rn := t.compare(x, &val{k: kNull}, op)
	pos := or(paren(and(y.pick, whole(rv, false))), paren(and(y.null, whole(rn, false))))
	neg := or(paren(and(y.pick, whole(rv, true))), paren(and(y.null, whole(rn, true))))
	return boolPair(pos, neg)
}

func (t *translator) unifyPair(x, y *val) {
	if t.infer {
		if x.t.Kind == "" {
			unify(x.t, y.t, true)
		} else {
			unify(y.t, x.t, true)
		}
		return
	}
	if x.t.String() != y.t.String() && (!x.t.numeric() || !y.t.numeric()) {
		fail("comparing %s with %s", x.t, y.t)
	}
}

func (t *translator) sizeCmp(x, y *val, op string) *val {
	flip := map[string]string{"<": ">", "<=": ">=", ">": "<", ">=": "<=", "==": "==", "!=": "!="}
	if y.k == kSize {
		x, y = y, x
		op = flip[op]
	}
	if x.count != nil && (x.counted || y.k == kSize || !emptiness(y, op)) {
		x = x.count
		if y.count != nil {
			y = y.count
		}
		if y.k != kSize {
			if op == "==" || op == "!=" {
				return t.compare(x, y, op)
			}
			return t.order(x, y, op)
		}
	}
	if x.k != kSize {
		fail("size() compared with a size() that Cedar cannot count")
	}
	n, err := strconv.ParseInt(y.cedar, 10, 64)
	if err != nil || y.t.Kind != "Long" {
		fail("size() compared with something other than a number")
	}
	empty := x.cedar + ".isEmpty()"
	if x.cedar == "" {
		empty = "true"
	}
	switch {
	case (op == "==" && n == 0) || (op == "<" && n == 1) || (op == "<=" && n == 0):
		return expr(empty, tBool(), x.guards)
	case (op == "!=" && n == 0) || (op == ">" && n == 0) || (op == ">=" && n == 1):
		if empty == "true" {
			return expr("false", tBool(), x.guards)
		}
		return expr("!"+empty, tBool(), x.guards)
	}
	fail("Cedar cannot count a list's elements (size() %s %d)", op, n)
	return nil
}

// emptiness tells whether size() op n only asks if there is anything.
func emptiness(n *val, op string) bool {
	if n.k != kExpr {
		return false
	}
	return n.cedar == "0" && op != "<" && op != ">=" || n.cedar == "1" && (op == "<" || op == ">=")
}

func (t *translator) order(x, y *val, op string) *val {
	x, y = t.getNum(x), t.getNum(y)
	if isPick(x) || isPick(y) || t.pickDepth > 0 {
		return withNeeds(t.orderPick(x, y, op), x, y)
	}
	return t.orderValue(x, y, op)
}

func (t *translator) orderValue(x, y *val, op string) *val {
	if x.k == kSize || y.k == kSize {
		return t.sizeCmp(x, y, op)
	}
	if x.trimSize || y.trimSize {
		return t.compareForm(x, y, op)
	}
	if x.dyn != nil || y.dyn != nil {
		return t.orderKeyed(x, y, op)
	}
	if x.k != kExpr || y.k != kExpr {
		fail("ordering %s and %s", x.describe(), y.describe())
	}
	plain("ordering", x, y)
	if t.infer && x.t.Kind == "" && y.t.Kind == "" {
		unify(x.t, tLong(), true)
	}
	t.unifyPair(x, y)
	if fractional(x, y) {
		return compareNumbers(x, y, op)
	}
	switch x.t.Kind {
	case "Long", "datetime", "duration":
	case "":
	default:
		fail("Cedar cannot order %s values", x.t)
	}
	return expr("("+x.cedar+" "+op+" "+y.cedar+")", tBool(), x.guards, y.guards)
}

func (t *translator) in(x, y *val) *val {
	if gets(x, y) {
		return t.askBool("within", x, y)
	}
	if isPick(x) || isPick(y) || y.k == kChoice || y.k == kNull || t.pickDepth > 0 {
		return withNeeds(t.inPick(x, y), x, y)
	}
	return t.inValue(x, y)
}

func (t *translator) inValue(x, y *val) *val {
	if x.dyn != nil {
		return t.inKeyed(x, y)
	}
	if x.set || x.distinct {
		fail("in: Firestore never finds a set in a list")
	}
	plain("in", x, y)
	if asked(x) || asked(y) || t.anyList("in", x, y) || t.typedMembership(x, y) {
		return t.askList("in", x, y)
	}
	t.otherElements(y, x)
	if y.k != kExpr {
		fail("in %s", y.describe())
	}
	if y.keys != "" && x.str != nil {
		return expr(y.keys+".contains("+x.cedar+")", tBool(), y.guards, y.keysGuards)
	}
	if y.t.Kind == "Record" && x.str != nil {
		if m := t.member(y, *x.str); isClaim(m) {
			return expr(paren(t.hasClaim(m)), tBool(), y.guards)
		}
		y.t.field(*x.str)
		there := has(y.cedar, *x.str)
		ks := t.keysValue(y)
		if ks == nil {
			// A list sees only fields that fitted the schema. A key whose
			// value is null or of another type is still a key, so a list
			// proves the key is absent only when keys() can say so.
			return boolPair(and(append(slices.Clone(y.guards), there)...),
				and(append(slices.Clone(y.guards), "!("+there+")", notList)...))
		}
		// A field that is null or of another type than the rules expect is left
		// out of the map, but it is one of its keys. keys() still has it. A list
		// proves !(x in map) from keys(), so a missing typed field stays a key.
		key := ks.cedar + ".contains(" + x.cedar + ")"
		return boolPair(and(append(slices.Clone(y.guards), paren(there+" || "+paren(and(append(append([]string{notList}, ks.guards...), key)...))))...),
			and(append(slices.Clone(y.guards), "!("+there+")", and(append(slices.Clone(ks.guards), "!"+key)...))...))
	}
	if x.k != kExpr {
		fail("%s in a list", x.describe())
	}
	if y.t != nil && (y.t.Kind == "DynMap" || y.t.Kind == "Record") {
		fail("in needs a list or a map, got %s", y.t)
	}
	if !unify(y.t, tSet(nil), t.infer) {
		fail("in needs a list, got %s", y.t)
	}
	if t.infer && x.t.Kind == "" && y.t.Elem.numeric() {
		unify(x.t, y.t.Elem, true)
	}
	if !unify(y.t.Elem, x.t, t.infer) && !unify(x.t, y.t.Elem, t.infer) {
		fail("%s in a list of %s", x.t, y.t.Elem)
	}
	v := expr(y.cedar+".contains("+x.cedar+")", tBool(), x.guards, y.guards)
	if x.t.numeric() {
		f := formOf(x)
		v = expr(y.cedar+".contains("+f.parts+")", tBool(), f.guards, y.guards)
	}
	if isClaim(x) && !isClaim(y) {
		return t.claimInList(x, y, v)
	}
	return v
}

var typeNames = map[string]func() *Type{
	"string": tString, "int": tNumber, "float": tNumber, "number": tNumber, "bool": tBool,
	"timestamp": tDatetime, "duration": tDuration,
	"list": func() *Type { return tSet(nil) }, "map": tRecord,
}

func (t *translator) is(x *val, name string) *val {
	if x.k == kGetVal || x.k == kExpr && x.operand != nil && x.operand.Default != nil && !t.listing {
		// Of a default and a field of another kind Cedar would know only one.
		return t.isGet(x, name)
	}
	if x.dyn != nil {
		return t.isKeyed(x, name)
	}
	if x.k == kWild {
		return expr(strconv.FormatBool(name == "path"), tBool())
	}
	if documentValue(x) && (name == "string" || name == "timestamp" || name == "bytes" || name == "path") {
		plain := t.attempt(func() *val { return t.isPlain(x, name) })
		return t.isByKind(x, name, plain)
	}
	mk, ok := typeNames[name]
	if !ok {
		fail("type %s is not translated", name)
	}
	want := mk()
	if x.k == kLiteral && (name == "list" || name == "map") {
		return t.isWhole(x, name, want.Kind)
	}
	if x.k != kExpr {
		fail("%s is %s", x.describe(), name)
	}
	plain("is", x)
	if isClaim(x) {
		unify(x.t, want, t.infer)
		return t.claimIsType(x, name, want)
	}
	if want.Kind == "Number" {
		return t.isNumeric(x, name)
	}
	if name == "list" || name == "map" {
		unify(x.t, want, t.infer)
		if v := t.isWhole(x, name, want.Kind); v != nil {
			return v
		}
	}
	if x.presence != "" {
		// The enforcement point drops values that don't fit the schema, so
		// a field of the declared type is present exactly when it is that type.
		if !t.infer && x.t.Kind != want.Kind {
			// It may be what want says, and left out.
			return boolPair("false", and(x.guards...))
		}
		unify(x.t, want, t.infer)
		return expr("true", tBool(), x.guards)
	}
	if x.t.Kind == want.Kind {
		return expr("true", tBool(), x.guards)
	}
	return boolPair("false", and(x.guards...))
}

// isPlain is `x is name` as Cedar can tell it from the shaped document: a
// field of the declared type is present exactly when it fitted that type.
func (t *translator) isPlain(x *val, name string) *val {
	mk, ok := typeNames[name]
	if !ok {
		fail("type %s is not translated", name)
	}
	want := mk()
	if x.k != kExpr {
		fail("%s is %s", x.describe(), name)
	}
	plain("is", x)
	if x.presence != "" {
		if !t.infer && x.t.Kind != want.Kind {
			return boolPair("false", and(x.guards...))
		}
		unify(x.t, want, t.infer)
		return expr("true", tBool(), x.guards)
	}
	if x.t.Kind == want.Kind {
		return expr("true", tBool(), x.guards)
	}
	return boolPair("false", and(x.guards...))
}

// withKeys lets a document that get() finds tell which fields it has, also those
// whose values have another type than the rules expect.
func (v *val) withKeys() *val {
	v.keys = v.cedar + ".__keys__"
	v.keysGuards = appendGuards(v.guards, v.cedar+" has __keys__")
	return v
}

func (t *translator) arith(x, y *val, op string) *val {
	x, y = t.getNum(x), t.getNum(y)
	if isPick(x) || isPick(y) || t.pickDepth > 0 {
		return t.arithPick(x, y, op)
	}
	return t.arithValue(x, y, op)
}

func (t *translator) arithValue(x, y *val, op string) *val {
	if x.k != kExpr || y.k != kExpr {
		fail("arithmetic on %s", x.describe())
	}
	plain("arithmetic", x, y)
	if op == "+" && x.t.Kind == "duration" && y.t.Kind == "datetime" {
		x, y = y, x
	}
	if x.t.Kind == "datetime" {
		switch {
		case y.t.Kind == "duration" && op == "+":
			return expr(x.cedar+".offset("+y.cedar+")", tDatetime(), x.guards, y.guards)
		case y.t.Kind == "duration" && op == "-" && y.durLit != "":
			d := strings.TrimPrefix(y.durLit, "-")
			if d == y.durLit {
				d = "-" + d
			}
			return expr(x.cedar+`.offset(duration("`+d+`"))`, tDatetime(), x.guards, y.guards)
		case y.t.Kind == "duration" && op == "-" && y.calc != nil:
			y = t.computed("duration", "neg", y)
			return expr(x.cedar+".offset("+y.cedar+")", tDatetime(), x.guards, y.guards)
		case y.t.Kind == "datetime" && op == "-":
			return expr(x.cedar+".durationSince("+y.cedar+")", tDuration(), x.guards, y.guards)
		}
		fail("timestamp arithmetic %s %s %s", x.t, op, y.t)
	}
	if x.t.Kind == "String" || y.t.Kind == "String" {
		fail("Cedar has no string concatenation")
	}
	if !unify(x.t, tLong(), t.infer) || !unify(y.t, tLong(), t.infer) {
		fail("arithmetic on %s and %s", x.t, y.t)
	}
	if x.t.Kind != "Long" || y.t.Kind != "Long" {
		return t.calculate(op, x, y)
	}
	v := expr("("+x.cedar+" "+op+" "+y.cedar+")", tLong(), x.guards, y.guards)
	v.calc = steps(op, x, y)
	return v
}

func (t *translator) path(p *PathLit, en *env) *val {
	parts := p.Parts
	if len(parts) >= 3 && parts[0].Lit == "databases" && parts[2].Lit == "documents" {
		if id, ok := parts[1].Expr.(*Ident); (!ok || id.Name != en.sc.db()) && parts[1].Lit != "(default)" {
			fail("path into another database")
		}
		parts = parts[3:]
	} else {
		fail("path does not start with /databases/$(database)/documents")
	}
	out := make([]LookupPart, 0, len(parts))
	// A part that isn't there, such as a guest's uid, is an error, so that there
	// is no document to ask about. The wildcards of a match always are.
	var guards []string
	inPath := t.inPath
	t.inPath = true
	defer func() { t.inPath = inPath }()
	for _, pt := range parts {
		if pt.Expr == nil {
			out = append(out, LookupPart{Lit: pt.Lit})
			continue
		}
		v := t.val(pt.Expr, en)
		if !v.joined {
			plain("a path segment", v)
		}
		switch {
		case v.str != nil:
			out = append(out, LookupPart{Lit: *v.str})
		case v.param != "":
			out = append(out, LookupPart{Param: v.param})
		case v.authUID:
			out = append(out, LookupPart{Auth: "uid"})
			guards = appendGuards(guards, v.guards...)
		case v.pathPart != nil:
			out = append(out, *v.pathPart)
			guards = appendGuards(guards, v.guards...)
		case v.joined:
			if len(v.joinParts) > maxJoin {
				fail("joining %d parts: up to eight parts are translated", len(v.joinParts))
			}
			// A missing or non-text part leaves the lookup out. Naming the
			// field here would pin it as a text and refuse a number that a
			// join must treat as an error, or a claim that is simply there.
			out = append(out, LookupPart{Join: slices.Clone(v.joinParts)})
		case v.lookField != nil:
			if v.lookField.After || v.look != nil && v.look.After {
				fail("path segment %s is not a wildcard, request.auth.uid, a claim, a document field or a string", v.describe())
			}
			p := *v.lookField
			p.Sub = append([]string{}, v.lookField.Sub...)
			out = append(out, p)
		default:
			if p, ok := fieldPart(v); ok && p.Lookup == "" {
				// The enforcement point reads the raw claim or field. A has
				// test would drop a number, true, false or null, which
				// Firestore writes as a document name.
				out = append(out, p)
				break
			}
			fail("path segment %s is not a wildcard, request.auth.uid, a claim, a document field or a string", v.describe())
		}
	}
	return &val{k: kPath, parts: out, guards: guards}
}

// mapGetPath is map.get('key', 'default') as a path segment, when the map is
// the claims, a nested claim, the document, or a nested document map.
func mapGetPath(recv *val, key, def string) (*LookupPart, bool) {
	if recv == nil || recv.lookField != nil || recv.docRoot == "lookup" {
		return nil, false
	}
	d := def
	p := LookupPart{Get: key, Default: &d}
	switch {
	case recv.cedar == "principal.token":
		p.Auth = "token"
		return &p, true
	case recv.deep != nil && recv.deep.Lookup == "":
		p = *recv.deep
		p.Sub = append([]string{}, recv.deep.Sub...)
		p.Get, p.Default = key, &d
		return &p, true
	case recv.claim != "":
		p.Claim = recv.claim
		return &p, true
	case recv.docField != nil:
		p.Field, p.Doc = recv.docField.Field, recv.docField.Doc
		return &p, true
	case recv.docRoot == "resource":
		p.Doc = "resource"
		return &p, true
	case recv.docRoot == "next":
		p.Doc = "request"
		return &p, true
	}
	return nil, false
}

func (t *translator) lookupFor(parts []LookupPart, after bool) *lookup {
	if len(parts) == 0 || len(parts)%2 != 0 {
		fail("get() and exists() need a document path")
	}
	var key strings.Builder
	if after {
		key.WriteString("after:")
	}
	for _, p := range parts {
		key.WriteString(p.key())
		key.WriteByte('/')
	}
	if l, ok := t.lookups[key.String()]; ok {
		t.cur.lookups[l.Name] = true
		return l
	}
	// The most specific non-recursive template that fits.
	var best *entityType
	for _, et := range t.sortedTypes() {
		if et.Tmpl.hasRecursive() || len(et.Tmpl) != len(parts) {
			continue
		}
		ok := true
		for i, s := range et.Tmpl {
			if s.Lit != "" && s.Lit != parts[i].Lit {
				ok = false
				break
			}
		}
		if ok && (best == nil || et.Tmpl.literals() > best.Tmpl.literals()) {
			best = et
		}
	}
	if best == nil {
		tmpl := make(Template, len(parts))
		for i, p := range parts {
			if p.Lit != "" {
				tmpl[i] = Seg{Lit: p.Lit}
			} else {
				tmpl[i] = Seg{Var: fmt.Sprintf("p%d", i)}
			}
		}
		if tmpl[0].Lit == "" {
			fail("get() and exists() need a literal collection name")
		}
		best = t.typeFor(tmpl)
	}
	depth := 1
	for _, p := range parts {
		if d := t.chainOf(p); d+1 > depth {
			depth = d + 1
		}
	}
	if !after && depth > 5 {
		fail("get() and exists() look up at most five documents in a chain")
	}
	l := &lookup{Name: fmt.Sprintf("r%d", len(t.looked)), Type: best, Parts: parts, After: after, depth: depth, sizes: map[string]bool{}, distinct: map[string]bool{}}
	if after {
		l.Name = fmt.Sprintf("a%d", len(t.looked))
	}
	t.lookups[key.String()] = l
	t.looked = append(t.looked, l)
	t.cur.lookups[l.Name] = true
	return l
}

// chainOf is how many documents a path part looks up through get(), 0 when
// it looks up none.
func (t *translator) chainOf(p LookupPart) int {
	n := 0
	if p.Lookup != "" {
		for _, l := range t.looked {
			if l.Name == p.Lookup && l.depth > n {
				n = l.depth
			}
		}
	}
	for _, j := range p.Join {
		if d := t.chainOf(j); d > n {
			n = d
		}
	}
	return n
}

// exists is true when the looked-up entity loaded: every document is a
// member of its collection, and a missing one is a member of nothing.
func (t *translator) exists(l *lookup) string {
	if l.After {
		ready, found := t.existsAfterParts(l)
		return and(ready, found)
	}
	ready, found := t.existsParts(l)
	return and(ready, found)
}

// existsAfterParts is whether the after lookup was worked out, and whether
// that document is there once the request's writes are done.
func (t *translator) existsAfterParts(l *lookup) (ready, found string) {
	return and("context has after", "context.after has "+l.Name), "context.after." + l.Name + ".exists"
}

// existsParts is whether the lookup was worked out, and whether that
// document is there. A missing claim or field leaves the lookup out, so
// both exists() and !exists() are a no.
func (t *translator) existsParts(l *lookup) (ready, found string) {
	c := "context.lookups." + l.Name
	coll := l.Type.Tmpl[0].Lit
	return and("context has lookups", "context.lookups has "+l.Name), c + " in Collection::" + cedarString(coll)
}

// existsVal is exists() with a negated form that stays a no when the path
// could not be worked out.
func (t *translator) existsVal(l *lookup, guards []string) *val {
	if l.After {
		ready, found := t.existsAfterParts(l)
		v := expr(paren(and(ready, found)), tBool(), guards)
		v.neg = and(append([]string{ready, "!(" + found + ")"}, uidGuards(guards)...)...)
		return v
	}
	ready, found := t.existsParts(l)
	v := expr(paren(and(ready, found)), tBool(), guards)
	// whole() uses neg as the full negated form. A guest has no uid, so
	// !exists() of request.auth.uid needs those guards. Claim and field
	// guards stay out: a missing one already leaves the lookup out, and
	// naming the claim would pin its type and refuse a number that
	// Firestore writes as a name.
	v.neg = and(append([]string{ready, "!(" + found + ")"}, uidGuards(guards)...)...)
	return v
}

// uidGuards are the path guards that say the caller is a signed-in user.
// A guest's request.auth.uid is an error, so !exists() of it is a no.
func uidGuards(guards []string) []string {
	var who []string
	for _, g := range guards {
		if g == "principal is User" || g == "principal has uid" {
			who = append(who, g)
		}
	}
	return who
}

var durUnits = map[string]string{"w": "", "d": "d", "h": "h", "m": "m", "s": "s", "ms": "ms"}

func (t *translator) call(c *Call, en *env) *val {
	if id, ok := c.Fn.(*Ident); ok {
		if _, bound := en.lookup(id.Name); !bound {
			if f, def := en.sc.fn(id.Name); f != nil {
				inner, ok := t.inline(f, def, c, en)
				if !ok {
					fail("function %s", f.Name)
				}
				t.depth++
				defer func() { t.depth-- }()
				return t.val(f.Return, inner)
			}
			switch id.Name {
			case "get", "exists", "getAfter", "existsAfter":
				if len(c.Args) != 1 {
					fail("%s takes one path", id.Name)
				}
				p := t.val(c.Args[0], en)
				if p.k != kPath {
					fail("%s of a computed path", id.Name)
				}
				after := strings.HasSuffix(id.Name, "After")
				if after {
					for _, part := range p.parts {
						if part.afterUnsupported() {
							fail("%s with a claim, a nested field or map.get() in the path is not translated", id.Name)
						}
					}
				}
				l := t.lookupFor(p.parts, after)
				if strings.HasPrefix(id.Name, "exists") {
					return t.existsVal(l, p.guards)
				}
				return &val{k: kGet, look: l, guards: p.guards}
			case "int":
				if len(c.Args) == 1 {
					return t.toInt(t.val(c.Args[0], en))
				}
			case "debug":
				if len(c.Args) == 1 {
					return t.val(c.Args[0], en)
				}
			}
			fail("function %s is not translated", id.Name)
		}
	}
	m, ok := c.Fn.(*Member)
	if !ok {
		fail("call is not translated")
	}
	recv := t.val(m.X, en)
	if recv.k == kNS {
		return t.nsCall(recv.ns+"."+m.Name, c, en)
	}
	args := make([]*val, len(c.Args))
	for i, a := range c.Args {
		args[i] = t.val(a, en)
	}
	if m.Name == "get" {
		if v := t.mapGet(recv, args); v != nil {
			return v
		}
	}
	if recv.k == kGetVal && (len(args) != 1 || gets(recv, args[0])) {
		return t.getCall(recv, m.Name, args)
	}
	form := m.Name == "trim" || m.Name == "matches" || (m.Name == "size" && recv.trimmed)
	if !form {
		plain(m.Name+"()", append([]*val{recv}, args...)...)
	}
	switch m.Name {
	case "hasAny", "hasAll", "hasOnly":
		if len(args) != 1 {
			fail("%s needs a list", m.Name)
		}
		if isPick(recv) || isPick(args[0]) || recv.k == kChoice || args[0].k == kChoice || recv.k == kNull || args[0].k == kNull || t.pickDepth > 0 {
			return t.hasPick(recv, m.Name, args[0])
		}
		return t.has(m.Name, recv, args[0])
	case "trim":
		if len(args) != 0 {
			fail("trim() takes no arguments")
		}
		if recv.operand != nil && recv.operand.Default != nil {
			v := t.value(ValueInfo{Kind: "trim", Sides: []Operand{*recv.operand}})
			v.trimmed = true
			v.formSrc = recv.formSource()
			return withNeeds(v, recv)
		}
		src := recv.formSource()
		if src == nil {
			fail("trim() of %s: only a path part, a document field, a get() field, a claim or request.auth.uid is translated", recv.describe())
		}
		if !unify(recv.t, tString(), t.infer) {
			fail("trim() of %s", recv.t)
		}
		v := t.value(ValueInfo{Kind: "trim", Parts: []LookupPart{*src}})
		v.formSrc = src
		return v
	case "split":
		return t.splitOf(recv, args)
	case "size":
		if recv.k == kLiteral && !isPick(recv) {
			return t.sizeOfList(recv)
		}
		if recv.trimmed {
			src := recv.formSource()
			if src == nil {
				fail("size() of trim() of %s", recv.describe())
			}
			return t.value(ValueInfo{Kind: "trimSize", Parts: []LookupPart{*src}})
		}
		if recv.distinct {
			if recv.docField != nil || recv.inLook != "" {
				return t.countOf(recv, distinctAttr)
			}
			fail("toSet().size() of %s is not translated", recv.describe())
		}
		if recv.docField != nil || recv.docRoot == "resource" || recv.docRoot == "next" {
			return t.countOf(recv, sizesAttr)
		}
		if recv.inLook != "" && !recv.look.After && !t.listing {
			if recv.t.Kind != "Set" || recv.look.distinct[recv.inLook] {
				return t.countOf(recv, sizesAttr)
			}
			// Whether it is empty, Cedar can tell by itself.
			return &val{k: kSize, cedar: recv.cedar, guards: recv.guards, count: t.countOf(recv, sizesAttr)}
		}
		if recv.k == kExpr && recv.param != "" {
			t.paramSizes[recv.param] = true
			v := expr(attr("context.paramSizes", recv.param), tLong(), []string{"context has paramSizes", has("context.paramSizes", recv.param)})
			v.calc = []CalcStep{{Op: "size", Part: &LookupPart{Param: recv.param}}}
			return v
		}
		// A claim that other rules use as a list keeps the old emptiness
		// check: a text or a map has nothing in it. Other comparisons of
		// that claim, and size() of any other claim, nested field or get()
		// value, count a text, a list or a map as Firestore does.
		if recv.k == kExpr && recv.t.Kind == "Set" && isClaim(recv) {
			out := &val{k: kSize, cedar: recv.cedar, guards: recv.guards}
			if c := t.sizeValue(recv); c != nil {
				out.count = c
			}
			return out
		}
		if v := t.sizeValue(recv); v != nil {
			return &val{k: kSize, cedar: v.cedar, guards: v.guards, count: v, counted: true, needsDoc: recv.needsDoc}
		}
		if recv.k == kExpr && recv.t.Kind == "Set" {
			return &val{k: kSize, cedar: recv.cedar, guards: recv.guards}
		}
		if isPick(recv) || t.pickDepth > 0 {
			return t.sizePick(recv)
		}
		fail("Cedar has no size() for %s", recv.t)
	case "toSet":
		if asked(recv) && recv.operand.isList() {
			set := *recv
			set.distinct = true
			return &set
		}
		if recv.k == kExpr && unify(recv.t, tSet(nil), t.infer) {
			set := *recv
			set.distinct = true
			return &set
		}
	case "keys":
		if recv.keys != "" && recv.docRoot != "lookup" {
			v := expr(recv.keys, tSet(tString()), recv.guards, recv.keysGuards)
			v.keySet = true
			return v
		}
		if v := t.keysValue(recv); v != nil {
			return v
		}
		fail("keys() of a nested map")
	case "diff":
		if recv.docRoot == "next" && len(args) == 1 && args[0].docRoot == "resource" {
			return &val{k: kDiff}
		}
		fail("diff() other than request.resource.data.diff(resource.data)")
	case "affectedKeys", "addedKeys", "removedKeys", "changedKeys", "unchangedKeys":
		if recv.k == kDiff && len(args) == 0 {
			t.usesDiff = true
			v := expr("context.diff."+m.Name, tSet(tString()), []string{"context has diff"})
			v.set = true
			return v
		}
	case "get":
		if len(args) == 2 && recv.dyn == nil && args[0].str != nil && recv.k == kExpr && (recv.t == nil || recv.t.Kind != "DynMap") {
			f := t.member(recv, *args[0].str)
			d := args[1]
			fo, do := t.operandOf(f), t.operandOf(d)
			if fo != nil && do != nil && fo.Kind == "part" && asked(d) {
				v := literal("get() with a default that is "+d.describe(), &Operand{Kind: "part", Part: fo.Part, Default: do})
				if v.of = f; do.Kind == "list" {
					unify(f.t, tSet(nil), t.infer)
				}
				return v
			}
			if d.k != kExpr {
				fail("get() default is %s", d.describe())
			}
			if !unify(f.t, d.t, t.infer) {
				fail("get() default is %s, field is %s", d.t, f.t)
			}
			there := has(recv.cedar, *args[0].str)
			v := expr("(if "+there+" then "+f.cedar+" else "+d.cedar+")", f.t, recv.guards, d.guards)
			if recv.docRoot == "lookup" && !recv.look.After {
				// Without a document there is no data to have a default in.
				v.guards = appendGuards(v.guards, t.exists(recv.look))
			}
			if isClaim(f) {
				// A claim of another form is there, and not the default.
				v.guards = appendGuards(v.guards, "("+there+" || !("+t.hasClaim(f)+"))")
			}
			if recv.docRoot == "lookup" || f.docField != nil && f.deep == nil {
				// A field that is null or of another type is there, and not the default.
				v.guards = appendGuards(appendGuards(v.guards, f.parentGuards...), "(!"+f.presence+" || "+there+")")
			}
			if (f.deep != nil || recv.lookField != nil) && !isClaim(f) {
				// The same goes for a field of a map. A list plan can't tell it.
				if ks := t.keysValue(recv); ks != nil {
					v.guards = appendGuards(v.guards, `(action == Action::"list" || `+there+" || "+paren(and(append(append([]string{}, ks.guards...), "!"+ks.cedar+".contains("+cedarString(*args[0].str)+")")...))+")")
				}
			}
			if f.t.numeric() {
				v.form = either(there, f, d)
				if of, or := stepsOf(f), stepsOf(d); len(of) == 1 && or != nil {
					v.calc = []CalcStep{{Op: "value", Part: of[0].Part, Default: or}}
				}
			}
			if d.str != nil {
				if p, ok := mapGetPath(recv, *args[0].str, *d.str); ok {
					v.pathPart = p
				}
			}
			if fo != nil && do != nil && fo.Kind == "part" {
				v.of = f
				v.operand = &Operand{Kind: "part", Part: fo.Part, Default: do}
			}
			return v
		}
		if len(args) == 2 {
			if v := t.pickIndex(recv, args[0], args[1]); v != nil {
				return v
			}
		}
		fail("map.get() with a computed key")
	case "matches":
		if len(args) != 1 {
			fail("matches() takes one regular expression")
		}
		if args[0].str == nil {
			fail("matches() needs a literal regular expression")
		}
		pat := *args[0].str
		if _, err := compileWhole(pat); err != nil {
			fail("regular expression %q is not a valid RE2 pattern", pat)
		}
		if recv.dyn != nil {
			return t.matchKeyed(recv, pat)
		}
		// Patterns Cedar's like already expressed keep that translation, so
		// rules imported before this change keep the same answers.
		if !recv.trimmed && !recv.computed && recv.k == kExpr && recv.lookField == nil && !documentValue(recv) {
			if pats, ok := regexToLike(pat); ok && unify(recv.t, tString(), t.infer) {
				alts := make([]string, len(pats))
				for i, p := range pats {
					alts[i] = recv.cedar + " like " + p
				}
				return expr(paren(strings.Join(alts, " || ")), tBool(), recv.guards)
			}
		}
		if recv.operand != nil && (recv.operand.Default != nil || recv.operand.Kind == "get") {
			mv := t.value(ValueInfo{Kind: "match", Sides: []Operand{*recv.operand}, Pat: pat, Trim: recv.trimmed})
			g := and(mv.guards...)
			return boolPair(and(g, mv.cedar), and(g, "!"+mv.cedar))
		}
		src := recv.formSource()
		if src == nil || recv.k != kExpr {
			fail("matches() of %s: only a path part, a document field, a get() field, a claim or request.auth.uid is translated", recv.describe())
		}
		if !unify(recv.t, tString(), t.infer) {
			fail("matches() of %s", recv.t)
		}
		mv := t.value(ValueInfo{Kind: "match", Parts: []LookupPart{*src}, Pat: pat, Trim: recv.trimmed})
		g := and(mv.guards...)
		return boolPair(and(g, mv.cedar), and(g, "!"+mv.cedar))
	}
	fail("method %s() is not translated", m.Name)
	return nil
}

// setOfList tells whether x is a list and y a set.
func setOfList(x, y *val) bool {
	return (y.set || y.distinct) && !x.set && !x.distinct
}

// noSetOfList refuses to ask a list about a set, which is an error in Firestore.
// A set may be asked about either.
func noSetOfList(op string, x, y *val) {
	if setOfList(x, y) {
		fail("%s() of a list and a set, which Firestore refuses: write toSet() behind the list", op)
	}
}

// has is x.hasAny(y), x.hasAll(y) or x.hasOnly(y), by op.
func (t *translator) has(op string, x, y *val) *val {
	noSetOfList(op, x, y)
	if asked(x) || asked(y) || t.anyList(op, x, y) || t.typedMembership(x, y) {
		return t.askList(op, x, y)
	}
	t.otherElements(x, y)
	t.otherElements(y, x)
	if x.k != kExpr || y.k != kExpr {
		fail("%s needs a list", op)
	}
	if !unify(x.t, tSet(nil), t.infer) || !unify(y.t, tSet(nil), t.infer) {
		fail("%s on %s", op, x.t)
	}
	if !unify(x.t.Elem, y.t.Elem, t.infer) && !unify(y.t.Elem, x.t.Elem, t.infer) {
		fail("%s mixes %s and %s", op, x.t.Elem, y.t.Elem)
	}
	switch op {
	case "hasAny":
		return expr(x.cedar+".containsAny("+y.cedar+")", tBool(), x.guards, y.guards)
	case "hasAll":
		return expr(x.cedar+".containsAll("+y.cedar+")", tBool(), x.guards, y.guards)
	}
	return expr(y.cedar+".containsAll("+x.cedar+")", tBool(), x.guards, y.guards)
}

// countOf reads a count of a document field, or of the document, from
// __sizes__ or __distinct__, which the enforcement point fills in: Cedar
// cannot count. Those of a document that get() finds are in context.counts.
func (t *translator) countOf(v *val, record string) *val {
	sizes, distinct, base, guards, name := t.cur.sizes, t.cur.distinct, "resource", []string{}, "__doc__"
	switch {
	case v.inLook != "":
		if v.look.After {
			fail("toSet().size() of a document that getAfter() reads is not translated")
		}
		if t.listing {
			fail("toSet().size() of a document that get() reads is not translated for list")
		}
		sizes, distinct, base, name = v.look.sizes, v.look.distinct, "context.counts."+v.look.Name, v.inLook
		guards = []string{"context has counts", "context.counts has " + v.look.Name}
		v.look.Type.counted[name] = true
	default:
		doc := v.docRoot
		if v.docField != nil {
			doc, name = v.docField.Doc, v.docField.Field
		}
		if doc == "next" || doc == "request" {
			base, guards = "resource.__next__", []string{"resource has __next__"}
		}
	}
	if record == distinctAttr {
		distinct[name] = true
	} else {
		sizes[name] = true
	}
	rec := base + "." + record
	out := expr(attr(rec, name), tLong(), guards, []string{base + " has " + record, has(rec, name)})
	out.calc = countSteps(v, record)
	return out
}

// measurePart is where the enforcement point finds a value whose size() or
// keys() it works out: a field or claim at any depth, a get() document or
// one of its fields, or request.auth.token. Whole stored and proposed
// documents keep __keys__ and __sizes__.
func measurePart(v *val) (LookupPart, bool) {
	if v == nil || v.k != kExpr || v.computed {
		return LookupPart{}, false
	}
	if v.tokenRoot {
		return LookupPart{Auth: "token"}, true
	}
	if v.lookField != nil {
		if v.look != nil && v.look.After {
			return LookupPart{}, false
		}
		p := *v.lookField
		p.Sub = append([]string{}, p.Sub...)
		return p, true
	}
	if v.docRoot == "lookup" && v.look != nil && !v.look.After {
		return LookupPart{Lookup: v.look.Name}, true
	}
	if p, ok := fieldPart(v); ok {
		return p, true
	}
	return LookupPart{}, false
}

// sizeValue asks the enforcement point for size() of v, nil when it cannot.
func (t *translator) sizeValue(v *val) *val {
	p, ok := measurePart(v)
	if !ok {
		return nil
	}
	out := t.value(ValueInfo{Kind: "size", Parts: []LookupPart{p}})
	// The shaped document drops a value of another type than the schema,
	// so size() must not ask whether that field is there.
	out.needsDoc = v.needsDoc
	return out
}

// keysValue asks the enforcement point for keys() of v, nil when it cannot.
func (t *translator) keysValue(v *val) *val {
	p, ok := measurePart(v)
	if !ok {
		return nil
	}
	out := t.value(ValueInfo{Kind: "keys", Parts: []LookupPart{p}})
	// keys() reads the raw map: a field the schema dropped is still a map.
	out.needsDoc = v.needsDoc
	out.keySet = true
	return out
}

func (t *translator) nsCall(name string, c *Call, en *env) *val {
	lits := make([]Expr, len(c.Args))
	copy(lits, c.Args)
	switch name {
	case "duration.value":
		if len(lits) == 2 {
			n, ok1 := lits[0].(*Lit)
			u, ok2 := lits[1].(*Lit)
			if ok1 && ok2 {
				num, nok := n.Value.(int64)
				unit, uok := u.Value.(string)
				if nok && uok {
					if unit == "w" {
						num, unit = num*7, "d"
					}
					if cu, ok := durUnits[unit]; ok && cu != "" {
						d := fmt.Sprintf("%d%s", num, cu)
						return &val{k: kExpr, cedar: `duration("` + d + `")`, t: tDuration(), durLit: d}
					}
				}
			}
			return t.computedDuration(t.val(lits[0], en), t.val(lits[1], en))
		}
	case "timestamp.date":
		if len(lits) == 3 {
			var n [3]int64
			var parts [3]*val
			literal := true
			for i, a := range lits {
				parts[i] = t.val(a, en)
				var ok bool
				n[i], ok = parts[i].num.(int64)
				literal = literal && ok
			}
			if !literal {
				return t.computed("date", "date", parts[:]...)
			}
			if _, ok := dateOf(n[0], n[1], n[2]); !ok {
				fail("timestamp.date(%d, %d, %d), a day that doesn't exist,", n[0], n[1], n[2])
			}
			d := expr(fmt.Sprintf(`datetime("%04d-%02d-%02d")`, n[0], n[1], n[2]), tDatetime())
			d.calc = []CalcStep{
				{Op: "number", Num: strconv.FormatInt(n[0], 10)},
				{Op: "number", Num: strconv.FormatInt(n[1], 10)},
				{Op: "number", Num: strconv.FormatInt(n[2], 10)},
				{Op: "date"},
			}
			return d
		}
	}
	fail("%s() is not translated", name)
	return nil
}

var likeSafe = regexp.MustCompile(`^(?:[A-Za-z0-9 _@:/,=#&'"!-]\??|\\[.\-+@]|\[[.\-+@]\]|\.\*)*$`)

// regexToLike converts the regular expressions Cedar's like can express:
// literal text, .* runs and up to three optional characters (s?), which
// become alternative patterns. Firestore matches the whole string, as like
// does.
func regexToLike(re string) ([]string, bool) {
	re = strings.TrimSuffix(strings.TrimPrefix(re, "^"), "$")
	if !likeSafe.MatchString(re) || strings.Count(re, "?") > 3 {
		return nil, false
	}
	pats := []string{""}
	add := func(c byte, optional bool) {
		n := len(pats)
		for i := 0; i < n; i++ {
			if optional {
				pats = append(pats, pats[i])
			}
			pats[i] += string(c)
		}
	}
	for i := 0; i < len(re); i++ {
		switch {
		case strings.HasPrefix(re[i:], ".*"):
			add('*', false)
			i++
		case re[i] == '\\':
			i++
			add(re[i], false)
		case re[i] == '[':
			add(re[i+1], false)
			i += 2
		default:
			opt := i+1 < len(re) && re[i+1] == '?'
			add(re[i], opt)
			if opt {
				i++
			}
		}
	}
	out := make([]string, len(pats))
	for i, p := range pats {
		out[i] = cedarString(p)
	}
	return out, true
}

// fmtFile renders the match paths of f, to look for recursive wildcards.
func fmtFile(f *File) string {
	var b strings.Builder
	var walk func(*Block)
	walk = func(bl *Block) {
		for _, m := range bl.Matches {
			b.WriteString(Template(m.Path).String() + "\n")
			walk(m.Body)
		}
	}
	for _, s := range f.Services {
		walk(s.Body)
	}
	return b.String()
}
