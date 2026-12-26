package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/query"
)

// These tests run the program itself: this test binary, which is flyerbase when it is
// started with lookDataEnv.
const lookDataEnv = "FLYERBASE_TEST_LOOK_AT_DATA"

func init() {
	if os.Getenv(lookDataEnv) != "" {
		_ = os.Unsetenv(lookDataEnv)
		main()
		os.Exit(0)
	}
}

type lookDataRun struct {
	args           []string
	stdout, stderr string
	exit           int
}

func (r lookDataRun) String() string {
	return fmt.Sprintf("flyerbase %q exits with %d and prints\n%s%s", r.args, r.exit, r.stdout, r.stderr)
}

// lookData runs flyerbase with these arguments, and of FLYERBASE_* with only these variables.
func lookData(t *testing.T, env []string, args ...string) lookDataRun {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, args...)
	cmd.Dir = t.TempDir()
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FLYERBASE_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, lookDataEnv+"=1"), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
		t.Fatal(err)
	}
	return lookDataRun{args: args, stdout: stdout.String(), stderr: stderr.String(), exit: cmd.ProcessState.ExitCode()}
}

var lookDataHere sync.Mutex

// lookDataAgain runs the same once more, in this process, so that a coverage profile shows
// which lines of the command the tests run. It has to print the same.
func lookDataAgain(t *testing.T, r lookDataRun, env []string) {
	t.Helper()
	if r.exit != 0 {
		return
	}
	lookDataHere.Lock()
	defer lookDataHere.Unlock()
	out, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	args, stdout := os.Args, os.Stdout
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
		defer func() { _ = os.Unsetenv(k) }()
	}
	func() {
		defer func() {
			os.Args, os.Stdout = args, stdout
			_ = recover() // in a test, os.Exit(0) panics
		}()
		os.Args, os.Stdout = append([]string{"flyerbase"}, r.args...), out
		main()
	}()
	if again, err := os.ReadFile(out.Name()); err != nil || string(again) != r.stdout {
		t.Errorf("a second time, it prints\n%s%v: %v", again, err, r)
	}
}

// lookDataWord makes up a word, another one at each call.
func lookDataWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz"
	b := []byte(begin)
	for range 5 + rand.IntN(6) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

