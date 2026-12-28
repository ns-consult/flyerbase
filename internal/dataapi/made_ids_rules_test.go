package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// madeIDsDocs is a Data API whose rules come from a firestore.rules file, with a log and no projection.
type madeIDsDocs struct {
	t     *testing.T
	api   *API
	srv   *httptest.Server
	rules madeIDsPlans
	res   *firestore.Result
	n     int
	odd   bool // a claim that isn't what the rules take it for may also make the request a bad one
}

// madeIDsPlans are the rules, and keeps what they plan for a query, which ends there.
type madeIDsPlans struct {
	*rules.Engine
	last *rules.Plan
}

var errMadeIDsPlanned = fmt.Errorf("%w: the test has the plan", ErrDenied)

func (p madeIDsPlans) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	got, err := p.Engine.Plan(ctx, r)
	if err != nil {
		return got, err
	}
	*p.last = got
	return got, errMadeIDsPlanned
}

// madeIDsFile is a rules file with these lines under /databases/{database}/documents.
func madeIDsFile(lines ...string) string {
	return "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + strings.Join(lines, "\n") + "\n  }\n}\n"
}

func newMadeIDsDocs(t *testing.T, lines ...string) *madeIDsDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	d := &madeIDsDocs{t: t, api: &API{Log: l, Source: "//test/made-ids", TrustPayloadHeader: true}}
	d.use(lines...)
	d.srv = httptest.NewServer(d.api.Handler())
	t.Cleanup(d.srv.Close)
	return d
}

// use imports a rules file as `flyerbase rules import` does, and has the Data API ask that from now on.
func (d *madeIDsDocs) use(lines ...string) {
	d.t.Helper()
	src := madeIDsFile(lines...)
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		d.t.Fatalf("%v, with the rules\n%s", err, src)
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
	d.res, d.rules = res, madeIDsPlans{rules.New(rs), new(rules.Plan)}
	d.api.Rules, d.api.Firestore = d.rules, m
}

// whole fails if something in the rules wasn't translated.
func (d *madeIDsDocs) whole() {
	d.t.Helper()
	if r := d.res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		d.t.Fatalf("the import translates %d of %d rules, want all:\n%s", r.Translated, r.Allows, r.Markdown())
	}
}

