package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io"
	"math"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// aggregateWord makes up a word, another one at each call.
func aggregateWord(begin string) string {
	b := []byte(begin)
	for range 6 + rand.IntN(5) {
		b = append(b, "abcdefghijkmnopqrstuvwxyz"[rand.IntN(25)])
	}
	return string(b)
}

// aggregateAPI stands in for the Data API: it takes only what the API takes, keeps it, and gives the
// answer that a test has for it.
type aggregateAPI struct {
	t      *testing.T
	db     *flyerbase.Client
	url    string
	mu     sync.Mutex
	asked  []aggregateAsked
	tokens int
	mark   string // a header that the program's own http.Client adds
	broken error  // what the token source says instead of a token
	status int
	answer string
}

type aggregateAsked struct {
	path, auth, mark string
	body             map[string]any
}

// aggregateMarks is the transport of a program's own http.Client.
type aggregateMarks struct{ mark string }

func (m aggregateMarks) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Program", m.mark)
	return http.DefaultTransport.RoundTrip(r)
}

func newAggregateAPI(t *testing.T) *aggregateAPI {
	t.Helper()
	a := &aggregateAPI{t: t, status: http.StatusOK, mark: aggregateWord("mark-")}
	token := aggregateWord("token-")
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		one := aggregateAsked{path: r.Method + " " + r.URL.RequestURI(), auth: r.Header.Get("Authorization"), mark: r.Header.Get("X-Program")}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&one.body); err != nil {
			t.Errorf("%s has the body %q: %v", one.path, raw, err)
		}
		if one.path == "POST /v1/aggregate" {
			if r.Header.Get("Content-Type") != "application/json" || one.auth != "Bearer "+token && one.auth != "" {
				t.Errorf("%s has the headers %v, want JSON and the token %s", one.path, r.Header, token)
			}
			var req dataapi.AggregateRequest
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				t.Errorf("the Data API doesn't take %s: %v", raw, err)
			} else if _, err := query.NormalizeAggregations(req.Aggregations); err != nil {
				t.Errorf("the Data API doesn't take %s: %v", raw, err)
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.asked = append(a.asked, one)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.answer)
	}))
	t.Cleanup(s.Close)
	a.url = s.URL
	a.db = flyerbase.New(s.URL, func(context.Context) (string, error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.tokens++
		if a.broken != nil {
			return "", a.broken
		}
		return token, nil
	}, flyerbase.WithHTTPClient(&http.Client{Transport: aggregateMarks{a.mark}}))
	return a
}

// answers sets what the API says from now on: names with the JSON of their numbers.
func (a *aggregateAPI) answers(readAt int64, result map[string]string, more string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var b strings.Builder
	for name, value := range result {
		if b.Len() > 0 {
			_, _ = b.WriteString(", ")
		}
		quoted, _ := json.Marshal(name)
		_, _ = fmt.Fprintf(&b, "%s: %s", quoted, value)
	}
	a.status, a.answer = http.StatusOK, fmt.Sprintf(`{"result": {%s}, "readAt": %d%s}`+"\n", b.String(), readAt, more)
}

func (a *aggregateAPI) take() []aggregateAsked {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.asked
	a.asked = nil
	return out
}

// aggregateSame compares two numbers with their types, digit by digit.
func aggregateSame(a, b any) bool {
	switch x := a.(type) {
	case *big.Int:
		y, ok := b.(*big.Int)
		return ok && x != nil && y != nil && x.Cmp(y) == 0
	case float64:
		y, ok := b.(float64)
		return ok && (math.IsNaN(x) && math.IsNaN(y) || x == y)
	}
	return reflect.DeepEqual(a, b)
}

func aggregateBig(s string) *big.Int {
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return n
}

