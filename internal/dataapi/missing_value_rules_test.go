package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// missingValueDocs is a Data API whose rules come from a firestore.rules file, with a log and no projection.
type missingValueDocs struct {
	t   *testing.T
	api *API
	srv *httptest.Server
	res *firestore.Result
	eng *rules.Engine
	src string
	n   int
}

func newMissingValueDocs(t *testing.T) *missingValueDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	d := &missingValueDocs{t: t, api: &API{Log: l, Source: "//test/missing-value", TrustPayloadHeader: true}}
	d.srv = httptest.NewServer(d.api.Handler())
	t.Cleanup(d.srv.Close)
	return d
}

// use imports a rules file as `flyerbase rules import` does, and has the Data API ask that from now on. The first of
// the lines is line 4 of the file.
func (d *missingValueDocs) use(lines ...string) {
	d.t.Helper()
	d.src = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + strings.Join(lines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(d.src, firestore.DefaultOptions())
	if err != nil {
		d.t.Fatalf("%v, with the rules\n%s", err, d.src)
	}
	dir := d.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		d.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		d.t.Fatalf("the imported rules don't load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		d.t.Fatal(err)
	}
	d.eng = rules.New(rs)
	d.res, d.api.Rules, d.api.Firestore = res, d.eng, m
}

// whole fails if something in the rules wasn't translated.
func (d *missingValueDocs) whole() {
	d.t.Helper()
	if r := d.res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		d.t.Fatalf("the import translates %d of %d rules, want all:\n%s\n%s", r.Translated, r.Allows, r.Markdown(), d.src)
	}
}