// lookDataText is a string as documents hold them, lines and all.
func lookDataText() string {
	s := lookDataWord("")
	for range 1 + rand.IntN(4) {
		s += []string{" ", "\n", "\t", "é", "日本", `"`, `\`, "<b>&", " == ", " in ", "%", "'"}[rand.IntN(12)] + lookDataWord("")
	}
	return s
}

// lookDataAPI stands in for the Data API: it answers reads and queries as that does, and
// writes down what else it is asked.
type lookDataAPI struct {
	*httptest.Server
	t     *testing.T
	token string // what every request has to bring, or nothing
	docs  []map[string]any
	// pageCap refuses a query for more than that many documents, as a rule can.
	pageCap int
	// hides leaves documents out of the pages that they would be on, as the rules do.
	hides func(path string) bool
	// fails answers instead, if it is set and says so.
	fails func(w http.ResponseWriter, r *http.Request, nth int) bool

	mu       sync.Mutex
	requests int
	cursors  map[string]lookDataCursor
}

type lookDataCursor struct {
	of string
	at int
}

func newLookDataAPI(t *testing.T, token string, docs ...map[string]any) *lookDataAPI {
	t.Helper()
	a := &lookDataAPI{t: t, token: token, docs: docs, cursors: map[string]lookDataCursor{}}
	a.Server = httptest.NewServer(a)
	t.Cleanup(a.Close)
	return a
}

func (a *lookDataAPI) env() []string {
	env := []string{"FLYERBASE_DATA_URL=" + a.URL}
	if a.token != "" {
		env = append(env, "FLYERBASE_TOKEN="+a.token)
	}
	return env
}

func (a *lookDataAPI) asked() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests
}

func lookDataReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func lookDataFail(w http.ResponseWriter, status int, msg string) {
	lookDataReply(w, status, map[string]any{"error": msg})
}

func (a *lookDataAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests++
	want := ""
	if a.token != "" {
		want = "Bearer " + a.token
	}
	if got := r.Header.Get("Authorization"); got != want {
		a.t.Errorf("%s %s came with Authorization %q, want %q", r.Method, r.URL, got, want)
		lookDataFail(w, http.StatusUnauthorized, "invalid token")
		return
	}
	if a.fails != nil && a.fails(w, r, a.requests) {
		return
	}
	path, isDoc := strings.CutPrefix(r.URL.Path, "/v1/documents/")
	switch {
	case isDoc && r.Method == http.MethodGet:
		if strings.Count(path, "/")%2 != 1 {
			lookDataFail(w, http.StatusBadRequest, "bad request: not a document path")
			return
		}
		for _, d := range a.docs {
			if d["path"] == path {
				lookDataReply(w, http.StatusOK, d)
				return
			}
		}
		lookDataFail(w, http.StatusNotFound, "not found")
	case r.URL.Path == "/v1/query" && r.Method == http.MethodPost:
		a.query(w, r)
	default:
		a.t.Errorf("the command asked for %s %s, want only reads", r.Method, r.URL)
		lookDataFail(w, http.StatusNotFound, "no such route")
	}
}

func (a *lookDataAPI) query(w http.ResponseWriter, r *http.Request) {
	var req struct {
		query.Query
		MinVersion  uint64 `json:"minVersion"`
		Consistency string `json:"consistency"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		lookDataFail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	q, err := req.Normalize()
	if err != nil {
		lookDataFail(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	if a.pageCap > 0 && q.Limit > a.pageCap {
		lookDataFail(w, http.StatusForbidden, "permission denied")
		return
	}
	var found []query.Document
	byPath := map[string]map[string]any{}
	for _, d := range a.docs {
		doc := query.Document{Path: d["path"].(string), Data: d["data"].(map[string]any)}
		byPath[doc.Path] = d
		if q.Scope(doc.Path) && query.Match(q, doc) {
			found = append(found, doc)
		}
	}
	slices.SortFunc(found, func(x, y query.Document) int {
		c, _ := query.Compare(q, x, y)
		return c
	})
	from, after := 0, q.StartAfter
	q.StartAfter = ""
	limit := q.Limit
	q.Limit = 0
	of, _ := json.Marshal(q)
	if after != "" {
		c, ok := a.cursors[after]
		if !ok || c.of != string(of) {
			lookDataFail(w, http.StatusBadRequest, "bad request: this cursor is another query's")
			return
		}
		from = c.at
	}
	to := min(from+limit, len(found))
	page := []map[string]any{}
	for _, d := range found[from:to] {
		if a.hides == nil || !a.hides(d.Path) {
			page = append(page, byPath[d.Path])
		}
	}
	out := map[string]any{"documents": page, "readAt": 7}
	if to-from == limit {
		cursor, _ := json.Marshal(query.Cursor{Path: fmt.Sprintf("%s/%d", lookDataWord(""), to)})
		next := base64.RawURLEncoding.EncodeToString(cursor)
		a.cursors[next] = lookDataCursor{of: string(of), at: to}
		out["nextCursor"] = next
	}
	lookDataReply(w, http.StatusOK, out)
}

// lookDataDoc is a document as the API gives it.
func lookDataDoc(path string, data map[string]any) map[string]any {
	return map[string]any{"path": path, "data": data, "version": float64(1 + rand.IntN(1e6)),
		"createTime": "2026-0" + fmt.Sprint(1+rand.IntN(9)) + "-11T10:09:08.123456Z", "updateTime": "2026-12-02T03:04:05Z"}
}

// lookDataAnything makes up a document's fields, of every kind.
func lookDataAnything() map[string]any {
	d := map[string]any{
		lookDataWord("text"): lookDataText(), lookDataWord("n"): float64(rand.IntN(1e9)), lookDataWord("half"): float64(rand.IntN(1000)) + 0.5,
		lookDataWord("yes"): true, lookDataWord("no"): false, lookDataWord("nothing"): nil, lookDataWord("empty"): map[string]any{},
		lookDataWord("list"): []any{lookDataText(), float64(-rand.IntN(100)), nil, map[string]any{lookDataWord(""): lookDataText()}},
		lookDataWord("a b"):  map[string]any{lookDataWord("ü"): map[string]any{lookDataWord(""): lookDataText()}},
	}
	return d
}

// lookDataFlags puts flags before the path, after it, or on both sides.
func lookDataFlags(command, path string, flags ...[]string) []string {
	flags = slices.Clone(flags)
	rand.Shuffle(len(flags), func(i, j int) { flags[i], flags[j] = flags[j], flags[i] })
	at := rand.IntN(len(flags) + 1)
	args := append([]string{"data", command}, slices.Concat(flags[:at]...)...)
	return append(append(args, path), slices.Concat(flags[at:]...)...)
}

// lookDataObject reads one JSON object, and nothing after it.
func lookDataObject(t *testing.T, r lookDataRun, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("%q isn't a JSON object: %v\n%v", s, err, r)
	}
	return v
}

// lookDataList reads what list printed, plain or as JSON, and wants just these documents.
func lookDataList(t *testing.T, r lookDataRun, asJSON bool, want []map[string]any) {
	t.Helper()
	if r.exit != 0 {
		t.Fatalf("want a list: %v", r)
	}
	var lines []string
	if r.stdout != "" {
		lines = strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	}
	paths := func() (p []any) {
		for _, d := range want {
			p = append(p, d["path"])
		}
		return p
	}
	if len(lines) != len(want) {
		t.Fatalf("%d lines, want these %d documents, one per line: %q\n%.3000s", len(lines), len(want), paths(), r)
	}
	for i, line := range lines {
		if asJSON {
			if got := lookDataObject(t, r, line); !reflect.DeepEqual(got, want[i]) {
				t.Fatalf("line %d is\n%s, want\n%v\nof %q", i+1, line, want[i], paths())
			}
			continue
		}
		path, fields, ok := strings.Cut(line, "\t")
		if !ok || path != want[i]["path"] {
			t.Fatalf("line %d is %q, want the path %q, a tab and the fields, of %q", i+1, line, want[i]["path"], paths())
		}
		if got := lookDataObject(t, r, fields); !reflect.DeepEqual(got, want[i]["data"]) {
			t.Fatalf("line %d has the fields\n%s, want\n%v", i+1, fields, want[i]["data"])
		}
	}
}

// lookDataSplit is whatever -json is, as a flag that may be there or not.
func lookDataSplit(asJSON bool) [][]string {
	if asJSON {
		return [][]string{{"-json"}}
	}
	return nil
}

func TestLookAtDataGet(t *testing.T) {
	t.Parallel()
	coll := lookDataWord("")
	docs := []map[string]any{lookDataDoc(coll+"/"+lookDataWord(""), map[string]any{})}
	for _, id := range []string{lookDataWord("P-"), lookDataWord("a b"), lookDataWord("50%25"), lookDataWord("q?x=1&y#"), lookDataWord("naïve+")} {
		docs = append(docs, lookDataDoc(coll+"/"+id, lookDataAnything()),
			lookDataDoc(coll+"/"+id+"/"+lookDataWord("sub")+"/"+lookDataWord(""), lookDataAnything()))
	}
	typed := lookDataDoc(coll+"/"+lookDataWord("typed"), map[string]any{"at": "2026-05-06T07:08:09.000000Z", "where": "NaN"})
	typed["types"] = map[string]any{"at": "timestamp", "where": "double"}
	docs = append(docs, typed)
	api := newLookDataAPI(t, lookDataWord("tok."), docs...)
	for i, d := range docs {
		asJSON := i%2 == 0 || d["types"] != nil
		r := lookData(t, api.env(), lookDataFlags("get", d["path"].(string), lookDataSplit(asJSON)...)...)
		if r.exit != 0 {
			t.Fatalf("want the document: %v", r)
		}
		want := d["data"]
		if asJSON {
			want = d
		}
		if got := lookDataObject(t, r, r.stdout); !reflect.DeepEqual(any(got), want) {
			t.Fatalf("want %v: %v", want, r)
		}
		lookDataAgain(t, r, api.env())
	}
	if n := api.asked(); n != 2*len(docs) {
		t.Errorf("%d requests for %d documents, each read twice", n, len(docs))
	}
}

// lookDataShop is a collection to filter and sort, and others that have to stay out.
type lookDataShop struct {
	coll, title, price, open, tags, meta, rank, odd, note string
	docs                                                  []map[string]any
}

func newLookDataShop() *lookDataShop {
	s := &lookDataShop{coll: lookDataWord(""), title: lookDataWord("t"), price: lookDataWord("p"), open: lookDataWord("o"), tags: lookDataWord("g"),
		meta: lookDataWord("m"), rank: lookDataWord("r"), odd: lookDataWord("zip ") + " " + lookDataWord(""), note: lookDataWord("in")}
	if rand.IntN(2) == 0 {
		s.coll = lookDataWord("") + "/" + lookDataWord("") + "/" + s.coll
	}
	prices := rand.Perm(200)
	ranks := rand.Perm(200)
	for i := range 14 + rand.IntN(10) {
		tags := []any{[]string{"red", "blue", "green"}[i%3]}
		if i%2 == 0 {
			tags = append(tags, "large")
		}
		data := map[string]any{s.title: lookDataText(), s.price: float64(prices[i]) - 60.5, s.open: i%2 == 0, s.tags: tags,
			s.meta: map[string]any{s.rank: float64(ranks[i])}, s.odd: []any{"7", 7.0, "7 == 7", nil}[i%4]}
		if i%3 > 0 {
			data[s.note] = lookDataWord([]string{"", "é", "Z"}[i%3])
		}
		s.docs = append(s.docs, lookDataDoc(s.coll+"/"+lookDataWord(""), data))
	}
	return s
}

func (s *lookDataShop) others() []map[string]any {
	d := s.docs[0]["data"].(map[string]any)
	return []map[string]any{lookDataDoc(s.coll+"x/"+lookDataWord(""), d), lookDataDoc(s.docs[0]["path"].(string)+"/"+s.coll[strings.LastIndex(s.coll, "/")+1:]+"/"+lookDataWord(""), d)}
}

// pick is the documents whose fields are right, in the order of a key.
func (s *lookDataShop) pick(right func(d map[string]any) bool, by func(a, b map[string]any) int) []map[string]any {
	var out []map[string]any
	for _, d := range s.docs {
		if right(d["data"].(map[string]any)) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b map[string]any) int {
		if by != nil {
			if c := by(a["data"].(map[string]any), b["data"].(map[string]any)); c != 0 {
				return c
			}
		}
		return strings.Compare(a["path"].(string), b["path"].(string))
	})
	return out
}

func TestLookAtDataList(t *testing.T) {
	t.Parallel()
	s := newLookDataShop()
	api := newLookDataAPI(t, lookDataWord("tok."), append(s.others(), s.docs...)...)
	all := func(map[string]any) bool { return true }
	number := func(f func(d map[string]any) any) func(a, b map[string]any) int {
		return func(a, b map[string]any) int { return int(4 * (f(a).(float64) - f(b).(float64))) }
	}
	price := func(d map[string]any) float64 { return d[s.price].(float64) }
	rank := func(d map[string]any) any { return d[s.meta].(map[string]any)[s.rank] }
	byPrice := number(func(d map[string]any) any { return d[s.price] })
	down := func(by func(a, b map[string]any) int) func(a, b map[string]any) int {
		return func(a, b map[string]any) int { return by(b, a) }
	}
	has := func(d map[string]any, tag string) bool { return slices.Contains(d[s.tags].([]any), any(tag)) }
	some := s.docs[rand.IntN(len(s.docs))]["data"].(map[string]any)
	quoted := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	mid := price(some)
	where := func(f ...string) (flags [][]string) {
		for _, w := range f {
			flags = append(flags, []string{"-where", w})
		}
		return flags
	}
	order := func(f ...string) []string {
		var flags []string
		for _, o := range f {
			flags = append(flags, "-order-by", o)
		}
		return flags
	}
	n := 1 + rand.IntN(5)
	first := func(n int, docs []map[string]any) []map[string]any { return docs[:min(n, len(docs))] }
	for _, c := range []struct {
		name  string
		flags [][]string
		want  []map[string]any
	}{
		{"all", nil, s.pick(all, nil)},
		{"true", where(s.open + " == true"), s.pick(func(d map[string]any) bool { return d[s.open] == true }, nil)},
		{"false", where(s.open + " == false"), s.pick(func(d map[string]any) bool { return d[s.open] == false }, nil)},
		{"a string with anything in it", where(s.title + " == " + quoted(some[s.title])),
			s.pick(func(d map[string]any) bool { return d[s.title] == some[s.title] }, nil)},
		{"a field with a space, and a string of digits", where("`" + s.odd + "` == \"7\""), s.pick(func(d map[string]any) bool { return d[s.odd] == "7" }, nil)},
		{"a number", where("`" + s.odd + "` == 7"), s.pick(func(d map[string]any) bool { return d[s.odd] == 7.0 }, nil)},
		{"a string with an operator in it", where("`" + s.odd + "` == \"7 == 7\""), s.pick(func(d map[string]any) bool { return d[s.odd] == "7 == 7" }, nil)},
		{"null", where("`" + s.odd + "` == null"), s.pick(func(d map[string]any) bool { return d[s.odd] == nil }, nil)},
		{"another", where(fmt.Sprintf("%s != %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) != mid }, byPrice)},
		{"less", where(fmt.Sprintf("%s < %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) < mid }, byPrice)},
		{"at most", where(fmt.Sprintf("%s <= %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) <= mid }, byPrice)},
		{"more", where(fmt.Sprintf("%s > %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) > mid }, byPrice)},
		{"at least, inside", where(fmt.Sprintf("%s.%s >= %v", s.meta, s.rank, rank(some))),
			s.pick(func(d map[string]any) bool { return rank(d).(float64) >= rank(some).(float64) }, number(rank))},
		{"one of", where(fmt.Sprintf("%s in [%v, 5000, %q]", s.price, mid, "x, y")), s.pick(func(d map[string]any) bool { return price(d) == mid }, nil)},
		{"none of", where(fmt.Sprintf("%s not-in [%v, 5000]", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) != mid }, byPrice)},
		{"in a list", where(s.tags + ` array-contains "large"`), s.pick(func(d map[string]any) bool { return has(d, "large") }, nil)},
		{"some in a list", where(s.tags + ` array-contains-any ["red", "blue"]`),
			s.pick(func(d map[string]any) bool { return has(d, "red") || has(d, "blue") }, nil)},
		{"two filters", where(s.open+" == true", fmt.Sprintf("%s >= %v", s.price, mid)),
			s.pick(func(d map[string]any) bool { return d[s.open] == true && price(d) >= mid }, byPrice)},
		{"three filters", where(s.open+" == true", s.tags+` array-contains "red"`, fmt.Sprintf("%s < %v", s.price, mid)),
			s.pick(func(d map[string]any) bool { return d[s.open] == true && has(d, "red") && price(d) < mid }, byPrice)},
		{"nothing", where(s.price + " > 5000"), nil},
		{"sorted", [][]string{order(s.price)}, s.pick(all, byPrice)},
		{"sorted up", [][]string{order(s.price + " asc")}, s.pick(all, byPrice)},
		{"sorted down", [][]string{order(s.meta + "." + s.rank + " desc")}, s.pick(all, down(number(rank)))},
		{"sorted by a field that some lack", [][]string{order(s.note)}, s.pick(func(d map[string]any) bool { return d[s.note] != nil },
			func(a, b map[string]any) int { return strings.Compare(a[s.note].(string), b[s.note].(string)) })},
		{"sorted by two", [][]string{order(s.open+" desc", s.price)}, s.pick(all, func(a, b map[string]any) int {
			if a[s.open] != b[s.open] {
				if a[s.open] == true {
					return -1
				}
				return 1
			}
			return byPrice(a, b)
		})},
		{"some", [][]string{{"-limit", fmt.Sprint(n)}}, first(n, s.pick(all, nil))},
		{"more than there are", [][]string{{"-limit", "400"}}, s.pick(all, nil)},
		{"all at once", append(where(s.open+" == true"), order(s.price+" desc"), []string{"-limit", fmt.Sprint(n)}),
			first(n, s.pick(func(d map[string]any) bool { return d[s.open] == true }, down(byPrice)))},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, asJSON := range []bool{false, true} {
				r := lookData(t, api.env(), lookDataFlags("list", s.coll, append(lookDataSplit(asJSON), c.flags...)...)...)
				lookDataList(t, r, asJSON, c.want)
				lookDataAgain(t, r, api.env())
			}
		})
	}
}

// The API gives pages. A list goes on until it has all that was asked for.
func TestLookAtDataListGoesOn(t *testing.T) {
	t.Parallel()
	coll, field := lookDataWord(""), lookDataWord("")
	var docs []map[string]any
	for i := range 2*query.MaxLimit + 1 + rand.IntN(300) {
		docs = append(docs, lookDataDoc(fmt.Sprintf("%s/%05d%s", coll, i, lookDataWord("")), map[string]any{field: float64(i)}))
	}
	list := func(api *lookDataAPI, want []map[string]any, flags ...[]string) {
		t.Helper()
		asJSON := rand.IntN(2) == 0
		lookDataList(t, lookData(t, api.env(), lookDataFlags("list", coll, append(flags, lookDataSplit(asJSON)...)...)...), asJSON, want)
	}
	turned := slices.Clone(docs)
	slices.Reverse(turned)
	api := newLookDataAPI(t, lookDataWord("tok."), docs...)
	list(api, docs)
	lookDataAgain(t, lookData(t, api.env(), "data", "list", coll), api.env())
	list(api, turned, []string{"-order-by", field + " desc"})
	some := query.DefaultLimit + 1 + rand.IntN(800)
	list(api, docs[:some], []string{"-limit", fmt.Sprint(some)})
	many := query.MaxLimit + 1 + rand.IntN(900)
	list(api, docs[:many], []string{"-limit", fmt.Sprint(many)})
	half := float64(rand.IntN(800))
	list(api, turned[:len(docs)-int(half)], []string{"-order-by", field + " desc"}, []string{"-where", fmt.Sprintf("%s >= %v", field, half)})

	// As many as fill pages to the last place.
	even := newLookDataAPI(t, lookDataWord("tok."), docs[:query.MaxLimit]...)
	list(even, docs[:query.MaxLimit])

	// A page can have fewer documents than its place in the list, and still not be the last.
	gaps := newLookDataAPI(t, lookDataWord("tok."), docs...)
	hidden := map[string]bool{}
	var seen []map[string]any
	for i, d := range docs {
		if i/query.DefaultLimit == 1 || rand.IntN(9) == 0 {
			hidden[d["path"].(string)] = true
		} else {
			seen = append(seen, d)
		}
	}
	gaps.hides = func(path string) bool { return hidden[path] }
	list(gaps, seen)

	// A rule may cap how many somebody lists at once. Who asks for a few gets them.
	capped := newLookDataAPI(t, lookDataWord("tok."), docs...)
	capped.pageCap = 5 + rand.IntN(40)
	list(capped, docs[:capped.pageCap], []string{"-limit", fmt.Sprint(capped.pageCap)})

	// What breaks off isn't a list.
	broken := newLookDataAPI(t, lookDataWord("tok."), docs...)
	why := lookDataWord("why ")
	broken.fails = func(w http.ResponseWriter, _ *http.Request, nth int) bool {
		if nth > 1 {
			lookDataFail(w, http.StatusServiceUnavailable, why)
		}
		return nth > 1
	}
	if r := lookData(t, broken.env(), "data", "list", coll); r.exit == 0 || !strings.Contains(r.stderr, why) {
		t.Errorf("the second page fails with %q, and the command exits with %d: %.300s", why, r.exit, r.stderr)
	}
}

// Whatever the API refuses, the command says what it was, and never the token.
func TestLookAtDataSaysWhatTheAPIAnswered(t *testing.T) {
	t.Parallel()
	coll, id := lookDataWord(""), lookDataWord("")
	path := coll + "/" + id
	token := lookDataWord("eyJ") + "." + lookDataWord("") + "-" + lookDataWord("_")
	why := lookDataWord("because ")
	const missing, denied = "does not exist", "may not read"
	for _, c := range []struct {
		name    string
		status  int
		body    string
		want    []string
		wantNot []string
	}{
		{"missing", http.StatusNotFound, `{"error": "not found"}`, []string{"404", missing}, []string{"403", denied}},
		{"denied", http.StatusForbidden, `{"error": "permission denied"}`, []string{"403", denied}, []string{"404", missing}},
		{"a token that is over", http.StatusUnauthorized, `{"error": "` + why + `"}`, []string{"401", why}, []string{missing, denied}},
		{"a bad question", http.StatusBadRequest, `{"error": "` + why + `"}`, []string{"400", why}, []string{missing, denied}},
		{"no database", http.StatusServiceUnavailable, `{"error": "` + why + `"}`, []string{"503", why}, []string{missing, denied}},
		{"an answer that names the token", http.StatusUnauthorized, `{"error": "` + why + ` ` + token + `"}`, []string{"401", why}, nil},
		{"a proxy's answer that names it", http.StatusBadGateway, "<html>Bearer " + token + "</html>", []string{"502"}, []string{missing, denied}},
		{"a page that isn't the API's", http.StatusOK, "<html>Hello</html>", nil, []string{missing, denied}},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := newLookDataAPI(t, token)
			api.fails = func(w http.ResponseWriter, _ *http.Request, _ int) bool {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
				return true
			}
			for _, args := range [][]string{{"get", path}, {"get", "-json", path}, {"list", coll}, {"list", coll, "-json"}} {
				if c.status == http.StatusNotFound && args[0] == "list" {
					continue // a collection without documents is empty, and never missing
				}
				r := lookData(t, api.env(), append([]string{"data"}, args...)...)
				if r.exit == 0 || r.stdout != "" {
					t.Errorf("the API answers %d, so want an error, and nothing on the standard output: %v", c.status, r)
				}
				want := c.want
				if c.want != nil && args[0] == "get" && c.status < 500 && c.status != http.StatusUnauthorized && c.status != http.StatusBadRequest {
					want = append(slices.Clone(c.want), path)
				}
				for _, w := range want {
					if !strings.Contains(r.stderr, w) {
						t.Errorf("the API answers %d, and the command doesn't say %q: %v", c.status, w, r)
					}
				}
				for _, w := range c.wantNot {
					if strings.Contains(strings.ReplaceAll(r.stderr, api.URL, ""), w) {
						t.Errorf("the API answers %d, and the command says %q: %v", c.status, w, r)
					}
				}
				if strings.Contains(r.stdout+r.stderr, token) {
					t.Errorf("the command prints the token: %v", r)
				}
			}
		})
	}
}

// The token comes from a file or the environment, and goes to the API and nowhere else.
func TestLookAtDataToken(t *testing.T) {
	t.Parallel()
	doc := lookDataDoc(lookDataWord("")+"/"+lookDataWord(""), lookDataAnything())
	path := doc["path"].(string)
	coll, _, _ := strings.Cut(path, "/")
	fromFile, fromEnv := lookDataWord("file."), lookDataWord("env.")
	file := filepath.Join(t.TempDir(), lookDataWord("token "))
	if err := os.WriteFile(file, []byte(fromFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ask := func(token string, env []string, flags ...[]string) {
		t.Helper()
		api := newLookDataAPI(t, token, doc)
		url := []string{"-url", api.URL + "/"}
		for _, asJSON := range []bool{false, true} {
			r := lookData(t, append([]string{"FLYERBASE_DATA_URL=http://127.0.0.1:1"}, env...),
				lookDataFlags("list", coll, slices.Concat([][]string{url}, flags, lookDataSplit(asJSON))...)...)
			lookDataList(t, r, asJSON, []map[string]any{doc})
			if token != "" && strings.Contains(r.stdout+r.stderr, token) {
				t.Errorf("the command prints the token: %v", r)
			}
		}
		if r := lookData(t, env, lookDataFlags("get", path, append(flags, url)...)...); r.exit != 0 || !reflect.DeepEqual(any(lookDataObject(t, r, r.stdout)), doc["data"]) {
			t.Errorf("want the document: %v", r)
		}
	}
	inEnv := []string{"FLYERBASE_TOKEN=" + fromEnv}
	ask(fromEnv, inEnv)
	ask(fromFile, nil, []string{"-token-file", file})
	ask(fromFile, inEnv, []string{"-token-file", file})
	// Without a token, the API sees somebody who isn't signed in.
	ask("", nil)

	// A token that can't be read isn't the same as none: then the API isn't asked.
	api := newLookDataAPI(t, fromEnv, doc)
	gone := file + "-gone"
	if r := lookData(t, api.env(), "data", "get", "-token-file", gone, path); r.exit == 0 || r.stdout != "" || !strings.Contains(r.stderr, filepath.Base(gone)) {
		t.Errorf("the token's file isn't there, so want an error that names it: %v", r)
	}
	if n := api.asked(); n > 0 {
		t.Errorf("the token's file isn't there, and the API was asked %d times", n)
	}
}

// What the command doesn't understand it doesn't ask, and there is nothing that it could write.
func TestLookAtDataRefuses(t *testing.T) {
	t.Parallel()
	coll := lookDataWord("")
	doc := lookDataDoc(coll+"/"+lookDataWord(""), map[string]any{"published": true, "title": "a"})
	path := doc["path"].(string)
	api := newLookDataAPI(t, lookDataWord("tok."), doc)
	if r := lookData(t, api.env(), "data", "list", coll, "-where", "published == true", "-order-by", "title", "-limit", "3"); r.exit != 0 {
		t.Fatalf("want a list: %v", r)
	}
	asked := api.asked()
	for _, args := range [][]string{
		{"data"},
		{"data", "get"}, {"data", "list"}, {"data", "get", path, path}, {"data", "list", coll, coll},
		{"data", "list", coll, "-where", "published"}, {"data", "list", coll, "-where", "published =="},
		{"data", "list", coll, "-where", "published = true"}, {"data", "list", coll, "-where", "published == tru"},
		{"data", "list", coll, "-where", "title == a"}, {"data", "list", coll, "-where", "published == true true"},
		{"data", "list", coll, "-where", ""}, {"data", "list", coll, "-order-by", "title sideways"},
		{"data", "list", coll, "-limit", "0"}, {"data", "list", coll, "-limit", "-3"}, {"data", "list", coll, "-limit", "ten"},
		{"data", "set", path, `{"title": "b"}`}, {"data", "delete", path}, {"data", "update", path, `{"title": "b"}`},
		{"data", "create", coll + "/new", `{"title": "b"}`},
	} {
		if r := lookData(t, api.env(), args...); r.exit == 0 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error, and nothing on the standard output: %v", r)
		}
		if n := api.asked(); n != asked {
			t.Errorf("flyerbase %q makes no sense, and still asked the API", args)
			asked = n
		}
	}
	// These the API refuses: a collection isn't a document, nor the other way round.
	for _, args := range [][]string{{"data", "get", coll}, {"data", "list", path}} {
		if r := lookData(t, api.env(), args...); r.exit == 0 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error, and nothing on the standard output: %v", r)
		}
	}
	// Nobody is there to answer.
	api.Close()
	if r := lookData(t, api.env(), "data", "get", path); r.exit == 0 || r.stdout != "" || r.stderr == "" || strings.Contains(r.stderr, api.token) {
		t.Errorf("the API isn't there, so want an error without the token: %v", r)
	}
}

// What a person sees: a document, a list, and the two ways not to get one.
func TestLookAtDataDemo(t *testing.T) {
	post := func(id, title string, published bool) map[string]any {
		return lookDataDoc("posts/"+id, map[string]any{"title": title, "published": published})
	}
	api := newLookDataAPI(t, "demo-token", post("p1", "Jazz night", true), post("p2", "Draft", false), post("p3", "Book fair", true))
	api.fails = func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if strings.HasSuffix(r.URL.Path, "/p2") {
			lookDataFail(w, http.StatusForbidden, "permission denied")
			return true
		}
		return false
	}
	var wrong []string
	show := func(line string, exit int, words []string, args ...string) {
		r := lookData(t, api.env(), args...)
		said := r.stderr
		if lines := strings.Split(said, "\n"); len(lines) > 3 {
			said = strings.Join(lines[:2], "\n") + "\n...\n" // the usage, before there is such a command
		}
		fmt.Printf("$ %s\n%s", line, r.stdout+said)
		at := 0
		for _, w := range words {
			i := strings.Index((r.stdout + r.stderr)[at:], w)
			if i < 0 {
				wrong = append(wrong, fmt.Sprintf("%s: no %q in its place", line, w))
				break
			}
			at += i
		}
		if r.exit != exit {
			wrong = append(wrong, fmt.Sprintf("%s: exits with %d, want %d", line, r.exit, exit))
		}
	}
	show("flyerbase data get posts/p1", 0, []string{"Jazz night"}, "data", "get", "posts/p1")
	show("flyerbase data list posts -where 'published == true' -order-by title -limit 10", 0, []string{"posts/p3\t", "Book fair", "posts/p1\t", "Jazz night"},
		"data", "list", "posts", "-where", "published == true", "-order-by", "title", "-limit", "10")
	show("flyerbase data get posts/p2", 1, []string{"may not read"}, "data", "get", "posts/p2")
	show("flyerbase data get posts/p9", 1, []string{"does not exist"}, "data", "get", "posts/p9")
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