// Whatever a query has that Get sends, Aggregate sends too, and beside it only the aggregations.
func TestAggregateAsks(t *testing.T) {
	a := newAggregateAPI(t)
	c, f1, f2, cursor := aggregateWord("cities-"), aggregateWord("f."), aggregateWord("g"), aggregateWord("cursor")+`"/é`
	base := a.db.Collection(c)
	version, limit, large := 1+rand.Int64N(1<<53), 1+rand.IntN(1000), 1001+rand.IntN(1000000)
	type body = map[string]any
	by := func(field string, desc bool) body {
		if desc {
			return body{"field": field, "direction": "desc"}
		}
		return body{"field": field}
	}
	where := func(field, op string, value any) body { return body{"field": field, "op": op, "value": value} }
	queries := map[string]struct {
		q    flyerbase.Query
		want body
	}{
		"plain":            {base, body{"collection": c}},
		"below a document": {a.db.Collection(c + "/x/" + f2), body{"collection": c + "/x/" + f2}},
		"group":            {a.db.CollectionGroup(c), body{"collectionGroup": c}},
		"filters": {base.Where(flyerbase.Where(f1, ">=", 9007199254740993), flyerbase.Where(f2, "in", []string{"a", "<b>"})).Where(flyerbase.Where("n", "==", "x")),
			body{"collection": c, "where": []any{where(f1, ">=", 9007199254740993), where(f2, "in", []any{"a", "<b>"}), where("n", "==", "x")}}},
		"or": {base.Where(flyerbase.Or(flyerbase.Where(f1, "==", true), flyerbase.And(flyerbase.Where(f2, "<", 1.5), flyerbase.Where("s", "!=", "")))),
			body{"collection": c, "where": []any{body{"or": []any{where(f1, "==", true), body{"and": []any{where(f2, "<", 1.5), where("s", "!=", "")}}}}}}},
		"order":       {base.OrderBy(f1, true).OrderBy(f2, false), body{"collection": c, "orderBy": []any{by(f1, true), by(f2, false)}}},
		"limit":       {base.OrderBy(f1, false).Limit(limit), body{"collection": c, "orderBy": []any{by(f1, false)}, "limit": limit}},
		"large limit": {base.Limit(large), body{"collection": c, "limit": large}},
		"start at":    {base.OrderBy(f1, false).StartAt(cursor), body{"collection": c, "orderBy": []any{by(f1, false)}, "startAt": cursor}},
		"start after": {a.db.CollectionGroup(c).StartAfter(cursor), body{"collectionGroup": c, "startAfter": cursor}},
		"version":     {base.MinVersion(version), body{"collection": c, "minVersion": version}},
		"all of it": {base.Where(flyerbase.Where(f1, ">", 1)).OrderBy(f1, true).OrderBy(f2, true).Limit(7).StartAfter(cursor).MinVersion(99),
			body{"collection": c, "where": []any{where(f1, ">", 1)}, "orderBy": []any{by(f1, true), by(f2, true)}, "limit": 7, "startAfter": cursor, "minVersion": 99}},
	}
	name := func() string { return aggregateWord("n") + `"\/ é<&>` }
	for what, one := range queries {
		q := one.q
		n := []string{name(), name(), name(), name(), name()}
		asks := [][]flyerbase.Aggregation{
			{flyerbase.Count(n[0])},
			{flyerbase.Sum(n[0], f1)},
			{flyerbase.Average(n[0], "`odd field`."+f2)},
			{flyerbase.Average(n[4], f1), flyerbase.Count(n[0]), flyerbase.Sum(n[1], f1), flyerbase.Count(n[3]), flyerbase.Sum(n[2], f2)},
		}
		wants := [][]any{
			{map[string]any{"alias": n[0], "op": "count"}},
			{map[string]any{"alias": n[0], "op": "sum", "field": f1}},
			{map[string]any{"alias": n[0], "op": "avg", "field": "`odd field`." + f2}},
			{map[string]any{"alias": n[4], "op": "avg", "field": f1}, map[string]any{"alias": n[0], "op": "count"}, map[string]any{"alias": n[1], "op": "sum", "field": f1},
				map[string]any{"alias": n[3], "op": "count"}, map[string]any{"alias": n[2], "op": "sum", "field": f2}},
		}
		for i, ask := range asks {
			result := map[string]string{}
			for _, w := range wants[i] {
				result[w.(map[string]any)["alias"].(string)] = "1"
			}
			a.answers(1, result, "")
			before := slices.Clone(ask)
			if _, err := q.Aggregate(t.Context(), ask...); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if !reflect.DeepEqual(ask, before) {
				t.Errorf("%s: Aggregate changes what it is given", what)
			}
			if _, err := q.Get(t.Context()); err != nil { // the query is as it was
				t.Fatalf("%s: %v", what, err)
			}
			asked := a.take()
			if len(asked) != 2 || asked[0].path != "POST /v1/aggregate" || asked[1].path != "POST /v1/query" {
				t.Fatalf("%s: the client asks %v, want one aggregation and one query", what, asked)
			}
			if asked[0].mark != a.mark || asked[0].auth == "" {
				t.Errorf("%s: the request has the token %q and the program's header %q, want both: it goes through the client's own http.Client", what, asked[0].auth, asked[0].mark)
			}
			want := aggregateJSON(t, one.want)
			if !reflect.DeepEqual(asked[1].body, want) {
				t.Errorf("%s: after Aggregate, Get sends\n%v\nwant\n%v", what, asked[1].body, want)
			}
			want["aggregations"] = wants[i]
			if !reflect.DeepEqual(asked[0].body, want) {
				t.Errorf("%s: the client sends\n%v\nwant\n%v", what, asked[0].body, want)
			}
		}
	}
	// Whoever has no token asks without one, as with Get.
	a.answers(1, map[string]string{"n": "1"}, "")
	guest := flyerbase.New(a.url, nil)
	if _, err := guest.Collection(c).Aggregate(t.Context(), flyerbase.Count("n")); err != nil {
		t.Errorf("a client without a token: %v", err)
	}
	if asked := a.take(); len(asked) != 1 || asked[0].auth != "" {
		t.Errorf("a client without a token asks %v, want one request without one", asked)
	}
}

