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
	"unicode/utf16"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// cutTextDocs is a Data API whose rules come from a firestore.rules file, with a log and no projection.
type cutTextDocs struct {
	t     *testing.T
	api   *API
	srv   *httptest.Server
	rules cutTextPlans
	res   *firestore.Result
	n     int
	odd   bool // a claim that isn't what the rules take it for may also make the request a bad one
}

// cutTextPlans are the rules, and keeps what they plan for a query, which ends there.
type cutTextPlans struct {
	*rules.Engine
	last *rules.Plan
}

var errCutTextPlanned = fmt.Errorf("%w: the test has the plan", ErrDenied)

func (p cutTextPlans) Plan(ctx context.Context, r rules.PlanRequest) (rules.Plan, error) {
	got, err := p.Engine.Plan(ctx, r)
	if err != nil {
		return got, err
	}
	*p.last = got
	return got, errCutTextPlanned
}

// cutTextFile is a rules file with these lines under /databases/{database}/documents.
func cutTextFile(lines ...string) string {
	return "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + strings.Join(lines, "\n") + "\n  }\n}\n"
}

func newCutTextDocs(t *testing.T, lines ...string) *cutTextDocs {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	d := &cutTextDocs{t: t, api: &API{Log: l, Source: "//test/cut-text", TrustPayloadHeader: true}}
	d.use(lines...)
	d.srv = httptest.NewServer(d.api.Handler())
	t.Cleanup(d.srv.Close)
	return d
}

// use imports a rules file as `flyerbase rules import` does, and has the Data API ask that from now on.
func (d *cutTextDocs) use(lines ...string) {
	d.t.Helper()
	src := cutTextFile(lines...)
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
	d.res, d.rules = res, cutTextPlans{rules.New(rs), new(rules.Plan)}
	d.api.Rules, d.api.Firestore = d.rules, m
}

// whole fails if something in the rules wasn't translated.
func (d *cutTextDocs) whole() {
	d.t.Helper()
	if r := d.res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		d.t.Fatalf("the import translates %d of %d rules, want all:\n%s", r.Translated, r.Allows, r.Markdown())
	}
}