func (d *madeIDsDocs) send(who *Claims, method, path string, body any) (int, string) {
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

func madeIDsPath(name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/v1/documents/" + strings.Join(segs, "/")
}

// may asks for a create, an update or a delete, and says if the rules allow it. Any other trouble ends the test.
func (d *madeIDsDocs) may(who *Claims, action, name string, body map[string]any) bool {
	d.t.Helper()
	method := map[string]string{"create": http.MethodPost, "update": http.MethodPatch, "delete": http.MethodDelete}[action]
	status, said := d.send(who, method, madeIDsPath(name), body)
	if status != http.StatusForbidden && status/100 != 2 && (status != http.StatusBadRequest || !d.odd) {
		d.t.Fatalf("%s of %q: %d %s", action, name, status, said)
	}
	return status/100 == 2
}

// store writes a document as a server does, which the rules don't hold back.
func (d *madeIDsDocs) store(name string, data map[string]any) {
	d.t.Helper()
	if !d.may(&Claims{Sub: "server", Kind: "workload"}, "create", name, data) {
		d.t.Fatalf("a server can't write %s", name)
	}
}

// id makes up an id that no other document has.
func (d *madeIDsDocs) id() string {
	d.n++
	return "d" + strconv.Itoa(d.n)
}

// madeIDsQuoted writes a text as the rules have it.
func madeIDsQuoted(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\t", `\t`).Replace(s) + "'"
}

// madeIDsPart is one part of a joined text: how a rule names it, and how a request gets its value.
type madeIDsPart struct {
	expr string
	put  func(r *madeIDsRequest, v string)
}

// madeIDsRequest is what somebody sends to create a document.
type madeIDsRequest struct {
	uid, org, id string
	claims, body map[string]any
}

func newMadeIDsRequest() *madeIDsRequest {
	return &madeIDsRequest{uid: "somebody", org: "o", id: "i", claims: map[string]any{"other": "x"}, body: map[string]any{"other": "x"}}
}

func (d *madeIDsDocs) creates(coll string, r *madeIDsRequest) bool {
	return d.may(&Claims{Sub: r.uid, Custom: r.claims}, "create", coll+"/"+r.org+"/items/"+r.id, r.body)
}

var madeIDsParts = []madeIDsPart{
	{"request.auth.uid", func(r *madeIDsRequest, v string) { r.uid = v }},
	{"request.auth.token.team", func(r *madeIDsRequest, v string) { r.claims["team"] = v }},
	{"request.auth.token.at.unit", func(r *madeIDsRequest, v string) { r.claims["at"] = map[string]any{"unit": v} }},
	{"request.resource.data.code", func(r *madeIDsRequest, v string) { r.body["code"] = v }},
	{"request.resource.data.at.code", func(r *madeIDsRequest, v string) { r.body["at"] = map[string]any{"code": v} }},
	{"request.resource.data['m.s']", func(r *madeIDsRequest, v string) { r.body["m.s"] = v }},
	{"org", func(r *madeIDsRequest, v string) { r.org = v }},
}

// madeIDsForms are the ways to compare the path's part $p with the joined text $j, each with what it is if they are
// the same and if they aren't. All are false if the text can't be joined.
var madeIDsForms = []struct {
	rule      string
	same, not bool
}{
	{"$p == $j", true, false},
	{"$p != $j", false, true},
	{"$j == $p", true, false},
	{"$j != $p", false, true},
	{"!($p == $j)", false, true},
	{"!($j != $p)", true, false},
	{"($p) == ($j)", true, false},
	{"!(!($p == $j))", true, false},
	{"!($p == $j || $p == '~~~')", false, true},
	{"$p == $j ? true : false", true, false},
}

func madeIDsRule(form, part, joined string) string {
	return strings.NewReplacer("$p", part, "$j", joined).Replace(form)
}

// madeIDsSum joins expressions with +, here and there with brackets.
func madeIDsSum(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	if len(parts) == 2 || rand.IntN(2) == 0 {
		return strings.Join(parts, []string{" + ", "+", "\n + "}[rand.IntN(3)])
	}
	at := 1 + rand.IntN(len(parts)-1)
	group := func(p []string) string {
		if len(p) == 1 {
			return p[0]
		}
		return "(" + madeIDsSum(p) + ")"
	}
	return group(parts[:at]) + " + " + group(parts[at:])
}

// madeIDsOther is an id that is a little different from the joined text.
func madeIDsOther(id string) string {
	runes := []rune(id)
	switch rand.IntN(7) {
	case 0:
		return id + "x"
	case 1:
		return "x" + id
	case 2:
		return id + "-"
	case 3:
		slices.Reverse(runes)
		return string(runes)
	case 4:
		return strings.NewReplacer("é", "e\u0301", "e\u0301", "é", "a", "A").Replace(id)
	case 5:
		return strings.Replace(id, "-", "", 1) + "é"
	}
	return string(runes[:max(1, len(runes)-1)])
}

// An id is allowed if it is exactly the joined text, whatever the parts are and however they are compared.
func TestMadeIDsAnswers(t *testing.T) {
	d := newMadeIDsDocs(t, "match /none/{id} { allow read: if true; }")
	values := []string{"", "-", "a", "b", "a-b", "-a", "news", "é", "e\u0301", "😀", "日本", "*", "A", " ", `'`, `"`, `\`, "$(id)", "_", "+", "7", "null"}
	type one struct {
		coll, rule, text string
		req              *madeIDsRequest
		form             int
	}
	const all = 260
	var cases []one
	var lines []string
	for len(cases) < all {
		n := len(cases)
		size := 2 + n%7
		c := one{coll: fmt.Sprintf("c%d", n), form: rand.IntN(len(madeIDsForms)), req: newMadeIDsRequest()}
		if n%3 > 0 { // mostly the two that matter most
			c.form = n % 3 % 2
		}
		got := map[int]string{}
		var exprs []string
		for i := range size {
			v := values[rand.IntN(len(values))]
			k := rand.IntN(len(madeIDsParts) + 3)
			if i == 0 {
				k = n % len(madeIDsParts) // each of them is there often enough
			}
			if k >= len(madeIDsParts) {
				exprs, c.text = append(exprs, madeIDsQuoted(v)), c.text+v
				continue
			}
			if old, twice := got[k]; twice {
				v = old
			} else if v == "" && (k == 0 || k == 6) {
				v = "u" // nobody's uid is empty, and no part of a path
			}
			got[k] = v
			madeIDsParts[k].put(c.req, v)
			exprs, c.text = append(exprs, madeIDsParts[k].expr), c.text+v
		}
		if c.text == "" || strings.Trim(c.text, "_") == "" || c.text == "." || c.text == ".." {
			continue
		}
		c.rule = madeIDsRule(madeIDsForms[c.form].rule, "id", madeIDsSum(exprs))
		lines = append(lines, "match /"+c.coll+"/{org}/items/{id} { allow create: if "+c.rule+"; }")
		cases = append(cases, c)
	}
	d.use(lines...)
	d.whole()
	for _, c := range cases {
		f := madeIDsForms[c.form]
		other := madeIDsOther(c.text)
		for other == c.text { // turned around it can be the same
			other = madeIDsOther(c.text)
		}
		for _, id := range []string{c.text, other} {
			c.req.id = id
			want := f.not
			if id == c.text {
				want = f.same
			}
			if got := d.creates(c.coll, c.req); got != want {
				t.Errorf("if %s: %q is allowed: %v, want %v as in Firestore, where the joined text is %q (%+v)", c.rule, id, got, want, c.text, *c.req)
			}
		}
	}

	// The part of the path can be one further up, and the document's own id a part of the text.
	d.use("match /up/{org}/items/{id} { allow create: if org == id + '-' + request.resource.data.code; }",
		"match /texts/{org}/items/{id} { allow create: if id == 'a' + '-b'; }",
		"match /self/{org}/items/{id} { allow create: if id == id + request.resource.data.code; }")
	d.whole()
	for _, c := range []struct {
		coll, org, id, code string
		want                bool
	}{
		{"up", "i1-news", "i1", "news", true}, {"up", "i1-news", "i2", "news", false}, {"up", "i1", "i1-news", "news", false},
		{"texts", "o", "a-b", "", true}, {"texts", "o", "a-", "", false}, {"texts", "o", "-b", "", false},
		{"self", "o", "i", "", true}, {"self", "o2", "i", "i", false},
	} {
		r := &madeIDsRequest{uid: "u", org: c.org, id: c.id, body: map[string]any{"code": c.code}}
		if got := d.creates(c.coll, r); got != c.want {
			t.Errorf("%s/%s/items/%s with the code %q is allowed: %v, want %v", c.coll, c.org, c.id, c.code, got, c.want)
		}
	}
}

// A part that isn't a text makes the comparison fail, with != and a ! in front too.
func TestMadeIDsWithoutText(t *testing.T) {
	d := newMadeIDsDocs(t, "match /none/{id} { allow read: if true; }")
	var lines []string
	exprs := map[string]string{
		"field": "request.resource.data.code", "deep": "request.resource.data.at.code", "claim": "request.auth.token.team",
		"unit": "request.auth.token.at.unit",
	}
	sums := []string{"request.auth.uid + '-' + $x", "$x + request.auth.uid", "'u-' + $x + '-' + org", "$x + ''"}
	for name, expr := range exprs {
		for i, f := range madeIDsForms {
			for j, sum := range sums {
				lines = append(lines, fmt.Sprintf("match /%s%dx%d/{org}/items/{id} { allow create: if %s; }", name, i, j, madeIDsRule(f.rule, "id", strings.ReplaceAll(sum, "$x", expr))))
			}
		}
		lines = append(lines, "match /"+name+"or/{org}/items/{id} { allow create: if id != 'u-' + "+expr+" || org == 'o'; }",
			"match /"+name+"ro/{org}/items/{id} { allow create: if org == 'o' || id == 'u-' + "+expr+"; }")
	}
	d.use(lines...)
	d.whole()
	put := func(name string, r *madeIDsRequest, v any) {
		switch name {
		case "field":
			r.body["code"] = v
		case "deep":
			r.body["at"] = map[string]any{"code": v}
		case "claim":
			r.claims["team"] = v
		case "unit":
			r.claims["at"] = map[string]any{"unit": v}
		}
	}
	for name := range exprs {
		for what, c := range map[string]struct {
			v   any
			ids []string
		}{
			"nothing":   {nil, []string{"u-", "u", "u--o", "u-null", "x"}},
			"null":      {nil, []string{"u-", "u", "u-null", "nullu", "u-null-o", "null", "x"}},
			"a number":  {7, []string{"u-7", "7u", "u-7-o", "7", "x"}},
			"a boolean": {true, []string{"u-true", "trueu", "u-true-o", "true", "x"}},
			"a map":     {map[string]any{"code": "a"}, []string{"u-a", "au", "u-a-o", "a", "x"}},
			"a list":    {[]any{"a"}, []string{"u-a", "au", "u-a-o", "a", "x"}},
		} {
			d.odd = what != "nothing" && (name == "claim" || name == "unit")
			ask := func(coll, id string) bool {
				r := &madeIDsRequest{uid: "u", org: "o", id: id, claims: map[string]any{}, body: map[string]any{}}
				if what != "nothing" {
					put(name, r, c.v)
				}
				return d.creates(coll, r)
			}
			for i, f := range madeIDsForms {
				j := rand.IntN(len(sums))
				for _, id := range c.ids {
					if ask(fmt.Sprintf("%s%dx%d", name, i, j), id) {
						t.Errorf("if %s with %s for it: %s is allowed, want no", madeIDsRule(f.rule, "id", strings.ReplaceAll(sums[j], "$x", exprs[name])), what, id)
					}
				}
			}
			if !d.odd && (!ask(name+"or", d.id()) || !ask(name+"ro", d.id())) {
				t.Errorf("%s is %s: the other side of a || doesn't count", exprs[name], what)
			}
		}
		// With a text in its place the same rules say yes and no.
		d.odd = false
		for j, id := range []string{"u-a", "au", "u-a-o", "a"} {
			for i, f := range madeIDsForms {
				for _, at := range []string{id, "x"} {
					r := &madeIDsRequest{uid: "u", org: "o", id: at, claims: map[string]any{}, body: map[string]any{}}
					put(name, r, "a")
					if got, want := d.creates(fmt.Sprintf("%s%dx%d", name, i, j), r), at == id && f.same || at != id && f.not; got != want {
						t.Errorf("if %s with a for it: %s is allowed: %v, want %v", madeIDsRule(f.rule, "id", strings.ReplaceAll(sums[j], "$x", exprs[name])), at, got, want)
					}
				}
			}
		}
	}

	// Nobody is signed in, there is no new document, or somebody else's claims.
	d.use("match /a/{id} { allow create: if id != 'x' + request.auth.uid; }",
		"match /b/{id} { allow create: if id != 'x' + request.auth.token.team; }",
		"match /c/{id} { allow delete: if id != 'x' + request.resource.data.code; }",
		"match /d/{id} { allow delete: if id == request.auth.uid + '-' + request.auth.token.team; }")
	d.whole()
	d.store("c/1", map[string]any{"code": "a"})
	d.store("d/u-red", map[string]any{})
	d.store("d/u-blue", map[string]any{})
	red := map[string]any{"team": "red"}
	for _, c := range []struct {
		who          *Claims
		action, name string
		want         bool
	}{
		{nil, "create", "a/1", false},
		{nil, "create", "a/x", false},
		{&Claims{Sub: "u"}, "create", "a/xu", false},
		{&Claims{Sub: "u"}, "create", "a/2", true},
		{nil, "create", "b/1", false},
		{&Claims{Sub: "u", Custom: red}, "create", "b/2", true},
		// The user that an agent acts for has the user's id, and doesn't get the agent's claims.
		{&Claims{Sub: "agent", Kind: "agent", ActOnBehalf: "u", Custom: red}, "create", "b/3", false},
		{&Claims{Sub: "agent", Kind: "agent", ActOnBehalf: "u"}, "create", "a/xu", false},
		{&Claims{Sub: "u", Custom: red}, "delete", "c/1", false},
		{&Claims{Sub: "u", Custom: red}, "delete", "d/u-blue", false},
		{&Claims{Sub: "u", Custom: red}, "delete", "d/u-red", true},
	} {
		if got := d.may(c.who, c.action, c.name, map[string]any{"team": "red", "uid": "u"}); got != c.want {
			t.Errorf("%s of %s by %+v is allowed: %v, want %v", c.action, c.name, c.who, got, c.want)
		}
	}
}

// An update is about the document as it will be, and each write of a batch about its own.
func TestMadeIDsUpdates(t *testing.T) {
	const rule = "if request.auth != null && id == request.auth.uid + '-' + request.resource.data.code;"
	d := newMadeIDsDocs(t, "match /pairs/{id} { allow create, update: "+rule+" }", "match /gone/{id} { allow delete: "+rule+" }")
	d.whole()
	alice := &Claims{Sub: "alice"}
	for i, c := range []struct {
		mask string
		body map[string]any
		want int
	}{
		{"n", map[string]any{"n": 2}, 200},
		{"code", map[string]any{"code": "blog"}, 403},
		{"code", map[string]any{"code": "news"}, 200},
		{"code,n", map[string]any{"code": "news", "n": 3}, 200},
		{"n,code", map[string]any{"code": "news2", "n": 3}, 403},
		{"code", map[string]any{}, 403},
		{"code", map[string]any{"code": 7}, 403},
		{"code", map[string]any{"code": nil}, 403},
		{"n", map[string]any{}, 200},
	} {
		coll := fmt.Sprintf("p%d", i)
		d.use("match /" + coll + "/{id} { allow update: " + rule + " }")
		for _, doc := range []struct {
			id, code string
			fits     bool
		}{{"alice-news", "news", true}, {"alice-blog", "news", false}} {
			d.store(coll+"/"+doc.id, map[string]any{"code": doc.code, "n": 1})
			want := c.want
			if !doc.fits { // the id doesn't fit before, and only a new code makes it fit
				want = http.StatusForbidden
				if c.body["code"] == "blog" {
					want = http.StatusOK
				}
			}
			q := "?" + url.Values{"updateMask": {c.mask}}.Encode()
			if status, said := d.send(alice, http.MethodPatch, madeIDsPath(coll+"/"+doc.id)+q, c.body); status != want {
				t.Errorf("%s has the code %s and gets %v for %s: %d %s, want %d", doc.id, doc.code, c.body, c.mask, status, said, want)
			}
		}
	}

	d.use("match /pairs/{id} { allow create, update: "+rule+" }", "match /gone/{id} { allow delete: "+rule+" }")
	d.store("gone/alice-news", map[string]any{"code": "news"})
	if d.may(alice, "delete", "gone/alice-news", nil) {
		t.Error("a delete has no new document, and its field is joined anyway")
	}
	create := func(id, code string) any {
		return map[string]any{"path": "pairs/" + id, "op": "create", "data": map[string]any{"code": code}}
	}
	for i, c := range []struct {
		writes []any
		want   int
	}{
		{[]any{create("alice-a1", "a1"), create("alice-b1", "b1")}, 200},
		{[]any{create("alice-a2", "b2"), create("alice-b2", "a2")}, 403},
		{[]any{create("alice-a3", "a3"), create("bob-b3", "b3")}, 403},
		{[]any{create("alice-a4", "a4"), create("alice-b4", "a4")}, 403},
	} {
		if status, said := d.send(alice, http.MethodPost, "/v1/batch", map[string]any{"writes": c.writes}); status != c.want {
			t.Errorf("batch %d: %d %s, want %d", i, status, said, c.want)
		}
	}
}

// Many joined texts in one file, through functions and let: each is of its own parts, in their order.
func TestMadeIDsApart(t *testing.T) {
	d := newMadeIDsDocs(t,
		`function key(a, b) { return a + '-' + b; }
		function mine(id, x) { let start = request.auth.uid + '-'; let all = start + x; return id == all; }
		match /ab/{id} { allow create: if id == key(request.resource.data.a, request.resource.data.b); }
		match /ba/{id} { allow create: if id == key(request.resource.data.b, request.resource.data.a); }
		match /aa/{id} { allow create: if key(request.resource.data.a, request.resource.data.a) == id; }
		match /mine/{id} { allow create: if mine(id, request.resource.data.a); }
		match /under/{id} { allow create: if id == request.resource.data.a + '_' + request.resource.data.b; }
		match /plain/{id} { allow create: if id == request.resource.data.a + request.resource.data.b; }
		match /both/{id} {
			allow create: if id == key(request.resource.data.a, request.resource.data.b) && request.resource.data.a == 'x' && request.resource.data.n > 1;
			match /sub/{sub} {
				allow create: if sub == id + request.resource.data.a && id != sub + request.resource.data.b;
			}
		}
		match /up/{id}/sub/{sub} { allow create: if id == 'p' + request.resource.data.a && sub != 'p' + request.resource.data.a; }
		match /down/{id}/sub/{sub} { allow create: if sub == 'p' + request.resource.data.a; }
		match /either/{id} { allow create: if id == 'a' + request.resource.data.a || id == 'b' + request.resource.data.a; }`,
		`match /claim/{id} { allow create: if id == request.auth.token.a + '-' + request.resource.data.a; }
		match /upper/{id} {
			function sum() { return request.auth.uid + request.resource.data.a; }
			allow create: if id == sum() && !(id == sum() + 'x');
		}`)
	d.whole()
	who := &Claims{Sub: "u", Custom: map[string]any{"a": "t"}}
	for _, c := range []struct {
		name string
		a, b string
		want bool
	}{
		{"ab/x-y", "x", "y", true}, {"ab/y-x", "x", "y", false}, {"ba/y-x", "x", "y", true}, {"ba/x-y", "x", "y", false},
		{"aa/x-x", "x", "y", true}, {"aa/x-y", "x", "y", false}, {"mine/u-x", "x", "y", true}, {"mine/u-y", "x", "y", false}, {"mine/ux", "x", "y", false},
		{"under/x_y", "x", "y", true}, {"under/x-y", "x", "y", false}, {"plain/xy", "x", "y", true}, {"plain/x-y", "x", "y", false},
		// As in Firestore, two texts with a - in them can make the same id.
		{"ab/x-y-z", "x-y", "z", true}, {"ab/x-y-z", "x", "y-z", true}, {"ab/x-y-z", "x", "y", false},
		{"both/x-y", "x", "y", true}, {"both/z-y", "z", "y", false}, {"both/i/sub/ix", "x", "y", true}, {"both/i/sub/xi", "x", "y", false},
		{"both/ix/sub/ix", "", "", false}, {"both/i/sub/i", "", "x", true},
		{"up/px/sub/i", "x", "", true}, {"up/i/sub/px", "x", "", false}, {"up/px/sub/px", "x", "", false}, {"down/i/sub/px", "x", "", true}, {"down/px/sub/i", "x", "", false},
		{"either/ax", "x", "y", true}, {"either/bx", "x", "y", true}, {"either/cx", "x", "y", false},
		{"claim/t-x", "x", "y", true}, {"claim/x-x", "x", "y", false}, {"claim/u-x", "x", "y", false},
		{"upper/ux", "x", "y", true}, {"upper/uxx", "x", "y", false},
	} {
		body := map[string]any{"a": c.a, "b": c.b, "n": 2}
		got := d.may(who, "create", c.name, body)
		if got != c.want {
			t.Errorf("%s with %v is allowed: %v, want %v", c.name, body, got, c.want)
		}
		if got && !d.may(&Claims{Sub: "server", Kind: "workload"}, "delete", c.name, nil) {
			t.Fatalf("a server can't delete %s", c.name)
		}
	}
}

// What the Data API joins for the rules can't be sent along in its place.
func TestMadeIDsNotFromOutside(t *testing.T) {
	d := newMadeIDsDocs(t,
		"match /a/{id} { allow create: if id == request.auth.uid + '-' + request.resource.data.code; }",
		"match /b/{id} { allow create: if id == request.auth.token.org + '-' + request.resource.data.code; }",
		"match /c/{id} { allow delete: if id == 'z' + request.auth.uid; }")
	d.whole()
	raw, err := json.Marshal(d.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"code", "org", "id"}
	for _, m := range regexp.MustCompile(`"([^"\s]{1,60})"`).FindAllStringSubmatch(d.res.Schema+string(raw), -1) {
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	for i, right := range []any{"id", true} { // the text that would do, or that it fits
		for j, deep := range []int{0, 1, 2} {
			id := fmt.Sprintf("taken%d%d", i, j)
			v := right
			if v == "id" {
				v = id
			}
			for range deep {
				inner := map[string]any{}
				for _, n := range names {
					inner[n] = v
				}
				v = inner
			}
			doc := map[string]any{}
			for _, n := range names {
				doc[n] = v
			}
			doc["code"], doc["org"] = "no", "no"
			who := &Claims{Sub: "u", Custom: doc}
			for _, c := range []string{"a", "b"} {
				// It can also refuse such a document as one that can't be.
				if status, said := d.send(who, http.MethodPost, madeIDsPath(c+"/"+id), doc); status/100 != 4 {
					t.Errorf("%s/%s, whose parts make another id, with %v beside them: %d %s, want it refused", c, id, v, status, said)
				}
			}
			d.store("c/"+id, map[string]any{})
			if status, said := d.send(who, http.MethodDelete, madeIDsPath("c/"+id), nil); status/100 != 4 {
				t.Errorf("a delete of c/%s with the claims %v: %d %s, want it refused", id, doc, status, said)
			}
		}
	}
	if !d.may(&Claims{Sub: "u"}, "create", "a/u-ok", map[string]any{"code": "ok"}) {
		t.Error("the id that fits isn't allowed")
	}
}