// aggregateJSON is a value as the stand-in reads it.
func aggregateJSON(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Each number arrives as Go has it, to the last digit.
func TestAggregateNumbers(t *testing.T) {
	a := newAggregateAPI(t)
	digits := strconv.Itoa(1+rand.IntN(9)) + strconv.FormatInt(1e17+rand.Int64N(9e17), 10) + strconv.FormatInt(1e17+rand.Int64N(9e17), 10)
	some := rand.Int64N(1 << 40)
	for _, c := range []struct {
		op, json string
		want     any
	}{
		{"count", "0", int64(0)},
		{"count", fmt.Sprint(some), some},
		{"count", "9007199254740993", int64(9007199254740993)},
		{"sum", "0", int64(0)},
		{"sum", "4770000", int64(4770000)},
		{"sum", fmt.Sprint(-some), -some},
		{"sum", "9007199254740993", int64(9007199254740993)},
		{"sum", "9223372036854775807", int64(math.MaxInt64)},
		{"sum", "-9223372036854775808", int64(math.MinInt64)},
		{"sum", "9223372036854775808", aggregateBig("9223372036854775808")},
		{"sum", "-9223372036854775809", aggregateBig("-9223372036854775809")},
		{"sum", digits, aggregateBig(digits)},
		{"sum", "-" + digits, aggregateBig("-" + digits)},
		{"sum", "1" + strings.Repeat("0", 400), aggregateBig("1" + strings.Repeat("0", 400))},
		{"sum", "4.00", 4.0},
		{"sum", "-0.30", -0.3},
		{"sum", "12345.678901", 12345.678901},
		{"sum", "1e3", 1000.0},
		{"sum", "2.5E-3", 0.0025},
		{"sum", `"NaN"`, math.NaN()},
		{"sum", `"Infinity"`, math.Inf(1)},
		{"sum", `"-Infinity"`, math.Inf(-1)},
		{"avg", "null", nil},
		{"avg", "0", 0.0},
		{"avg", "2385000", 2385000.0},
		{"avg", "-1.75", -1.75},
		{"avg", "1.7976931348623157e+308", math.MaxFloat64},
		{"avg", `"NaN"`, math.NaN()},
		{"avg", `"Infinity"`, math.Inf(1)},
		{"avg", `"-Infinity"`, math.Inf(-1)},
	} {
		name, readAt := aggregateWord("n"), 1+rand.Int64N(1<<60)
		ask := map[string]flyerbase.Aggregation{"count": flyerbase.Count(name), "sum": flyerbase.Sum(name, "pop"), "avg": flyerbase.Average(name, "pop")}[c.op]
		a.answers(readAt, map[string]string{name: c.json}, "")
		r, err := a.db.Collection("cities").Aggregate(t.Context(), ask)
		if err != nil {
			t.Errorf("%s with the answer %s: %v", c.op, c.json, err)
			continue
		}
		got, ok := r.Values[name]
		if !ok || len(r.Values) != 1 || !aggregateSame(got, c.want) {
			t.Errorf("%s with the answer %.60s gives %v, with %[4]T %[4]v, want %[5]T %[5]v", c.op, c.json, r.Values, got, c.want)
		}
		if r.ReadAt != readAt || len(r.OmittedRules) != 0 {
			t.Errorf("%s was read at %d, without the rules %q, want %d and none", c.op, r.ReadAt, r.OmittedRules, readAt)
		}
	}
	// Five at once, in whatever order they arrive, and rules that the server left out.
	at, rules := 1+rand.Int64N(1<<60), []string{aggregateWord("rule"), `policy "` + aggregateWord("b") + `"`, "a"}
	left, _ := json.Marshal(rules)
	names := []string{"n", "people", "mean", "none", `odd "é"\` + aggregateWord("")}
	a.answers(at, map[string]string{names[0]: "2", names[1]: "4770000", names[2]: "2385000", names[3]: "null", names[4]: "0.5", "other": "7"}, `, "omittedRules": `+string(left))
	r, err := a.db.CollectionGroup("cities").Aggregate(t.Context(), flyerbase.Average(names[2], "pop"), flyerbase.Count(names[0]), flyerbase.Sum(names[4], "x"), flyerbase.Sum(names[1], "pop"), flyerbase.Average(names[3], "y"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{names[0]: int64(2), names[1]: int64(4770000), names[2]: 2385000.0, names[3]: nil, names[4]: 0.5}
	if !reflect.DeepEqual(r.Values, want) || r.ReadAt != at || !slices.Equal(r.OmittedRules, rules) {
		t.Errorf("Aggregate gives %+v, want %v, read at %d, and the rules %q left out", r, want, at, rules)
	}
	// One alone has them too.
	a.answers(at, map[string]string{"x": "3"}, `, "omittedRules": `+string(left[:strings.IndexByte(string(left), ',')])+"]")
	if r, err := a.db.Collection(aggregateWord("c")).Aggregate(t.Context(), flyerbase.Count("x")); err != nil || !slices.Equal(r.OmittedRules, rules[:1]) {
		t.Errorf("a count for which one rule was left out: %+v, %v, want %q", r, err, rules[:1])
	}
}

// What makes no sense is refused before anything is sent, and before a token is asked for.
func TestAggregateRefuses(t *testing.T) {
	a := newAggregateAPI(t)
	a.answers(1, map[string]string{"n": "1", "a": "1", "b": "1", "c": "1", "d": "1", "e": "1", "f": "1", "": "1"}, "")
	q := a.db.Collection("cities")
	n, dup, bare := flyerbase.Count("n"), aggregateWord("dup"), aggregateWord("bare")
	six := []flyerbase.Aggregation{flyerbase.Count("a"), flyerbase.Count("b"), flyerbase.Count("c"), flyerbase.Sum("d", "x"), flyerbase.Average("e", "x"), flyerbase.Count("f")}
	for what, c := range map[string]struct {
		ask  []flyerbase.Aggregation
		word string
	}{
		"none":                       {nil, ""},
		"six":                        {six, "5"},
		"twelve":                     {append(slices.Clone(six), six...), ""},
		"a count without a name":     {[]flyerbase.Aggregation{flyerbase.Count("")}, "name"},
		"a sum without a name":       {[]flyerbase.Aggregation{n, flyerbase.Sum("", "x")}, "name"},
		"an average without a name":  {[]flyerbase.Aggregation{flyerbase.Average("", "x"), n}, "name"},
		"a sum without a field":      {[]flyerbase.Aggregation{n, flyerbase.Sum("people", "")}, "people"},
		"an average without a field": {[]flyerbase.Aggregation{flyerbase.Average("mean", "")}, "mean"},
		"any sum without a field":    {[]flyerbase.Aggregation{flyerbase.Sum(bare, "")}, bare},
		"any average without one":    {[]flyerbase.Aggregation{flyerbase.Count("a"), flyerbase.Average(bare, "")}, bare},
		"none of the three":          {[]flyerbase.Aggregation{n, {}}, ""},
		"a name twice":               {[]flyerbase.Aggregation{flyerbase.Count(dup), flyerbase.Count(dup)}, dup},
		"a name twice, apart":        {[]flyerbase.Aggregation{flyerbase.Count("a"), flyerbase.Sum(dup, "x"), flyerbase.Count("b"), flyerbase.Average(dup, "y")}, dup},
	} {
		r, err := q.Aggregate(t.Context(), c.ask...)
		if fe := (*flyerbase.Error)(nil); err == nil || r != nil || errors.As(err, &fe) || !strings.HasPrefix(err.Error(), "flyerbase: ") || !strings.Contains(err.Error(), c.word) {
			t.Errorf("%s: %v, %v, want an error of the SDK's own with %q in it", what, r, err, c.word)
		}
	}
	if asked := a.take(); len(asked) > 0 || a.tokens > 0 {
		t.Errorf("the client sends %v, and asks for %d tokens, want neither", asked, a.tokens)
	}
	// Names that differ only in their letters' size, and five, are fine.
	a.answers(1, map[string]string{"n": "1", "N": "2", "x": "3", "y": "4", "z": "5"}, "")
	if r, err := q.Aggregate(t.Context(), n, flyerbase.Count("N"), flyerbase.Sum("x", "f"), flyerbase.Sum("y", "f"), flyerbase.Average("z", "f")); err != nil || len(r.Values) != 5 || r.Values["N"] != int64(2) {
		t.Errorf("five of them: %+v, %v, want all five", r, err)
	}
}

// What the API refuses arrives as the SDK's usual error, and an answer without a number is one too.
func TestAggregateErrors(t *testing.T) {
	a := newAggregateAPI(t)
	q := a.db.Collection("cities")
	say := func(status int, answer string) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.status, a.answer = status, answer
	}
	for _, status := range []int{400, 401, 403, 429, 500, 503} {
		why := aggregateWord("because ")
		say(status, fmt.Sprintf(`{"error": %q}`, why))
		r, err := q.Aggregate(t.Context(), flyerbase.Count("n"))
		fe := (*flyerbase.Error)(nil)
		if r != nil || !errors.As(err, &fe) || fe.Status != status || fe.Message != why {
			t.Errorf("the API says %d, %s: %v, %v, want that as an *Error", status, why, r, err)
		}
		if status == 403 && !errors.Is(err, flyerbase.ErrPermissionDenied) {
			t.Errorf("the rules refuse it: %v, want ErrPermissionDenied", err)
		}
		if n := len(a.take()); n != 1 {
			t.Errorf("the client asks %d times, want once", n)
		}
	}
	ask := []flyerbase.Aggregation{flyerbase.Count("count"), flyerbase.Sum("sum", "x"), flyerbase.Average("avg", "x")}
	for _, answer := range []string{``, `{}`, `{"readAt": 1}`, `{"result": {"count": 1, "sum": 1}, "readAt": 1}`, `{"result": {"count": 1, "avg": 1}, "readAt": 1}`, `{"result": {"sum": 1, "avg": 1}, "readAt": 1}`,
		`{"result": {"count": null, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": null, "avg": 1}, "readAt": 1}`, `{"result": {"count": 1.5, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": "NaN", "sum": 1, "avg": 1}, "readAt": 1}`,
		`{"result": {"count": 1.0, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": 1e3, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": 9223372036854775808, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": "7", "sum": 1, "avg": 1}, "readAt": 1}`,
		`{"result": {"count": true, "sum": 1, "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": "7", "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": "nan", "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": "inf", "avg": 1}, "readAt": 1}`,
		`{"result": {"count": 1, "sum": "", "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": [1], "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": 1, "avg": "3.5"}, "readAt": 1}`, `{"result": {"count": 1, "sum": 1, "avg": "+Infinity"}, "readAt": 1}`,
		`{"result": {"count": 1, "sum": 1, "avg": "infinity"}, "readAt": 1}`, `{"result": {"count": 1, "sum": 1, "avg": {}}, "readAt": 1}`,
		`{"result": {"count": 1, "sum": "many", "avg": 1}, "readAt": 1}`, `{"result": {"count": 1, "sum": 1, "avg": "7"}, "readAt": 1}`, `{"result": {"count": 1, "sum": 1, "avg": true}, "readAt": 1}`, `<html>`} {
		say(http.StatusOK, answer)
		if r, err := q.Aggregate(t.Context(), ask...); err == nil || r != nil {
			t.Errorf("the answer %s gives %+v, %v, want an error", answer, r, err)
		}
	}
	// An error that has no words of the API's, as from a gateway, has its status all the same.
	say(http.StatusBadGateway, "<html>")
	r, err := q.Aggregate(t.Context(), ask...)
	if fe := (*flyerbase.Error)(nil); r != nil || !errors.As(err, &fe) || fe.Status != http.StatusBadGateway {
		t.Errorf("a gateway's 502 with a web page: %v, %v, want an *Error with 502", r, err)
	}
	// Without the token that it asked for, nothing goes out.
	say(http.StatusOK, `{"result": {"count": 1, "sum": 1, "avg": 1}, "readAt": 1}`)
	a.take()
	a.mu.Lock()
	a.broken = errors.New(aggregateWord("no token "))
	a.mu.Unlock()
	if r, err := q.Aggregate(t.Context(), ask...); !errors.Is(err, a.broken) || r != nil {
		t.Errorf("without a token: %v, %v, want the token source's error", r, err)
	}
	if asked := a.take(); len(asked) > 0 {
		t.Errorf("without a token the client asks %v, want nothing", asked)
	}
	a.mu.Lock()
	a.broken = nil
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, err := q.Aggregate(ctx, ask...); !errors.Is(err, context.Canceled) || r != nil {
		t.Errorf("with a context that is over: %v, %v", r, err)
	}
}

func TestAggregateDocs(t *testing.T) {
	docs, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "sdk-go.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(docs), "\n## Queries\n")
	section, _, _ = strings.Cut(section, "\n## ")
	fence := regexp.MustCompile("(?s)```go\n(.*?)```")
	shown := false
	for _, m := range fence.FindAllStringSubmatch(section, -1) {
		if !strings.Contains(m[1], "Aggregate(") {
			continue
		}
		file, err := parser.ParseFile(gotoken.NewFileSet(), "", "package p\nfunc f() error {\n"+m[1]+"\nreturn nil\n}", 0)
		if err != nil {
			t.Errorf("the example in docs/sdk-go.md isn't Go: %v\n%s", err, m[1])
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 4 {
				return true
			}
			if f, ok := call.Fun.(*ast.SelectorExpr); !ok || f.Sel.Name != "Aggregate" {
				return true
			}
			ctx, _ := call.Args[0].(*ast.Ident)
			var made []string
			for _, arg := range call.Args[1:] {
				if one, ok := arg.(*ast.CallExpr); ok {
					if f, ok := one.Fun.(*ast.SelectorExpr); ok && fmt.Sprint(f.X) == "flyerbase" {
						made = append(made, fmt.Sprint(f.Sel.Name, len(one.Args)))
					}
				}
			}
			slices.Sort(made)
			shown = shown || ctx != nil && ctx.Name == "ctx" && slices.Equal(slices.Compact(made), []string{"Average2", "Count1", "Sum2"})
			return true
		})
	}
	if !shown {
		t.Error("docs/sdk-go.md, under Queries, has no Go example that calls Aggregate(ctx, ...) with flyerbase.Count, flyerbase.Sum and flyerbase.Average")
	}
	section = fence.ReplaceAllString(section, "")
	for _, word := range []string{"int64", "*big.Int", "float64", "nil", "ReadAt", "OmittedRules"} {
		if !strings.Contains(section, word) {
			t.Errorf("docs/sdk-go.md, under Queries, doesn't say when a result is or has %s", word)
		}
	}
	if !regexp.MustCompile(`(?is)counts?\s+only\s+(the\s+|those\s+)?documents\s+(that|which|with)\b.{0,60}\bfield`).MatchString(section) {
		t.Error("docs/sdk-go.md, under Queries, doesn't say that a count beside a sum counts only the documents that have the field")
	}
}

func TestAggregateDemo(t *testing.T) {
	a := newAggregateAPI(t)
	a.answers(99, map[string]string{"n": "2", "people": "4770000", "mean": "2385000", "none": "null"}, "")
	r, err := a.db.Collection("cities").Where(flyerbase.Where("state", "==", "CA")).
		Aggregate(t.Context(), flyerbase.Count("n"), flyerbase.Sum("people", "pop"), flyerbase.Average("mean", "pop"), flyerbase.Average("none", "age"))
	if err != nil {
		t.Fatal(err)
	}
	if testing.Verbose() {
		fmt.Println(`db.Collection("cities").Where(flyerbase.Where("state", "==", "CA")).
    Aggregate(ctx, flyerbase.Count("n"), flyerbase.Sum("people", "pop"), flyerbase.Average("mean", "pop"), flyerbase.Average("none", "age"))`)
		for _, name := range []string{"n", "people", "mean", "none"} {
			fmt.Printf("  %-6s  %v (%[2]T)\n", name, r.Values[name])
		}
		fmt.Println("  read at", r.ReadAt)
	}
	want := map[string]any{"n": int64(2), "people": int64(4770000), "mean": 2385000.0, "none": nil}
	if !reflect.DeepEqual(r.Values, want) || r.ReadAt != 99 {
		t.Errorf("Aggregate gives %+v, want %v, read at 99", r, want)
	}
}