func (d *missingValueDocs) send(who *Claims, method, path string, body any) (int, string) {
	d.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		d.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(d.t.Context(), method, d.srv.URL+path, bytes.NewReader(raw))
	if err != nil {
		d.t.Fatal(err)
	}
	if who != nil {
		req.Header.Set(PayloadHeader, token(*who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	said, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(said)
}

// may asks for a write and says if the rules allow it. bad says that the request may also be refused as a bad one.
// Any other trouble ends the test.
func (d *missingValueDocs) may(who *Claims, action, name string, body map[string]any, bad bool) bool {
	d.t.Helper()
	method := map[string]string{"create": http.MethodPost, "update": http.MethodPatch, "delete": http.MethodDelete}[action]
	status, said := d.send(who, method, "/v1/documents/"+name, body)
	if status != http.StatusForbidden && status/100 != 2 && (status != http.StatusBadRequest || !bad) {
		d.t.Fatalf("%s of %s with %v by %+v: %d %s", action, name, body, who, status, said)
	}
	return status/100 == 2
}

// store writes a document as a server does, which the rules don't hold back.
func (d *missingValueDocs) store(name string, data map[string]any) {
	d.t.Helper()
	if !d.may(&Claims{Sub: "server", Kind: "workload"}, "create", name, data, false) {
		d.t.Fatalf("a server can't write %s", name)
	}
}

// id makes up an id that no other document has.
func (d *missingValueDocs) id() string {
	d.n++
	return "d" + strconv.Itoa(d.n)
}

// missingValueAsk is one request: who asks (nobody if claims is nil), the document as it is and what is written.
type missingValueAsk struct {
	claims, old, body map[string]any
	id                string // of the document
}

func (a missingValueAsk) String() string {
	raw, _ := json.Marshal([]any{a.claims, a.old, a.body, a.id})
	return "claims, document before, what is written and the id: " + string(raw)
}

func (a missingValueAsk) next() map[string]any {
	out := maps.Clone(a.old)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, a.body)
	return out
}

func (d *missingValueDocs) ask(action, coll string, a missingValueAsk, bad bool) bool {
	d.t.Helper()
	var who *Claims
	if a.claims != nil {
		who = &Claims{Sub: "u" + d.id(), Custom: a.claims}
	}
	name := coll + "/" + a.id
	if action != "create" {
		d.store(name, a.old)
	}
	return d.may(who, action, name, a.body, bad)
}

// errMissingValue is what makes Firestore refuse a request: something that isn't there was read.
var errMissingValue = errors.New("not there")

// missingValueTerm is something that a rule compares, and what it is for a request.
type missingValueTerm struct {
	rule  string
	field bool // a field of the document
	text  bool // a text in quotes
	deep  bool // a field or claim in a map
	get   func(missingValueAsk) (any, error)
}

func missingValueAt(m map[string]any, path string) (any, error) {
	var v any = m
	for _, name := range strings.Split(path, ".") {
		in, _ := v.(map[string]any)
		next, ok := in[name]
		if !ok {
			return nil, errMissingValue
		}
		v = next
	}
	return v, nil
}

func missingValueClaim(path string) missingValueTerm {
	return missingValueTerm{rule: "request.auth.token." + path, deep: strings.Contains(path, "."), get: func(a missingValueAsk) (any, error) {
		return missingValueAt(a.claims, path)
	}}
}

func missingValueNext(path string) missingValueTerm {
	return missingValueTerm{rule: "request.resource.data." + path, field: true, deep: strings.Contains(path, "."), get: func(a missingValueAsk) (any, error) {
		return missingValueAt(a.next(), path)
	}}
}

func missingValueOld(path string) missingValueTerm {
	return missingValueTerm{rule: "resource.data." + path, field: true, deep: strings.Contains(path, "."), get: func(a missingValueAsk) (any, error) {
		return missingValueAt(a.old, path)
	}}
}

func missingValueText(s string) missingValueTerm {
	return missingValueTerm{rule: "'" + s + "'", text: true, get: func(missingValueAsk) (any, error) { return s, nil }}
}

var missingValueNull = missingValueTerm{rule: "null", get: func(missingValueAsk) (any, error) { return nil, nil }}

// missingValueCond is what picks the side.
type missingValueCond struct {
	rule   string
	get    func(missingValueAsk) (bool, error)
	update bool // it reads the document before
}

func missingValueIsTrue(v any, err error) (bool, error) { return v == true, err }

var missingValueConds = []missingValueCond{
	{"request.auth != null", func(a missingValueAsk) (bool, error) { return a.claims != nil, nil }, false},
	{"null != request.auth", func(a missingValueAsk) (bool, error) { return a.claims != nil, nil }, false},
	{"!(request.auth == null)", func(a missingValueAsk) (bool, error) { return a.claims != nil, nil }, false},
	{"request.auth == null", func(a missingValueAsk) (bool, error) { return a.claims == nil, nil }, false},
	{"request.resource.data.open == true", func(a missingValueAsk) (bool, error) {
		return missingValueIsTrue(missingValueAt(a.next(), "open"))
	}, false},
	{"request.auth != null && request.auth.token.boss == true", func(a missingValueAsk) (bool, error) {
		if a.claims == nil {
			return false, nil
		}
		return missingValueIsTrue(missingValueAt(a.claims, "boss"))
	}, false},
	{"'team' in request.resource.data", func(a missingValueAsk) (bool, error) {
		_, ok := a.next()["team"]
		return ok, nil
	}, false},
	{"signedIn()", func(a missingValueAsk) (bool, error) { return a.claims != nil, nil }, false},
	{"isBoss()", func(a missingValueAsk) (bool, error) { return missingValueIsTrue(missingValueAt(a.claims, "boss")) }, false},
	{"!isBoss()", func(a missingValueAsk) (bool, error) {
		boss, err := missingValueIsTrue(missingValueAt(a.claims, "boss"))
		return !boss, err
	}, false},
	{"(request.auth == null || request.resource.data.open == true)", func(a missingValueAsk) (bool, error) {
		if a.claims == nil {
			return true, nil
		}
		return missingValueIsTrue(missingValueAt(a.next(), "open"))
	}, false},
	{"resource.data.open == true", func(a missingValueAsk) (bool, error) {
		return missingValueIsTrue(missingValueAt(a.old, "open"))
	}, true},
	{"request.resource.data.size() > 1", func(a missingValueAsk) (bool, error) { return len(a.next()) > 1, nil }, false},
	{"id.matches('k.*')", func(a missingValueAsk) (bool, error) { return strings.HasPrefix(a.id, "k"), nil }, false},
}

// missingValueHelpers are the functions that these conditions call.
const missingValueHelpers = "function signedIn() { return request.auth != null; } function isBoss() { return request.auth.token.boss == true; }"

// missingValuePick is the value of a conditional. Only the side that is picked is read.
func missingValuePick(c missingValueCond, yes, no missingValueTerm) missingValueTerm {
	return missingValueTerm{rule: c.rule + " ? " + yes.rule + " : " + no.rule, get: func(a missingValueAsk) (any, error) {
		is, err := c.get(a)
		switch {
		case err != nil:
			return nil, err
		case is:
			return yes.get(a)
		}
		return no.get(a)
	}}
}

// missingValueRule is a rule that compares a conditional with something, and what Firestore says to it.
type missingValueRule struct {
	coll, action, cond string
	lines              []string
	must               bool // it has to be translated. Any other may also be reported
	loose              bool // what is neither a text nor null may also be refused
	full               bool // the import counts it as translated
	allows             func(missingValueAsk) bool
}

// newMissingValueRule compares pick with other by op, and asks of each of the fields in guards that it is a text.
func newMissingValueRule(coll, action string, pick, other missingValueTerm, op string, guards []missingValueTerm) *missingValueRule {
	r := &missingValueRule{coll: coll, action: action}
	not := rand.IntN(4) == 0
	r.allows = func(a missingValueAsk) bool {
		for _, g := range guards {
			if v, err := g.get(a); err != nil {
				return false
			} else if _, ok := v.(string); !ok {
				return false
			}
		}
		x, err := pick.get(a)
		if err != nil {
			return false
		}
		y, err := other.get(a)
		if err != nil {
			return false
		}
		return (reflect.DeepEqual(x, y) == (op == "==")) != not
	}
	guard := ""
	for _, g := range guards {
		guard += g.rule + " is string && "
	}
	// The two ways round, in place or in a function.
	x, y := "("+pick.rule+")", other.rule
	if strings.Contains(y, "?") {
		y = "(" + y + ")"
	}
	var lines []string
	form := rand.IntN(5)
	switch form {
	case 0:
		lines = append(lines, "function team() { return "+pick.rule+"; }")
		x = "team()"
	case 1:
		lines = append(lines, "function team() {", "  let it = "+pick.rule+";", "  return it;", "}")
		x = "team()"
	case 2:
		lines = append(lines, "function same(it) { return it "+op+" ("+pick.rule+"); }")
	case 3:
		lines = append(lines, "function same(x, y) { return x "+op+" y; }")
	}
	if rand.IntN(2) == 0 {
		x, y = y, x
	}
	cmp := x + " " + op + " " + y
	switch form {
	case 2:
		cmp = "same(" + other.rule + ")"
	case 3:
		cmp = "same(" + x + ", " + y + ")"
	}
	if not {
		cmp = "!(" + cmp + ")"
	}
	r.cond = guard + cmp
	r.lines = append(r.lines, "match /"+coll+"/{id} {")
	r.lines = append(r.lines, lines...)
	r.lines = append(r.lines, "  allow "+action+": if "+r.cond+";", "}")
	return r
}

// useRules imports these rules in one file, and looks up which of them were translated in full.
func (d *missingValueDocs) useRules(all []*missingValueRule) {
	d.t.Helper()
	lines := []string{missingValueHelpers}
	for _, r := range all {
		lines = append(lines, r.lines...)
	}
	d.use(lines...)
	at, full := 5, 0
	for _, r := range all {
		r.full = !slices.ContainsFunc(d.res.Report.Issues, func(is firestore.Issue) bool { return is.Line >= at && is.Line < at+len(r.lines) })
		if r.full {
			full++
		} else if r.must {
			d.t.Errorf("not translated in full:\n%s", strings.Join(r.lines, "\n"))
		}
		at += len(r.lines)
	}
	if r := d.res.Report; r.Allows != len(all) || r.Translated != full {
		d.t.Errorf("the report counts %d of %d rules as translated, and has nothing to say of %d of %d", r.Translated, r.Allows, full, len(all))
	}
}

// check asks for one write, and compares the answer with Firestore's.
func (d *missingValueDocs) check(r *missingValueRule, a missingValueAsk) (allowed bool) {
	d.t.Helper()
	odd := false // something is neither a text nor null
	for _, m := range []map[string]any{a.claims, a.old, a.next()} {
		for name, v := range m {
			if in, ok := v.(map[string]any); ok && name == "at" {
				for _, v = range in {
					break // there is one at most
				}
			}
			if _, ok := v.(string); !ok && v != nil && name != "open" && name != "boss" {
				odd = true
			}
		}
	}
	got, want := d.ask(r.action, r.coll, a, odd && (r.loose || !r.full)), r.allows(a)
	if got && !want || want && !got && r.full && (!odd || !r.loose) {
		d.t.Errorf("allowed: %v, want %v as in Firestore, for\n%s\n%s", got, want, strings.Join(r.lines, "\n"), a)
	}
	return want
}

func missingValuePut(m map[string]any, path string, v any) {
	if err, ok := v.(error); ok && errors.Is(err, errMissingValue) {
		return
	}
	if at, name, ok := strings.Cut(path, "."); ok {
		in, _ := m[at].(map[string]any)
		if in == nil {
			in = map[string]any{}
			m[at] = in
		}
		m = in
		path = name
	}
	m[path] = v
}

// Every value on both sides, picked by every condition and compared in every way, is what Firestore says.
func TestMissingValueAnswers(t *testing.T) {
	d := newMissingValueDocs(t)
	red, blue := "r"+strconv.Itoa(rand.IntN(1e6)), "b"+strconv.Itoa(rand.IntN(1e6))
	list, in := []any{red}, map[string]any{"a": red}
	values := []any{errMissingValue, nil, red, blue, "", "7", "null", 7, 8, 7.5, true, false, list, []any{red, blue}, in}
	type one struct {
		*missingValueRule
		pick, other string // where the two values are
		conds       missingValueCond
	}
	var all [2][]one // those that have to be translated, and the others, which are in a file of their own
	places := map[string]func(string) missingValueTerm{"claim": missingValueClaim, "next": missingValueNext, "old": missingValueOld}
	others := []string{"claim", "next", "old", "text", "null", "conditional"}
	for _, pickAt := range []string{"claim team", "next team", "old team", "claim at.team", "next at.team", "text"} {
		for _, otherAt := range others {
			for i := range 8 {
				op := []string{"==", "!="}[i%2]
				var pick, other missingValueTerm
				var guards []missingValueTerm
				must := true
				if where, path, ok := strings.Cut(pickAt, " "); ok {
					pick = places[where](path)
				} else {
					pick, must = missingValueText(red), false
				}
				otherPath := "group"
				switch otherAt {
				case "text":
					other = missingValueText(red)
				case "null":
					other = missingValueNull
				case "conditional":
					other, must = missingValuePick(missingValueConds[0], missingValueClaim(otherPath), missingValueNull), false
				default:
					other = places[otherAt](otherPath)
				}
				// Each claim is compared with a text everywhere in the file, or nowhere.
				loose := pickAt == "text" || otherAt == "text" || pick.deep
				if otherAt == "text" && strings.HasPrefix(pickAt, "claim") {
					pick = missingValueClaim(strings.Replace(pick.rule, "request.auth.token.", "", 1) + "Word")
				}
				if pickAt == "text" && (otherAt == "claim" || otherAt == "conditional") {
					otherPath = "groupWord"
					other = missingValueClaim(otherPath)
				}
				guarded := i%8 < 6
				for _, f := range []missingValueTerm{pick, other} {
					if f.field && guarded {
						guards = append(guards, f)
					} else if f.field {
						must = false
					}
				}
				yes, no := pick, missingValueNull
				if i%4 > 1 {
					yes, no = no, yes
				}
				action := "create"
				if pickAt == "old team" || otherAt == "old" {
					action = "update"
				}
				c := missingValueConds[rand.IntN(len(missingValueConds))]
				for c.update && action != "update" {
					c = missingValueConds[rand.IntN(len(missingValueConds))]
				}
				if i < 4 {
					c = missingValueConds[i%4]
				}
				r := newMissingValueRule(fmt.Sprintf("c%dx%d", len(all[0]), len(all[1])), action, missingValuePick(c, yes, no), other, op, guards)
				r.must, r.loose = must && !pick.deep, loose
				o := one{missingValueRule: r, pick: strings.TrimPrefix(pickAt, "text"), conds: c}
				if strings.HasPrefix(o.pick, "claim") {
					o.pick = "claim " + strings.TrimPrefix(pick.rule, "request.auth.token.")
				}
				switch otherAt {
				case "claim", "conditional":
					o.other = "claim " + otherPath
				case "next", "old":
					o.other = otherAt + " " + otherPath
				}
				if r.must {
					all[0] = append(all[0], o)
				} else {
					r.loose = true
					all[1] = append(all[1], o)
				}
			}
		}
	}
	yes, no := 0, 0
	try := func(r one) {
		for range 14 {
			a := missingValueAsk{claims: map[string]any{}, body: map[string]any{"n": "1"}, id: []string{"d", "k"}[rand.IntN(2)] + d.id()}
			if r.action == "update" {
				a.old = map[string]any{"n": "0"}
			}
			v, w := values[rand.IntN(len(values))], values[rand.IntN(len(values))]
			switch rand.IntN(5) {
			case 0:
				w = v
			case 1:
				v = red
			case 2:
				w = red
			case 3: // two of one kind
				kind := [][]any{{7, 8, 7.5}, {true, false}, {list, []any{red, blue}, []any{}}, {in, map[string]any{}}}[rand.IntN(4)]
				v, w = kind[rand.IntN(len(kind))], kind[rand.IntN(len(kind))]
			}
			for where, v := range map[string]any{r.pick: v, r.other: w} {
				switch where, path, _ := strings.Cut(where, " "); where {
				case "claim":
					missingValuePut(a.claims, path, v)
				case "next":
					missingValuePut(a.body, path, v)
					if a.old != nil && rand.IntN(2) == 0 { // it was something else before
						missingValuePut(a.old, path, values[rand.IntN(len(values))])
					}
				case "old":
					missingValuePut(a.old, path, v)
					if rand.IntN(2) == 0 { // and it is to be something else
						missingValuePut(a.body, path, values[rand.IntN(len(values))])
					}
				}
			}
			for name, m := range map[string]map[string]any{"open": a.body, "boss": a.claims} {
				if n := rand.IntN(5); n < 4 && strings.Contains(r.conds.rule, name) {
					m[name] = n > 1
				}
			}
			if n := rand.IntN(5); n < 4 && r.conds.update {
				a.old["open"] = n > 1
			}
			if rand.IntN(4) == 0 {
				a.claims = nil
			}
			if d.check(r.missingValueRule, a) {
				yes++
			} else {
				no++
			}
		}
	}
	for _, some := range all {
		var file []*missingValueRule
		for _, r := range some {
			file = append(file, r.missingValueRule)
		}
		if d.useRules(file); t.Failed() {
			return
		}
		for _, r := range some {
			try(r)
		}
	}
	if yes < 100 || no < 100 {
		t.Errorf("Firestore allows %d of these requests and refuses %d: too few to say something", yes, no)
	}
}

const missingValueTeam = "function team() { return request.auth != null ? request.auth.token.team : null; }"

// The helper that many files have, in a rule that asks for a text too: only the right team gets in.
func TestMissingValueTeam(t *testing.T) {
	d := newMissingValueDocs(t)
	d.use(missingValueTeam,
		"match /same/{id} {",
		"  allow create, update: if request.resource.data.team is string && request.resource.data.team == team();",
		"  allow delete: if resource.data.team is string && team() == resource.data.team;",
		"}",
		"match /other/{id} {",
		"  allow create: if request.resource.data.team is string && request.resource.data.team != team();",
		"}",
		"match /both/{id} {",
		"  allow create: if request.resource.data.team is string && request.resource.data.team == team() && request.resource.data.by is string && request.resource.data.by == (request.auth == null ? null : request.auth.token.name);",
		"  allow update: if resource.data.team is string && resource.data.team == team() && request.resource.data.team is string && request.resource.data.team != team();",
		"}",
		"match /either/{id} {",
		"  allow create: if (request.resource.data.team is string && request.resource.data.team == team()) || request.resource.data.open == true;",
		"}")
	d.whole()
	red, blue := "red"+strconv.Itoa(rand.IntN(1e6)), "blue"+strconv.Itoa(rand.IntN(1e6))
	who := func(claims map[string]any) *Claims { return &Claims{Sub: "alice", Custom: claims} }
	in := func(team any) *Claims { return who(map[string]any{"team": team, "name": "ann"}) }
	doc := func(team any) map[string]any { return map[string]any{"team": team, "by": "ann"} }
	none := map[string]any{"n": 1}
	for _, c := range []struct {
		what        string
		who         *Claims
		body        map[string]any
		same, other bool
	}{
		{"the right team", in(red), doc(red), true, false},
		{"another team", in(blue), doc(red), false, true},
		{"nobody signed in", nil, doc(red), false, true},
		{"nobody signed in, null", nil, doc(nil), false, false},
		{"nobody signed in, no field", nil, none, false, false},
		{"no claims", who(nil), doc(red), false, false},
		{"no claims, null", who(nil), doc(nil), false, false},
		{"no claims, no field", who(nil), none, false, false},
		{"another claim", who(map[string]any{"teams": red, "Team": red}), doc(red), false, false},
		{"a claim that is null", in(nil), doc(red), false, true},
		{"a claim that is null, null", in(nil), doc(nil), false, false},
		{"a claim that is null, no field", in(nil), none, false, false},
		{"a number", in(7), doc(7), false, false},
		{"a number and a text", in(7), doc("7"), false, true},
		{"a text and a number", in("7"), doc(7), false, false},
		{"a boolean", in(true), doc(true), false, false},
		{"an empty text", in(""), doc(""), true, false},
		{"nobody signed in, an empty text", nil, doc(""), false, true},
		{"nobody signed in, the word null", nil, doc("null"), false, true},
		{"part of it", in(red), doc(red + "s"), false, true},
		{"other case", in(red), doc(strings.ToUpper(red)), false, true},
	} {
		for _, coll := range []string{"same", "other"} {
			want := map[string]bool{"same": c.same, "other": c.other}[coll]
			if got := d.may(c.who, "create", coll+"/"+d.id(), c.body, false); got != want {
				t.Errorf("%s: create in %s: allowed %v, want %v as in Firestore", c.what, coll, got, want)
			}
		}
		if got := d.may(c.who, "create", "either/"+d.id(), map[string]any{"team": c.body["team"], "open": true}, false); !got {
			t.Errorf("%s: the other side of a || doesn't count", c.what)
		}
		name := "same/" + d.id()
		d.store(name, c.body)
		if got := d.may(c.who, "delete", name, nil, false); got != c.same {
			t.Errorf("%s: delete: allowed %v, want %v as in Firestore", c.what, got, c.same)
		}
	}

	// Two helpers in one rule, and the document before and after, are kept apart.
	for i, c := range []struct {
		who  *Claims
		old  map[string]any
		body map[string]any
		want bool
	}{
		{in(red), nil, doc(red), true},
		{who(map[string]any{"team": "ann", "name": red}), nil, doc(red), false},
		{who(map[string]any{"team": red, "name": "bob"}), nil, doc(red), false},
		{who(map[string]any{"team": red}), nil, doc(red), false},
		{in(red), doc(red), doc(blue), true},
		{in(red), doc(blue), doc(red), false},
		{in(red), doc(red), doc(red), false},
		{nil, doc(red), doc(blue), false},
	} {
		name, action := "both/"+d.id(), "create"
		if c.old != nil {
			action = "update"
			d.store(name, c.old)
		}
		if got := d.may(c.who, action, name, c.body, false); got != c.want {
			t.Errorf("%d: %s with %v, before %v, by %+v: allowed %v, want %v", i, action, c.body, c.old, c.who, got, c.want)
		}
	}

	// A change of another field is about the whole document that comes out of it.
	for team, want := range map[string]int{red: http.StatusOK, blue: http.StatusForbidden} {
		name := "same/" + d.id()
		d.store(name, doc(team))
		if status, said := d.send(in(red), http.MethodPatch, "/v1/documents/"+name+"?updateMask=n", map[string]any{"n": 2}); status != want {
			t.Errorf("a change of another field of a document of %s by one of %s: %d %s, want %d", team, red, status, said, want)
		}
	}
	// Each write of a batch is asked about its own document.
	for second, want := range map[string]int{red: http.StatusOK, blue: http.StatusForbidden} {
		status, said := d.send(in(red), http.MethodPost, "/v1/batch", map[string]any{"writes": []any{
			map[string]any{"path": "same/" + d.id(), "op": "create", "data": doc(red)},
			map[string]any{"path": "same/" + d.id(), "op": "create", "data": doc(second)},
		}})
		if status != want {
			t.Errorf("a batch by one of %s with documents of %s and %s: %d %s, want %d", red, red, second, status, said, want)
		}
	}

	// Somebody from a Firebase token, and somebody without an account.
	for _, team := range []string{red, blue} {
		for _, w := range []*Claims{
			{Sub: "f", FirebaseUID: "fb", Token: map[string]any{"team": team, "sub": "fb"}},
			{Sub: "g", Anonymous: true, Custom: map[string]any{"team": team}},
		} {
			if got := d.may(w, "create", "same/"+d.id(), doc(red), false); got != (team == red) {
				t.Errorf("a document of %s by %+v: allowed %v", red, w, got)
			}
		}
	}
	// The user that an agent acts for doesn't get the agent's claims, and isn't nobody either.
	agent := &Claims{Sub: "agent", Kind: "agent", ActOnBehalf: "u", Custom: map[string]any{"team": red, "name": "ann"}}
	for _, name := range []string{"same/", "other/", "both/"} {
		if d.may(agent, "create", name+d.id(), doc(red), false) {
			t.Errorf("an agent with the claim creates a document in %s for a user without one", name)
		}
	}

	// What the server works out can't be sent along: every name in the imported files and in what the rules are asked for
	// somebody who may, in the document and as a claim, all at once and each alone.
	raw, err := json.Marshal(d.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]any{}
	for _, m := range regexp.MustCompile(`"([^"\s]{1,60})"`).FindAllStringSubmatch(d.res.Schema+string(raw), -1) {
		names[m[1]] = true
	}
	heard := &missingValueHeard{Engine: d.eng}
	d.api.Rules = heard
	if !d.may(in(red), "create", "same/"+d.id(), doc(red), false) {
		t.Fatal("the right team is refused")
	}
	d.api.Rules = d.eng
	right := map[string]any{} // each name as it is for somebody of the right team
	missingValueWalk(heard.asked, func(name string, v any) {
		if name != "" {
			right[name], names[name] = v, true
		}
	})
	delete(names, "team")
	delete(right, "team")
	texts, some := map[string]any{"team": red}, map[string]any{"team": true}
	for name := range names {
		texts[name], some[name] = red, true
	}
	spoofs := []map[string]any{right}
	for name, v := range right {
		spoofs = append(spoofs, map[string]any{name: v})
	}
	for _, v := range []any{true, red, some, texts, []any{red}} {
		all := map[string]any{}
		for name := range names {
			all[name] = v
			spoofs = append(spoofs, map[string]any{name: v})
		}
		spoofs = append(spoofs, all)
	}
	for _, more := range spoofs {
		body, claims, none := maps.Clone(more), maps.Clone(more), maps.Clone(more)
		body["team"], claims["team"] = red, blue
		for _, w := range []*Claims{nil, who(claims), who(none)} {
			if status, said := d.send(w, http.MethodPost, "/v1/documents/same/"+d.id(), body); status/100 != 4 {
				t.Fatalf("a document of %s by somebody else, %+v, with %v beside it: %d %s, want it refused", red, w, more, status, said)
			}
		}
	}
}

// missingValueHeard keeps what the rules are asked.
type missingValueHeard struct {
	*rules.Engine
	asked []any
}

func (h *missingValueHeard) Evaluate(ctx context.Context, r rules.Request) (rules.Decision, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return rules.Decision{}, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return rules.Decision{}, err
	}
	h.asked = append(h.asked, v)
	return h.Engine.Evaluate(ctx, r)
}

// missingValueWalk visits v and all that is in it, with its name if it is in a map.
func missingValueWalk(v any, visit func(name string, v any)) {
	var walk func(string, any)
	walk = func(name string, v any) {
		visit(name, v)
		switch v := v.(type) {
		case map[string]any:
			for name, in := range v {
				walk(name, in)
			}
		case []any:
			for _, in := range v {
				walk("", in)
			}
		}
	}
	walk("", v)
}

// However the server writes null, a number or a list down for the rules, no text is the same as one of these.
func TestMissingValueLookalikes(t *testing.T) {
	d := newMissingValueDocs(t)
	d.use(missingValueTeam,
		"match /same/{id} { allow create: if request.resource.data.team is string && request.resource.data.team == team(); }",
		"match /other/{id} { allow create: if request.resource.data.team is string && request.resource.data.team != team(); }",
		"match /claim/{id} { allow create: if request.auth.token.group == team(); }",
		"match /null/{id} { allow create: if team() == null; }")
	d.whole()
	heard := &missingValueHeard{Engine: d.eng}
	d.api.Rules = heard
	in := func(team any) *Claims { return &Claims{Sub: "a", Custom: map[string]any{"team": team, "group": "g"}} }
	odd := []any{nil, 7, 7.5, true, false, []any{"red"}, []any{}, map[string]any{"a": "red"}}
	for _, v := range odd {
		for _, coll := range []string{"same/", "claim/", "null/"} {
			d.may(in(v), "create", coll+d.id(), map[string]any{"team": "red"}, false)
			d.may(nil, "create", coll+d.id(), map[string]any{"team": "red"}, false)
		}
	}
	d.api.Rules = d.eng
	texts := map[string]bool{}
	missingValueWalk(heard.asked, func(name string, v any) {
		texts[name] = true
		if s, ok := v.(string); ok && len(s) < 60 && !regexp.MustCompile(`^[a-z]+/|^d[0-9]+$`).MatchString(s) {
			texts[s] = true
		}
	})
	raw, err := json.Marshal(d.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`).FindAllString(d.res.Policies+string(raw), -1) {
		if s, err := strconv.Unquote(m); err == nil && len(s) < 60 {
			texts[s] = true
		}
	}
	for _, s := range []string{"null", "<nil>", "nil", "undefined", "None", "none", "\x00", "\x00null", "__null__", "7", "7.5", "7e0", "true", "false", `["red"]`, "[red]", "[]", "{}", `{"a":"red"}`, "map[a:red]"} {
		texts[s] = true
	}
	delete(texts, "") // is in the other tests
	for s := range texts {
		body := map[string]any{"team": s}
		if strings.Contains(s, "\x00") { // no document can hold it, but a claim can
			for _, v := range odd {
				w := in(v)
				w.Custom["group"] = s
				if d.may(w, "create", "claim/"+d.id(), nil, false) || d.may(in(s), "create", "null/"+d.id(), nil, false) {
					t.Errorf("the text %q counts as %#v", s, v)
				}
			}
			continue
		}
		for _, v := range append(odd, "x"+s) {
			w := in(v)
			w.Custom["group"] = s
			for coll, want := range map[string]bool{"same": false, "other": true, "claim": false} {
				if got := d.may(w, "create", coll+"/"+d.id(), body, false); got != want {
					t.Errorf("the claim is %#v and the text %q: create in %s: allowed %v, want %v as in Firestore", v, s, coll, got, want)
				}
			}
		}
		for w, coll := range map[*Claims]string{nil: "same", in(s): "null"} {
			if d.may(w, "create", coll+"/"+d.id(), body, false) {
				t.Errorf("the text %q counts as null in %s", s, coll)
			}
		}
		if !d.may(in(s), "create", "same/"+d.id(), body, false) || !d.may(nil, "create", "other/"+d.id(), body, false) {
			t.Errorf("the text %q isn't itself, or is null", s)
		}
	}
}

// missingValueTree is a condition of three parts, put together with && and || and !.
type missingValueTree struct {
	op   string // "", "&&", "||" or "!"
	part int
	x, y *missingValueTree
}

func newMissingValueTree(deep int) *missingValueTree {
	n := rand.IntN(9)
	switch {
	case deep == 0 || n == 0:
		return &missingValueTree{part: rand.IntN(3)}
	case n == 1:
		return &missingValueTree{op: "!", x: newMissingValueTree(deep - 1)}
	}
	return &missingValueTree{op: []string{"&&", "||"}[n%2], x: newMissingValueTree(deep - 1), y: newMissingValueTree(deep - 1)}
}

// rule writes it down, with no more brackets than it needs unless all is set.
func (n *missingValueTree) rule(parts [3]string, all bool) string {
	in := func(c *missingValueTree) string {
		s := c.rule(parts, all)
		if n.op == "!" || c.op != "" && c.op != "!" && (all || c.op != n.op && c.op == "||") {
			s = "(" + s + ")"
		}
		return s
	}
	switch n.op {
	case "":
		return parts[n.part]
	case "!":
		return "!" + in(n.x)
	}
	return in(n.x) + " " + n.op + " " + in(n.y)
}

// is says what comes out of it, where a part that failed is fail.
func (n *missingValueTree) is(parts [3]string) string {
	if n.op == "" {
		return parts[n.part]
	}
	x := n.x.is(parts)
	if n.op == "!" {
		return map[string]string{"yes": "no", "no": "yes", "fail": "fail"}[x]
	}
	y, wins := n.y.is(parts), map[string]string{"&&": "no", "||": "yes"}[n.op]
	switch {
	case x == wins || y == wins:
		return wins
	case x == "fail" || y == "fail":
		return "fail"
	}
	return x
}

func (n *missingValueTree) has(part int) bool {
	if n.op == "" {
		return n.part == part
	}
	return n.x.has(part) || n.y != nil && n.y.has(part)
}

func (n *missingValueTree) hasNot() bool {
	return n.op == "!" || n.x != nil && n.x.hasNot() || n.y != nil && n.y.hasNot()
}

// The brackets of a rule count: a && (b || c) lets nobody in for c alone.
func TestMissingValueBrackets(t *testing.T) {
	d := newMissingValueDocs(t)
	leaf := func(n int) *missingValueTree { return &missingValueTree{part: n} }
	join := func(op string, x, y *missingValueTree) *missingValueTree {
		return &missingValueTree{op: op, x: x, y: y}
	}
	either, both := join("||", leaf(1), leaf(2)), join("&&", leaf(1), leaf(2))
	trees := []*missingValueTree{
		join("&&", leaf(0), either), join("&&", either, leaf(0)), join("||", leaf(0), both), join("||", both, leaf(0)),
		join("&&", join("||", leaf(0), leaf(1)), leaf(2)), join("&&", leaf(2), join("||", leaf(1), leaf(0))),
		join("&&", leaf(2), &missingValueTree{op: "!", x: join("&&", leaf(0), leaf(1))}),
		join("&&", join("||", leaf(0), leaf(1)), join("||", leaf(0), leaf(2))),
	}
	for len(trees) < 40 {
		if n := newMissingValueTree(3); n.has(0) && (n.has(1) || n.has(2)) {
			trees = append(trees, n)
		}
	}
	lines := []string{missingValueTeam}
	var rule []string
	var not []bool
	for i, n := range trees {
		op := []string{"==", "!="}[rand.IntN(4)/3]
		it := "team() " + op + " request.resource.data.team"
		if rand.IntN(2) == 0 {
			it = "request.resource.data.team " + op + " (request.auth == null ? null : request.auth.token.team)"
		}
		s := "request.resource.data.team is string && (" + n.rule([3]string{it, "request.resource.data.a == 'x'", "request.resource.data.b == 'y'"}, rand.IntN(2) == 0) + ")"
		rule, not = append(rule, s), append(not, op == "!=")
		lines = append(lines, fmt.Sprintf("match /c%d/{id} { allow create: if %s; }", i, s))
	}
	// The condition that picks the side has brackets of its own.
	lines = append(lines, "match /pick/{id} { allow create: if request.resource.data.team is string && request.resource.data.team == (request.auth != null && (request.resource.data.a == 'x' || request.resource.data.b == 'y') ? request.auth.token.team : null); }",
		"match /back/{id} { allow create: if request.resource.data.team is string && request.resource.data.team != (request.resource.data.a == 'x' || request.resource.data.b == 'y' ? null : request.auth.token.team); }")
	d.use(lines...)
	d.whole()
	for _, c := range []struct {
		what string
		who  *Claims
		same string
	}{
		{"somebody of the team", &Claims{Sub: "a", Custom: map[string]any{"team": "red"}}, "yes"},
		{"somebody of another team", &Claims{Sub: "a", Custom: map[string]any{"team": "blue"}}, "no"},
		{"somebody without a team", &Claims{Sub: "a"}, "fail"},
		{"nobody signed in", nil, "no"},
	} {
		for k := range 4 {
			body := map[string]any{"team": "red", "a": []string{"n", "x"}[k%2], "b": []string{"n", "y"}[k/2]}
			yes := func(is bool) string { return map[bool]string{true: "yes", false: "no"}[is] }
			for i, n := range trees {
				if c.same == "fail" && n.hasNot() {
					continue // what a ! makes of a half that failed isn't said
				}
				same := c.same
				if not[i] && same != "fail" {
					same = yes(same == "no")
				}
				want := n.is([3]string{same, yes(k%2 == 1), yes(k/2 == 1)}) == "yes"
				if got := d.may(c.who, "create", fmt.Sprintf("c%d/%s", i, d.id()), body, false); got != want {
					t.Errorf("%s creates %v: allowed %v, want %v as in Firestore, for\nallow create: if %s;", c.what, body, got, want, rule[i])
				}
			}
			for coll, want := range map[string]bool{"pick": c.same == "yes" && k > 0, "back": k > 0 || c.who != nil && c.same == "no"} {
				if got := d.may(c.who, "create", coll+"/"+d.id(), body, false); got != want {
					t.Errorf("%s creates %v in %s: allowed %v, want %v as in Firestore", c.what, body, coll, got, want)
				}
			}
		}
	}
}

// A choice between two values now translates. Every other conditional is
// reported with its line and allows nothing, and the rest of the file is imported.
func TestMissingValueReports(t *testing.T) {
	d := newMissingValueDocs(t)
	conds := []string{
		"(request.auth != null ? %s : 'none') == request.resource.data.team",
		"(request.auth != null ? %s : 'none') != request.resource.data.team",
		"(request.auth != null ? %s : request.resource.data.group) == request.resource.data.team",
		"(request.auth != null ? 1 : 2) == request.resource.data.size",
		"(request.auth != null ? 'red' : 'blue') != 'green'",
		"(request.auth != null ? %s : null) in ['red']",
		"!((request.auth != null ? %s : null) in ['blue'])",
		"(request.auth != null ? %s : null) is string",
		"(request.auth != null ? %s : null).size() == 3",
		"(request.auth != null ? %s : null).matches('r.*')",
		"(request.auth != null ? %s : null) < 'z'",
		"(request.auth != null ? %s : null) + 's' == 'reds'",
		"[(request.auth != null ? %s : null)] == ['red']",
		"exists(/databases/$(database)/documents/teams/$(request.auth != null ? %s : null))",
	}
	lines, at := []string{}, map[int]int{}
	for i, c := range conds {
		if strings.Contains(c, "%s") {
			c = fmt.Sprintf(c, fmt.Sprintf("request.auth.token.t%d", i))
		}
		conds[i] = c
		for range rand.IntN(3) {
			lines = append(lines, "// a line")
		}
		helper := ""
		if rand.IntN(2) == 0 { // in a function
			from := strings.Index(c, "request.auth != null")
			to := from + strings.Index(c[from:], ")")
			helper = " function pick() { return " + c[from:to] + "; }"
			c = c[:from] + "pick()" + c[to:]
			conds[i] = c + " with" + helper
		}
		lines = append(lines, fmt.Sprintf("match /c%d/{id} {%s", i, helper))
		at[i] = 4 + len(lines)
		lines = append(lines, "  allow create: if "+c+";",
			fmt.Sprintf("}\nmatch /or%d/{id} {%s", i, helper),
			"  allow create: if request.resource.data.code == 'yes' || "+c+";",
			fmt.Sprintf("}\nmatch /not%d/{id} {%s", i, helper),
			"  allow create: if !("+c+");", "}")
		lines = strings.Split(strings.Join(lines, "\n"), "\n")
	}
	lines = append(lines, "match /good/{id} { allow create: if request.resource.data.team is string && request.resource.data.team == (request.auth != null ? request.auth.token.team : null); }",
		"match /plain/{id} { allow create: if request.auth != null ? request.resource.data.team == 'red' : request.resource.data.code == 'yes'; }")
	d.use(lines...)
	reported := map[int]bool{}
	for _, is := range d.res.Report.Issues {
		if is.Severity != firestore.SevUntranslated || is.Msg == "" {
			t.Errorf("an issue that isn't about what wasn't translated: %+v", is)
		}
		reported[is.Line] = true
	}
	kept := 5 // the first five choose between two values, which now translate
	for i, c := range conds {
		claims := map[string]any{"team": "red", fmt.Sprintf("t%d", i): "red"}
		body := map[string]any{"team": "red", "group": "red", "size": 1}
		if i < kept {
			for what, line := range map[string]int{"": at[i], " after a ||": at[i] + 3, " in a !": at[i] + 6} {
				if reported[line] {
					t.Errorf("if %s%s: line %d is reported, though a choice of two values translates", c, what, line)
				}
			}
			for _, w := range []*Claims{nil, {Sub: "a", Custom: claims}} {
				signedIn := w != nil
				for _, coll := range []string{"c", "or", "not"} {
					want := missingValueChoiceWant(i, signedIn, coll)
					if got := d.may(w, "create", fmt.Sprintf("%s%d/%s", coll, i, d.id()), body, false); got != want {
						t.Errorf("if %s (%s%d, signed in %v): allowed %v, want %v as in Firestore", c, coll, i, signedIn, got, want)
					}
				}
			}
		} else {
			for what, line := range map[string]int{"": at[i], " after a ||": at[i] + 3, " in a !": at[i] + 6} {
				if !reported[line] {
					t.Errorf("if %s%s: nothing is reported for line %d", c, what, line)
				}
				delete(reported, line)
			}
			for _, w := range []*Claims{nil, {Sub: "a", Custom: claims}} {
				for _, coll := range []string{"c", "or", "not"} {
					if d.may(w, "create", fmt.Sprintf("%s%d/%s", coll, i, d.id()), body, true) {
						t.Errorf("if %s (%s%d): allowed, though it wasn't translated", c, coll, i)
					}
				}
			}
		}
		if !d.may(nil, "create", fmt.Sprintf("or%d/%s", i, d.id()), map[string]any{"code": "yes"}, false) {
			t.Errorf("request.resource.data.code == 'yes' || %s: the first half doesn't count", c)
		}
	}
	if len(reported) > 0 {
		t.Errorf("other lines are reported too: %v", reported)
	}
	r, n := d.res.Report, len(conds)
	wantTranslated, wantPartial, wantDropped := 2+3*kept, n-kept, 2*(n-kept)
	if r.Allows != 3*n+2 || r.Translated != wantTranslated || r.Partial != wantPartial || r.Dropped != wantDropped {
		t.Errorf("the report counts %d rules, %d translated, %d in part and %d dropped, want %d, %d, %d and %d", r.Allows, r.Translated, r.Partial, r.Dropped, 3*n+2, wantTranslated, wantPartial, wantDropped)
	}
	in := &Claims{Sub: "a", Custom: map[string]any{"team": "red"}}
	for _, c := range []struct {
		who  *Claims
		coll string
		body map[string]any
		want bool
	}{
		{in, "good", map[string]any{"team": "red"}, true},
		{in, "good", map[string]any{"team": "blue"}, false},
		{nil, "good", map[string]any{"team": "red"}, false},
		{in, "plain", map[string]any{"team": "red"}, true},
		{in, "plain", map[string]any{"code": "yes"}, false},
		{nil, "plain", map[string]any{"code": "yes"}, true},
		{nil, "plain", map[string]any{"team": "red"}, false},
	} {
		if got := d.may(c.who, "create", c.coll+"/"+d.id(), c.body, false); got != c.want {
			t.Errorf("create in %s of %v by %+v: allowed %v, want %v", c.coll, c.body, c.who, got, c.want)
		}
	}
}

// missingValueChoiceWant is Firestore's answer for the first five conditions of
// TestMissingValueReports, with team, group and the claim all "red" and size 1.
func missingValueChoiceWant(i int, signedIn bool, coll string) bool {
	var yes bool
	switch i {
	case 0: // (auth ? claim : 'none') == team
		yes = signedIn
	case 1: // (auth ? claim : 'none') != team
		yes = !signedIn
	case 2: // (auth ? claim : group) == team
		yes = true
	case 3: // (auth ? 1 : 2) == size
		yes = signedIn
	case 4: // (auth ? 'red' : 'blue') != 'green'
		yes = true
	}
	if coll == "not" {
		return !yes
	}
	return yes
}

// missingValuePlans keeps what the rules plan for a query, which ends there.
type missingValuePlans struct {
	*rules.Engine
	last *rules.Plan
}

func (p missingValuePlans) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	got, err := p.Engine.Plan(ctx, r)
	if err != nil {
		return got, err
	}
	*p.last = got
	return got, fmt.Errorf("%w: the test has the plan", ErrDenied)
}

// missingValueMatches says if a document surely matches a filter: "yes", "no", or "fail" if a field isn't there.
func missingValueMatches(f *rules.Filter, doc map[string]any) string {
	all := func(op string, of []rules.Filter) string {
		n := &missingValueTree{part: 0}
		got := map[string]string{"&&": "yes", "||": "no"}[op]
		for _, in := range of {
			n = &missingValueTree{op: op, x: &missingValueTree{part: 0}, y: &missingValueTree{part: 1}}
			got = n.is([3]string{got, missingValueMatches(&in, doc)})
		}
		return got
	}
	yes := map[bool]string{true: "yes", false: "no"}
	v, err := missingValueAt(doc, f.Field)
	switch {
	case f.Const != nil:
		return yes[*f.Const]
	case f.Not != nil:
		return map[string]string{"yes": "no", "no": "yes", "fail": "fail"}[missingValueMatches(f.Not, doc)]
	case f.And != nil:
		return all("&&", f.And)
	case f.Or != nil:
		return all("||", f.Or)
	case f.Op == "has":
		return yes[err == nil]
	case err != nil:
		return "fail"
	case f.Op == "==":
		return yes[reflect.DeepEqual(v, f.Value)]
	case f.Op == "!=":
		return yes[!reflect.DeepEqual(v, f.Value)]
	}
	return "fail"
}

// A query is decided with the claims of whoever asks, and never lets somebody see all where Firestore wouldn't.
func TestMissingValueQueries(t *testing.T) {
	d := newMissingValueDocs(t)
	last := &rules.Plan{}
	red, blue := "red"+strconv.Itoa(rand.IntN(1e6)), "blue"+strconv.Itoa(rand.IntN(1e6))
	with := func(team any) *Claims { return &Claims{Sub: "a", Custom: map[string]any{"team": team, "group": red}} }
	type one struct {
		what string
		who  *Claims
		all  string // the collections of which they may list everything
	}
	fields := map[string]bool{"mine": true, "others": false}
	try := func(colls string, asks ...one) {
		d.whole()
		d.api.Rules = missingValuePlans{d.eng, last}
		raw, err := json.Marshal(d.res.Manifest)
		if err != nil {
			t.Fatal(err)
		}
		names := regexp.MustCompile(`"([^"\s]{1,60})"`).FindAllStringSubmatch(d.res.Schema+string(raw), -1)
		for _, c := range asks {
			team, err := any(nil), error(nil)
			if c.who != nil {
				team, err = missingValueAt(c.who.Custom, "team")
			}
			for _, coll := range strings.Fields(colls) {
				*last = rules.Plan{}
				status, said := d.send(c.who, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
				same, field := fields[coll]
				want := rules.PlanDenyAll
				if slices.Contains(strings.Fields(c.all), coll) {
					want = rules.PlanAllowAll
				}
				if last.Outcome != want && (!field || last.Outcome != rules.PlanConditional) {
					t.Errorf("%s: a query of %s: the rules say %q, want %q (%d %s)", c.what, coll, last.Outcome, want, status, said)
				}
				if !field || last.Outcome != rules.PlanConditional {
					continue
				}
				if len(last.AllowedBy) > 0 {
					t.Errorf("%s: a query of %s: everything is allowed by %v", c.what, coll, last.AllowedBy)
				}
				// Only documents that Firestore lets them see match.
				for _, more := range []any{nil, true, red} {
					for _, v := range []any{errMissingValue, nil, red, blue, 7.0, true} {
						doc := map[string]any{}
						for _, m := range names {
							if more != nil {
								doc[m[1]] = more
							}
						}
						delete(doc, "team")
						missingValuePut(doc, "team", v)
						_, text := v.(string)
						if text && err == nil && reflect.DeepEqual(v, team) == same {
							continue
						}
						for _, p := range last.Permits {
							if p.Filter != nil && missingValueMatches(p.Filter, doc) == "yes" {
								t.Errorf("%s: a query of %s finds a document with the team %v, which Firestore doesn't show: %s", c.what, coll, v, p.Cedar)
							}
						}
					}
				}
			}
		}
	}
	d.use(missingValueTeam,
		"match /text/{id} { allow list: if team() == '"+red+"'; }",
		"match /not/{id} { allow list: if team() != '"+red+"'; }",
		"match /none/{id} { allow list: if team() == null; }",
		"match /some/{id} { allow list: if null != team(); }")
	try("text not none some",
		one{"the claim is red", with(red), "text some"},
		one{"the claim is blue", with(blue), "not some"},
		one{"the claim is null", with(nil), "not none"},
		one{"no claim", &Claims{Sub: "a"}, ""},
		one{"nobody signed in", nil, "not none"})
	d.use(missingValueTeam,
		"match /none/{id} { allow list: if team() == null; }",
		"match /some/{id} { allow list: if null != team(); }",
		"match /group/{id} { allow list: if request.auth.token.group == team(); }",
		"match /mine/{id} { allow list: if resource.data.team is string && resource.data.team == team(); }",
		"match /others/{id} { allow list: if resource.data.team is string && resource.data.team != team(); }")
	try("none some group mine others",
		one{"the claim is red", with(red), "some group"},
		one{"the claim is blue", with(blue), "some"},
		one{"the claim is null", with(nil), "none"},
		one{"the claim is a number", with(7), "some"},
		one{"the claim is true", with(true), "some"},
		one{"the claim is a list", with([]any{red}), "some"},
		one{"the claim is a map", with(map[string]any{"a": red}), "some"},
		one{"no claim", &Claims{Sub: "a"}, ""},
		one{"nobody signed in", nil, "none"})
}

func TestMissingValueDemo(t *testing.T) {
	d := newMissingValueDocs(t)
	rule := "request.resource.data.team is string && request.resource.data.team == team()"
	d.use(missingValueTeam, "match /plans/{id} { allow create: if "+rule+"; }")
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	say("%s\nallow create: if %s;", missingValueTeam, rule)
	say("the import translates %d of %d rules", d.res.Report.Translated, d.res.Report.Allows)
	for _, c := range []struct {
		what string
		who  *Claims
		want bool
	}{
		{"somebody of team red", &Claims{Sub: "a", Custom: map[string]any{"team": "red"}}, true},
		{"somebody of team blue", &Claims{Sub: "b", Custom: map[string]any{"team": "blue"}}, false},
		{"somebody without a team", &Claims{Sub: "c"}, false},
		{"somebody who isn't signed in", nil, false},
	} {
		got := d.may(c.who, "create", "plans/"+d.id(), map[string]any{"team": "red"}, false)
		say("  %s creates a document of team red: %s", c.what, map[bool]string{true: "allowed", false: "refused"}[got])
		if got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
	d.whole()
}