func (d *cutTextDocs) send(who *Claims, method, path string, body any) (int, string) {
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

func cutTextPath(name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/v1/documents/" + strings.Join(segs, "/")
}

// may asks for a create, an update or a delete, and says if the rules allow it. Any other trouble ends the test.
func (d *cutTextDocs) may(who *Claims, action, name string, body map[string]any) bool {
	d.t.Helper()
	method := map[string]string{"create": http.MethodPost, "update": http.MethodPatch, "delete": http.MethodDelete}[action]
	status, said := d.send(who, method, cutTextPath(name), body)
	if status != http.StatusForbidden && status/100 != 2 && (status != http.StatusBadRequest || !d.odd) {
		d.t.Fatalf("%s of %q: %d %s", action, name, status, said)
	}
	return status/100 == 2
}

// store writes a document as a server does, which the rules don't hold back.
func (d *cutTextDocs) store(name string, data map[string]any) {
	d.t.Helper()
	if !d.may(&Claims{Sub: "server", Kind: "workload"}, "create", name, data) {
		d.t.Fatalf("a server can't write %s", name)
	}
}

// id makes up an id that no other document has.
func (d *cutTextDocs) id() string {
	d.n++
	return "d" + strconv.Itoa(d.n)
}

// cutTextIs is the part of s that Firestore's own emulator (1.20.4, 28 December 2026) gives for s[from:to], where -1
// is a bound that isn't there. It counts UTF-16 units. ok is false where that is an error.
func cutTextIs(s string, from, to int) (part []uint16, ok bool) {
	u := utf16.Encode([]rune(s))
	begin, end := max(from, 0), to
	if to < 0 {
		end = len(u)
	}
	if from >= 0 && from >= len(u) || to == 0 || end > len(u) || end < begin {
		return nil, false
	}
	return u[begin:end], true
}

func cutTextRange(from, to int) string {
	s := "["
	if from >= 0 {
		s += strconv.Itoa(from)
	}
	s += ":"
	if to >= 0 {
		s += strconv.Itoa(to)
	}
	return s + "]"
}

// cutTextQuoted writes a text as the rules have it.
func cutTextQuoted(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\t", `\t`).Replace(s) + "'"
}

// cutTextForms are the ways to compare, each with what it is if the parts are the same and if they aren't. All are
// false if there is no such part.
var cutTextForms = []struct {
	rule      string // with the range as $r and the text as $t
	same, not bool
}{
	{"$r == $t", true, false},
	{"$r != $t", false, true},
	{"$t == $r", true, false},
	{"$t != $r", false, true},
	{"!($r == $t)", false, true},
	{"!($r != $t)", true, false},
	{"!(!($t == $r))", true, false},
	{"($r == $t) && !($r != $t)", true, false},
	{"!($r == $t || $r == '~~~')", false, true},
	{"$r == $t ? true : false", true, false},
}

func cutTextRule(form, rng, text string) string {
	return strings.NewReplacer("$r", rng, "$t", cutTextQuoted(text)).Replace(form)
}

// cutTextSources are the values that a range can be of. ask puts the text (or something else) there, and says if a
// rule about it allows the request.
var cutTextSources = []struct {
	rule, action, expr string
	noText             bool // there can be something else than a text
	ask                func(d *cutTextDocs, coll string, v any) bool
}{
	{"/$c/{id}", "create", "id", false, func(d *cutTextDocs, coll string, v any) bool {
		return d.may(&Claims{Sub: "u"}, "create", coll+"/"+v.(string), map[string]any{})
	}},
	{"/$c/{id}", "create, update", "request.resource.data.code", true, func(d *cutTextDocs, coll string, v any) bool {
		return d.may(&Claims{Sub: "u"}, "create", coll+"/"+d.id(), map[string]any{"code": v, "other": "aaaaaa"})
	}},
	{"/$c/{id}", "delete", "resource.data.code", true, func(d *cutTextDocs, coll string, v any) bool {
		name := coll + "/" + d.id()
		d.store(name, map[string]any{"code": v, "other": "aaaaaa"})
		return d.may(&Claims{Sub: "u"}, "delete", name, nil)
	}},
	{"/$c/{id}", "update", "resource.data.at.code", true, func(d *cutTextDocs, coll string, v any) bool {
		name := coll + "/" + d.id()
		d.store(name, map[string]any{"at": map[string]any{"code": v}, "code": "aaaaaa"})
		return d.may(&Claims{Sub: "u"}, "update", name, map[string]any{"at": map[string]any{"code": "bbbbbb"}})
	}},
	{"/$c/{id}", "create", "request.auth.token.org", true, func(d *cutTextDocs, coll string, v any) bool {
		return d.may(&Claims{Sub: "u", Custom: map[string]any{"org": v, "other": "aaaaaa"}}, "create", coll+"/"+d.id(), map[string]any{})
	}},
	{"/$c/{org}/items/{id}", "create", "org", false, func(d *cutTextDocs, coll string, v any) bool {
		return d.may(&Claims{Sub: "u"}, "create", coll+"/"+v.(string)+"/items/"+d.id(), map[string]any{})
	}},
	{"/$c/{id}", "create", "request.auth.uid", false, func(d *cutTextDocs, coll string, v any) bool {
		return d.may(&Claims{Sub: v.(string)}, "create", coll+"/"+d.id(), map[string]any{})
	}},
}

// Every range of every kind of text, compared in every way, is what Firestore says.
func TestCutTextAnswers(t *testing.T) {
	d := newCutTextDocs(t, "match /none/{id} { allow read: if true; }")
	letters := []string{"a", "b", "c", "A", "é", "ß", "😀", "日", "-", "e\u0301"}
	for _, s := range cutTextSources {
		type one struct {
			coll, rule, text string
			from, to, form   int
			part             string
		}
		var all []one
		var lines []string
		add := func(from, to, form int, text, part string) {
			c := one{coll: fmt.Sprintf("c%d", len(all)), from: from, to: to, form: form, text: text, part: part}
			c.rule = cutTextRule(cutTextForms[form].rule, s.expr+cutTextRange(from, to), part)
			lines = append(lines, "match "+strings.ReplaceAll(s.rule, "$c", c.coll)+" { allow "+s.action+": if "+c.rule+"; }")
			all = append(all, c)
		}
		for i := range 70 {
			from, to := rand.IntN(5)-1, rand.IntN(6)-1
			text := ""
			for range 1 + rand.IntN(5) {
				text += letters[rand.IntN(len(letters))]
			}
			part := "a"
			// Mostly the part that is there, or one that is there in another place.
			if u, ok := cutTextIs(text, from, to); ok && i%4 > 0 {
				part = string(utf16.Decode(u))
			} else if i%4 == 1 {
				part = text
			}
			add(from, to, i%len(cutTextForms), text, part)
		}
		// The cases in which a slip shows, each with == and with !=.
		for form := range 2 {
			for _, c := range []struct {
				from, to   int
				text, part string
			}{
				{0, 2, "aa", "aa"}, {0, 2, "aab", "aa"}, {0, 2, "a", "a"}, {0, 2, "a", "aa"}, {0, 2, "ab", "a"}, {0, 2, "ab", "aba"},
				{1, 3, "abc", "bc"}, {1, 3, "ab", "b"}, {1, -1, "abc", "bc"}, {1, -1, "a", ""}, {2, -1, "a", ""}, {-1, 2, "abc", "ab"},
				{-1, 2, "a", "a"}, {-1, -1, "abc", "abc"}, {-1, -1, "abc", "ab"}, {2, 1, "aaa", ""}, {1, 1, "a", ""}, {1, 1, "ab", ""},
				{2, 2, "abc", "c"}, {0, 0, "ab", ""}, {-1, 0, "ab", ""}, {0, 1, "😀x", "😀"}, {0, 1, "😀x", "\ufffd"}, {0, 2, "😀x", "😀"},
				{2, 3, "😀x", "x"}, {1, 2, "😀x", "x"}, {1, 2, "\ufffd\ufffdx", "\ufffd"}, {0, 4, "😀😀", "😀😀"}, {1, 3, "xéß", "éß"},
				{0, 1, "é", "e"}, {0, 1, "e\u0301", "é"}, {0, 2, "e\u0301", "é"}, {0, 1, "*x", "*"}, {0, 1, "ax", "*"}, {0, 2, `a\b`, `a\`},
				{0, 2, `a"b`, `a"`}, {0, 2, "a'b", "a'"}, {0, 2, "AAb", "aa"}, {0, 9223372036854775807, "abc", "abc"}, {0, 4294967298, "ab", "ab"},
				{4294967296, -1, "ab", "ab"},
			} {
				add(c.from, c.to, form, c.text, c.part)
			}
		}
		d.use(lines...)
		d.whole()
		for _, c := range all {
			part, ok := cutTextIs(c.text, c.from, c.to)
			f := cutTextForms[c.form]
			want := ok && f.not
			if ok && slices.Equal(part, utf16.Encode([]rune(c.part))) {
				want = f.same
			}
			if got := s.ask(d, c.coll, c.text); got != want {
				t.Errorf("%s: if %s: with %q it is allowed: %v, want %v as in Firestore", s.action, c.rule, c.text, got, want)
			}
		}
	}
}

// Without a text there is no part of it: neither == nor != holds, and other parts of the rule still count.
func TestCutTextWithoutText(t *testing.T) {
	d := newCutTextDocs(t, "match /none/{id} { allow read: if true; }")
	for _, s := range cutTextSources {
		var lines []string
		for i, f := range cutTextForms {
			for j, rng := range []string{"[0:1]", "[0:]", "[:1]", "[:]"} {
				where := "match " + strings.ReplaceAll(s.rule, "$c", fmt.Sprintf("c%dr%d", i, j))
				lines = append(lines, where+" { allow "+s.action+": if "+cutTextRule(f.rule, s.expr+rng, "7")+"; }")
			}
		}
		or := "match " + strings.ReplaceAll(s.rule, "$c", "or")
		lines = append(lines, or+" { allow "+s.action+": if "+s.expr+"[0:1] != '7' || request.auth.uid == 'u'; }")
		d.use(lines...)
		d.whole()
		values := map[string]any{"null": nil, "a number": 7, "a boolean": true, "a map": map[string]any{"code": "abc"}, "an empty text, from 0": ""}
		if !s.noText {
			continue // its rules were translated, and there is always a text
		}
		d.odd = strings.Contains(s.expr, "token")
		for what, v := range values {
			for i, f := range cutTextForms {
				for j := range 4 {
					if v == "" && j == 3 { // [:] of an empty text is an empty text
						continue
					}
					if s.ask(d, fmt.Sprintf("c%dr%d", i, j), v) {
						t.Errorf("%s: if %s: with %s it is allowed, want no", s.action, cutTextRule(f.rule, s.expr+[]string{"[0:1]", "[0:]", "[:1]", "[:]"}[j], "7"), what)
					}
				}
			}
			if !s.ask(d, "or", v) && !d.odd {
				t.Errorf("%s of %s: the other side of a || doesn't count", s.expr, what)
			}
		}
		for form, want := range []bool{true, false} { // == '7' of a text that is there, so that the above says something
			if got := s.ask(d, fmt.Sprintf("c%dr0", form), "7"); got != want {
				t.Errorf("%s with 7: %v, want %v", cutTextRule(cutTextForms[form].rule, s.expr+"[0:1]", "7"), got, want)
			}
		}
	}

	d.odd = false

	// Nothing where the text would be: no field, no map around it, no claim, nobody signed in, no document.
	d.use(
		"match /a/{id} { allow create: if request.resource.data.code[0:1] != 'x'; }",
		"match /b/{id} { allow create: if !(request.resource.data.at.code[0:1] == 'x'); }",
		"match /c/{id} { allow create: if request.auth.token.org[0:1] != 'x'; }",
		"match /d/{id} { allow create: if request.auth.uid[0:1] != 'x'; }",
		"match /e/{id} { allow create: if resource.data.code[0:1] != 'x'; }",
		"match /f/{id} { allow delete: if request.resource.data.code[0:1] != 'x'; }",
		"match /g/{id} { allow create: if request.auth.token.team.unit[0:1] != 'x'; }")
	d.whole()
	d.store("f/1", map[string]any{"code": "abc"})
	user := &Claims{Sub: "u"}
	for _, c := range []struct {
		who          *Claims
		action, name string
		body         map[string]any
		want         bool
	}{
		{user, "create", "a/1", map[string]any{}, false},
		{user, "create", "a/2", map[string]any{"code": "abc"}, true},
		{user, "create", "b/1", map[string]any{}, false},
		{user, "create", "b/2", map[string]any{"at": map[string]any{}}, false},
		{user, "create", "b/3", map[string]any{"at": "code"}, false},
		{user, "create", "b/4", map[string]any{"code": "abc"}, false},
		{user, "create", "b/5", map[string]any{"at": map[string]any{"code": "abc"}}, true},
		{user, "create", "c/1", map[string]any{"org": "abc"}, false},
		{nil, "create", "c/2", map[string]any{"org": "abc"}, false},
		{&Claims{Sub: "u", Custom: map[string]any{"org": "abc"}}, "create", "c/3", map[string]any{}, true},
		{nil, "create", "d/1", map[string]any{}, false},
		{user, "create", "d/2", map[string]any{}, true},
		{user, "create", "e/1", map[string]any{"code": "abc"}, false},
		{user, "delete", "f/1", nil, false},
		{&Claims{Sub: "u", Custom: map[string]any{"org": "abc"}}, "create", "g/1", map[string]any{}, false},
		{&Claims{Sub: "u", Custom: map[string]any{"team": map[string]any{"unit": "abc"}}}, "create", "g/2", map[string]any{}, true},
		// The user that an agent acts for doesn't get the agent's claims.
		{&Claims{Sub: "agent", Kind: "agent", ActOnBehalf: "u", Custom: map[string]any{"org": "abc"}}, "create", "c/4", map[string]any{}, false},
	} {
		if got := d.may(c.who, c.action, c.name, c.body); got != c.want {
			t.Errorf("%s of %s with %v by %+v is allowed: %v, want %v", c.action, c.name, c.body, c.who, got, c.want)
		}
	}
}

// Many ranges in one file: each is of its own text and with its own bounds.
func TestCutTextApart(t *testing.T) {
	d := newCutTextDocs(t,
		`function begins(text, with) { return text[0:2] == with; }
		function end(text) { let rest = text[2:]; return rest == 'zz'; }
		match /a/{id} {
			allow create: if begins(id, 'ab') && begins(request.resource.data.id, 'cd') && end(id) && begins(request.auth.token.id, 'ef') && request.auth.uid[0:2] == 'gh';
			allow update: if resource.data.id[0:2] == 'cd' && request.resource.data.id[0:2] == 'xy';
			match /b/{sub} {
				allow create: if id[0:1] == 'p' && sub[0:1] == 'q' && request.resource.id[1:2] == 'r';
			}
		}`,
		`match /dots/{id} {
			allow create: if request.resource.data['m.s'][0:2] == 'ab' && request.resource.data.m.s[0:2] == 'xy';
			allow delete: if resource.data.m.s[0:2] == 'ab';
			allow update: if resource.data["a b/'c"][0:2] == 'ab';
		}`,
		`match /bounds/{id} {
			allow create: if request.resource.data.v[0:2] == 'ab' && request.resource.data.v[0:3] == 'abc' && request.resource.data.v[1:3] == 'bc'
				&& request.resource.data.v[1:] == 'bcde' && request.resource.data.v[:1] == 'a' && request.resource.data.v[3:4] == 'd'
				&& request.resource.data.w[0:2] == 'xy' && request.resource.data.v == 'abcde' && request.resource.data.v.size() == 5;
		}
		match /one/{id} { allow create: if request.resource.data.v[0:1] == 'a' || request.resource.data.v[1:2] == 'b'; }
		match /two/{id} { allow create: if request.resource.data.v[0:1] == 'b' || request.resource.data.v[1:2] == 'a'; }`)
	d.whole()
	who := func(uid, id string) *Claims { return &Claims{Sub: uid, Custom: map[string]any{"id": id}} }
	for i, c := range []struct {
		who          *Claims
		action, name string
		old, body    map[string]any
		want         bool
	}{
		{who("ghi", "efg"), "create", "a/abzz", nil, map[string]any{"id": "cde"}, true},
		{who("ghi", "efg"), "create", "a/abzzz", nil, map[string]any{"id": "cde"}, false},
		{who("ghi", "efg"), "create", "a/cdzz", nil, map[string]any{"id": "abe"}, false},
		{who("efi", "ghg"), "create", "a/abzz1", nil, map[string]any{"id": "cde"}, false},
		{who("ghi", "cde"), "create", "a/bbzz", nil, map[string]any{"id": "efg"}, false},
		{who("u", ""), "update", "a/1", map[string]any{"id": "cd"}, map[string]any{"id": "xy"}, true},
		{who("u", ""), "update", "a/2", map[string]any{"id": "xy"}, map[string]any{"id": "cd"}, false},
		{who("u", ""), "update", "a/3", map[string]any{"id": "cd"}, map[string]any{"id": "cd1"}, false},
		{who("u", ""), "create", "a/p1/b/qr", nil, map[string]any{}, true},
		{who("u", ""), "create", "a/q1/b/pr", nil, map[string]any{}, false},
		{who("u", ""), "create", "a/pr/b/q1", nil, map[string]any{}, false},
		{nil, "create", "dots/1", nil, map[string]any{"m.s": "ab", "m": map[string]any{"s": "xy"}}, true},
		{nil, "create", "dots/2", nil, map[string]any{"m.s": "xy", "m": map[string]any{"s": "ab"}}, false},
		{nil, "delete", "dots/3", map[string]any{"m.s": "ab"}, nil, false},
		{nil, "delete", "dots/4", map[string]any{"m": map[string]any{"s": "ab"}}, nil, true},
		{nil, "update", "dots/5", map[string]any{"a b/'c": "abc"}, map[string]any{"x": 1}, true},
		{nil, "update", "dots/6", map[string]any{"a b/'c": "ac"}, map[string]any{"x": 1}, false},
		{nil, "create", "bounds/1", nil, map[string]any{"v": "abcde", "w": "xyz"}, true},
		{nil, "create", "bounds/2", nil, map[string]any{"v": "abcde", "w": "abz"}, false},
		{nil, "create", "bounds/3", nil, map[string]any{"v": "abcd", "w": "xyz"}, false},
		{nil, "create", "one/1", nil, map[string]any{"v": "a"}, true},
		{nil, "create", "one/2", nil, map[string]any{"v": "xb"}, true},
		{nil, "create", "one/3", nil, map[string]any{"v": "ba"}, false},
		{nil, "create", "two/1", nil, map[string]any{"v": "ba"}, true},
		{nil, "create", "two/2", nil, map[string]any{"v": "ab"}, false},
	} {
		if c.old != nil {
			d.store(c.name, c.old)
		}
		if got := d.may(c.who, c.action, c.name, c.body); got != c.want {
			t.Errorf("%d: %s of %s, which has %v, with %v by %+v is allowed: %v, want %v", i, c.action, c.name, c.old, c.body, c.who, got, c.want)
		}
	}

	// An update is about the document as it is and as it will be, also where the change leaves the text alone.
	d.use("match /a/{id} { allow update: if request.resource.data.code[0:2] == 'ab'; }")
	d.whole()
	d.store("a/kept", map[string]any{"code": "abc", "n": 1})
	d.store("a/other", map[string]any{"code": "xbc", "n": 1})
	status, said := d.send(&Claims{Sub: "u"}, http.MethodPatch, cutTextPath("a/kept")+"?updateMask=n", map[string]any{"n": 2})
	other, _ := d.send(&Claims{Sub: "u"}, http.MethodPatch, cutTextPath("a/other")+"?updateMask=n", map[string]any{"n": 2})
	if status != http.StatusOK || other != http.StatusForbidden {
		t.Errorf("a change of another field: %d %s where the text begins with ab, and %d where it doesn't, want 200 and 403", status, said, other)
	}

	// Each write of a batch is asked about its own document.
	d.use("match /a/{id} { allow create: if id[0:1] == 'x' && request.resource.data.code[0:1] == 'y'; }")
	for _, c := range []struct {
		id, code string
		want     int
	}{{"x2", "y", 200}, {"z2", "y", 403}, {"x3", "z", 403}} {
		status, said := d.send(&Claims{Sub: "u"}, http.MethodPost, "/v1/batch", map[string]any{"writes": []any{
			map[string]any{"path": "a/x1" + c.id + c.code, "op": "create", "data": map[string]any{"code": "yy"}},
			map[string]any{"path": "a/" + c.id + c.code, "op": "create", "data": map[string]any{"code": c.code}},
		}})
		if status != c.want {
			t.Errorf("a batch whose second document is %s with %s: %d %s, want %d", c.id, c.code, status, said, c.want)
		}
	}
}

// What the Data API works out for the rules can't be sent along in its place.
func TestCutTextNotFromOutside(t *testing.T) {
	d := newCutTextDocs(t,
		"match /a/{id} { allow create: if request.resource.data.code[0:2] == 'ok'; }",
		"match /b/{id} { allow create: if request.auth.token.org[0:2] == 'ok'; }",
		"match /c/{id} { allow create: if id[0:2] == 'ok'; }",
		"match /d/{id} { allow delete: if resource.data.code[0:2] == 'ok'; }")
	d.whole()
	raw, err := json.Marshal(d.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	// Every name in the schema and in the list of paths, with the text that would do and with a map that has it
	// under every name.
	names := []string{"code", "org", "id"}
	for _, m := range regexp.MustCompile(`"([^"\s]{1,60})"`).FindAllStringSubmatch(d.res.Schema+string(raw), -1) {
		if !slices.Contains(names, m[1]) {
			names = append(names, m[1])
		}
	}
	inner := map[string]any{}
	for _, n := range names {
		inner[n] = "ok"
	}
	for _, v := range []any{"ok", inner, map[string]any{"code": inner, "org": inner, "id": inner}} {
		doc := map[string]any{}
		for _, n := range names {
			doc[n] = v
		}
		doc["code"], doc["org"] = "no", "no"
		who := &Claims{Sub: "ok", Custom: doc}
		for _, c := range []string{"a", "b", "c"} {
			// It can also refuse such a document as one that can't be.
			if status, said := d.send(who, http.MethodPost, cutTextPath(c+"/"+d.id()), doc); status/100 != 4 {
				t.Errorf("a document of %s whose text begins otherwise, with %v beside it: %d %s, want it refused", c, v, status, said)
			}
		}
		name := "d/" + d.id()
		if status, _ := d.send(&Claims{Sub: "server", Kind: "workload"}, http.MethodPost, cutTextPath(name), doc); status == http.StatusCreated && d.may(who, "delete", name, nil) {
			t.Errorf("a document whose text begins otherwise can be deleted, with %v beside it", v)
		}
	}
	if !d.may(&Claims{Sub: "u"}, "create", "a/ok", map[string]any{"code": "ok"}) {
		t.Error("the text that the rule wants isn't allowed")
	}
}

// A query is decided with the claims and the path that it has.
func TestCutTextQueries(t *testing.T) {
	d := newCutTextDocs(t,
		"match /a/{id} { allow list: if request.auth.token.org[0:4] == 'acme'; }",
		"match /b/{org}/items/{id} { allow list: if org[0:4] != 'acme' && request.auth.uid[1:] == 'nn'; }",
		"match /c/{id} { allow list: if id[0:1] != 'x'; }")
	d.whole()
	for _, c := range []struct {
		who  *Claims
		coll string
		want rules.PlanOutcome
	}{
		{&Claims{Sub: "u", Custom: map[string]any{"org": "acme-1"}}, "a", rules.PlanAllowAll},
		{&Claims{Sub: "u", Custom: map[string]any{"org": "acm"}}, "a", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "a", rules.PlanDenyAll},
		{nil, "a", rules.PlanDenyAll},
		{&Claims{Sub: "ann"}, "b/other/items", rules.PlanAllowAll},
		{&Claims{Sub: "ann"}, "b/acme-1/items", rules.PlanDenyAll},
		{&Claims{Sub: "ann"}, "b/oth/items", rules.PlanDenyAll},
		{&Claims{Sub: "bob"}, "b/other/items", rules.PlanDenyAll},
		{&Claims{Sub: "u"}, "c", rules.PlanDenyAll}, // no document's id is known then
	} {
		*d.rules.last = rules.Plan{}
		status, said := d.send(c.who, http.MethodPost, "/v1/query", map[string]any{"collection": c.coll, "limit": 5})
		if got := d.rules.last.Outcome; got != c.want {
			t.Errorf("a query of %s by %+v: the rules say %q, want %q (%d %s)", c.coll, c.who, got, c.want, status, said)
		}
	}
}

func TestCutTextDemo(t *testing.T) {
	d := newCutTextDocs(t,
		"match /teams/{id} { allow create: if id[0:2] == 'aa'; }",
		"match /open/{id} { allow create: if id[0:2] != 'aa'; }")
	d.whole()
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	for _, c := range []struct{ coll, rule string }{{"teams", "id[0:2] == 'aa'"}, {"open", "id[0:2] != 'aa'"}} {
		say("allow create: if %s;", c.rule)
		for _, id := range []string{"aa", "aabc", "bb", "a", "😀x"} {
			got := d.may(&Claims{Sub: "alice"}, "create", c.coll+"/"+id, map[string]any{})
			say("  %s/%s: %s", c.coll, id, map[bool]string{true: "allowed", false: "refused"}[got])
			if want := id != "a" && (strings.HasPrefix(id, "aa") == (c.coll == "teams")); got != want {
				t.Errorf("%s/%s: %v, want %v", c.coll, id, got, want)
			}
		}
	}
}