// A query is decided with the claims and the path that it has.
func TestMadeIDsQueries(t *testing.T) {
	d := newMadeIDsDocs(t,
		"match /a/{org}/items/{id} { allow list: if org == 'team-' + request.auth.token.team; }",
		"match /b/{org}/items/{id} { allow list: if org != request.auth.uid + '-' + request.auth.token.team; }",
		"match /c/{id} { allow list: if id != 'x' + request.auth.uid; }",
		"match /d/{org}/items/{id} { allow list: if org != 'x' + id; }",
		"match /e/{org}/items/{id} { allow list: if org != 'x' + request.resource.data.code; }")
	d.whole()
	red := map[string]any{"team": "red"}
	for _, c := range []struct {
		who  *Claims
		coll string
		want rules.PlanOutcome
	}{
		{&Claims{Sub: "u", Custom: red}, "a/team-red/items", rules.PlanAllowAll},
		{&Claims{Sub: "u", Custom: red}, "a/team-blue/items", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "a/team-/items", rules.PlanDenyAll},
		{nil, "a/team-/items", rules.PlanDenyAll},
		{&Claims{Sub: "u", Custom: red}, "b/v-red/items", rules.PlanAllowAll},
		{&Claims{Sub: "u", Custom: red}, "b/u-red/items", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "b/v-red/items", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "c", rules.PlanDenyAll}, // no document's id is known then
		{&Claims{Sub: "u"}, "d/o/items", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "e/o/items", rules.PlanDenyAll},
	} {
		*d.rules.last = rules.Plan{}
		status, said := d.send(c.who, http.MethodPost, "/v1/query", map[string]any{"collection": c.coll, "limit": 5})
		if got := d.rules.last.Outcome; got != c.want {
			t.Errorf("a query of %s by %+v: the rules say %q, want %q (%d %s)", c.coll, c.who, got, c.want, status, said)
		}
	}
}

func TestMadeIDsDemo(t *testing.T) {
	const cond = "id == request.auth.uid + '-' + request.resource.data.code"
	d := newMadeIDsDocs(t, "match /pairs/{id} { allow create, update: if "+cond+"; }")
	d.whole()
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	say("allow create, update: if %s;", cond)
	for _, c := range []struct {
		who, action, id string
		code            any
		want            bool
	}{
		{"alice", "create", "alice-news", "news", true},
		{"alice", "create", "bob-news", "news", false},
		{"alice", "create", "alice-blog", "news", false},
		{"alice", "create", "alice-7", 7, false},
		{"alice", "create", "alice-é-😀", "é-😀", true},
		{"alice", "update", "alice-news", "blog", false},
	} {
		got := d.may(&Claims{Sub: c.who}, c.action, "pairs/"+c.id, map[string]any{"code": c.code})
		say("  %s: %s pairs/%s with the code %v: %s", c.who, c.action, c.id, c.code, map[bool]string{true: "allowed", false: "refused"}[got])
		if got != c.want {
			t.Errorf("%s of pairs/%s with %v: %v, want %v", c.action, c.id, c.code, got, c.want)
		}
	}
}
