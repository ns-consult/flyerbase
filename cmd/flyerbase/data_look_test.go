package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
)

// These tests call the command in this process, since starting a program for each of some
// hundred cases takes long. A few of each kind also run the program itself, and have to come
// out the same: this test binary, which is flyerbase when it is started with lookDataEnv.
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

// lookDataProgram starts flyerbase with these arguments, and of FLYERBASE_* with only these variables.
func lookDataProgram(t *testing.T, env []string, args ...string) lookDataRun {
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
	// Under -race, a program would sleep for a second before it ends.
	cmd.Env = append(append(cmd.Env, lookDataEnv+"=1", "GORACE=atexit_sleep_ms=0"), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if e := (*exec.ExitError)(nil); err != nil && !errors.As(err, &e) {
		t.Fatal(err)
	}
	return lookDataRun{args: args, stdout: stdout.String(), stderr: stderr.String(), exit: cmd.ProcessState.ExitCode()}.quiet(t)
}

// quiet wants nothing on the error output of a command that went well.
func (r lookDataRun) quiet(t *testing.T) lookDataRun {
	t.Helper()
	if r.exit == 0 && r.stderr != "" {
		t.Errorf("nothing went wrong, and still something is on the error output: %.2000v", r)
	}
	return r
}

// lookData does what the program does with these arguments, and of FLYERBASE_* with only these
// variables. It changes what the whole process has, so no test that calls it is parallel.
func lookData(t *testing.T, env []string, args ...string) lookDataRun {
	t.Helper()
	if len(args) == 0 || args[0] != "data" {
		t.Fatalf("flyerbase %q isn't the data command", args)
	}
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "FLYERBASE_") {
			_ = os.Unsetenv(k)
			defer func() { _ = os.Setenv(k, v) }()
		}
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
		defer func() { _ = os.Unsetenv(k) }()
	}
	// These stand in for the program's own outputs, so that whatever is printed past the two
	// writers is seen too.
	dir := t.TempDir()
	var files [2]*os.File
	for i := range files {
		f, err := os.Create(filepath.Join(dir, fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		files[i] = f
	}
	r := lookDataRun{args: args}
	func() {
		stdout, stderr := os.Stdout, os.Stderr
		defer func() { os.Stdout, os.Stderr = stdout, stderr }()
		os.Stdout, os.Stderr = files[0], files[1]
		if err := dataCmd(slices.Clone(args[1:]), os.Stdout, os.Stderr); err != nil { // as in main
			_, _ = fmt.Fprintln(os.Stderr, "flyerbase data:", err)
			r.exit = 1
		}
	}()
	http.DefaultTransport.(*http.Transport).CloseIdleConnections() // as when a program ends
	for i, to := range []*string{&r.stdout, &r.stderr} {
		b, err := os.ReadFile(files[i].Name())
		if err != nil {
			t.Fatal(err)
		}
		*to = string(b)
	}
	return r.quiet(t)
}

// lookDataBoth is lookData, and wants the program itself to come out the same.
func lookDataBoth(t *testing.T, env []string, args ...string) lookDataRun {
	t.Helper()
	r := lookData(t, env, args...)
	if p := lookDataProgram(t, env, args...); p.exit != r.exit || p.stdout != r.stdout || p.stderr != r.stderr {
		t.Errorf("as a program of its own, %.2000v\nand called in this process, %.2000v", p, r)
	}
	return r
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
	// at is the path that the API is under, such as /flyers, or nothing.
	at string
	// pageCap refuses a query for more than that many documents, as a rule can.
	pageCap int
	// hides leaves documents out of the pages that they would be on, as the rules do.
	hides func(path string) bool
	// indent gives answers on many lines, and more so many documents over the limit of a query.
	indent bool
	more   int
	// fails answers instead, if it is set and says so.
	fails func(w http.ResponseWriter, r *http.Request, nth int) bool

	mu       sync.Mutex
	requests int
	// most is how many documents the command is to print, or 0 for all, and given how many it has.
	most, given int
	cursors     map[string]lookDataCursor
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

// set changes the stand-in while its server runs.
func (a *lookDataAPI) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *lookDataAPI) failsWith(fails func(w http.ResponseWriter, r *http.Request, nth int) bool) {
	a.set(func() { a.fails = fails })
}

func (a *lookDataAPI) env() []string {
	env := []string{"FLYERBASE_DATA_URL=" + a.URL}
	if a.token != "" {
		env = append(env, "FLYERBASE_TOKEN="+a.token)
	}
	return env
}

// expects says how many documents the next command is to print, or 0 for all of them.
func (a *lookDataAPI) expects(most int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.most, a.given = most, 0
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

// reply is an answer with what was asked for.
func (a *lookDataAPI) reply(w http.ResponseWriter, v any) {
	if !a.indent {
		lookDataReply(w, http.StatusOK, v)
		return
	}
	b, err := json.MarshalIndent(v, "", "    ")
	if err != nil {
		a.t.Error(err)
	}
	_, _ = w.Write(append(b, "\n\n"...))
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
	route, here := strings.CutPrefix(r.URL.Path, a.at)
	path, isDoc := strings.CutPrefix(route, "/v1/documents/")
	switch {
	case !here:
		a.t.Errorf("the command asked for %s, and the API is under %s", r.URL, a.at)
		lookDataFail(w, http.StatusNotFound, "no such route")
	case isDoc && r.Method == http.MethodGet:
		if strings.Count(path, "/")%2 != 1 {
			lookDataFail(w, http.StatusBadRequest, "bad request: not a document path")
			return
		}
		for _, d := range a.docs {
			if d["path"] == path {
				a.reply(w, d)
				return
			}
		}
		lookDataFail(w, http.StatusNotFound, "not found")
	case route == "/v1/query" && r.Method == http.MethodPost:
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
	if a.most > 0 && q.Limit > a.most-a.given {
		a.t.Errorf("the command asks for %d documents, with -limit %d and %d of them there", q.Limit, a.most, a.given)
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
	to := min(from+limit+a.more, len(found))
	page := []map[string]any{}
	for _, d := range found[from:to] {
		if a.hides == nil || !a.hides(d.Path) {
			page = append(page, byPath[d.Path])
		}
	}
	a.given += len(page)
	out := map[string]any{"documents": page, "readAt": 7}
	if to-from >= limit {
		cursor, _ := json.Marshal(query.Cursor{Path: fmt.Sprintf("%s/%d", lookDataWord(""), to)})
		next := base64.RawURLEncoding.EncodeToString(cursor)
		a.cursors[next] = lookDataCursor{of: string(of), at: to}
		out["nextCursor"] = next
	}
	a.reply(w, out)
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
	for i, f := range flags { // -limit 3, --limit 3, -limit=3 and --limit=3 are all the same
		f = slices.Clone(f)
		if rand.IntN(3) == 0 {
			for j := 0; j < len(f); j += 2 {
				f[j] = "-" + f[j]
			}
		}
		if len(f) == 2 && rand.IntN(3) == 0 {
			f = []string{f[0] + "=" + f[1]}
		}
		flags[i] = f
	}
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
	coll := lookDataWord("")
	docs := []map[string]any{lookDataDoc(coll+"/"+lookDataWord(""), map[string]any{})}
	for _, id := range []string{lookDataWord("P-"), lookDataWord("a b"), lookDataWord("50%25"), lookDataWord("q?x=1&y#"), lookDataWord("naïve+")} {
		docs = append(docs, lookDataDoc(coll+"/"+id, lookDataAnything()),
			lookDataDoc(coll+"/"+id+"/"+lookDataWord("sub")+"/"+lookDataWord(""), lookDataAnything()))
	}
	typed := lookDataDoc(coll+"/"+lookDataWord("typed"), map[string]any{"at": "2026-05-06T07:08:09.000000Z", "where": "NaN"})
	typed["types"] = map[string]any{"at": "timestamp", "where": "double"}
	delete(typed, "createTime") // as it is for a document from before there was one
	docs = append(docs, typed)
	api := newLookDataAPI(t, lookDataWord("tok."), docs...)
	for i, d := range docs {
		api.set(func() { api.indent = i%2 == 0 })
		for _, asJSON := range []bool{false, true} {
			run := lookData
			if i < 2 {
				run = lookDataBoth
			}
			r := run(t, api.env(), lookDataFlags("get", d["path"].(string), lookDataSplit(asJSON)...)...)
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
		}
	}
	if n := api.asked(); n != 2*len(docs)+2*2 {
		t.Errorf("%d requests for %d documents, each read twice and two of them four times", n, len(docs))
	}
}

// lookDataShop is a collection to filter and sort, and others that have to stay out.
type lookDataShop struct {
	coll, title, price, open, tags, meta, rank, odd, note string
	// These names have in them what a filter and an order are made of.
	op, tick, down, box, slash string
	docs                       []map[string]any
}

func newLookDataShop() *lookDataShop {
	s := &lookDataShop{coll: lookDataWord(""), title: lookDataWord("t"), price: lookDataWord("p"), open: lookDataWord("o"), tags: lookDataWord("g"),
		meta: lookDataWord("m"), rank: lookDataWord("r"), odd: lookDataWord("zip ") + " " + lookDataWord(""), note: lookDataWord("in"),
		op:   lookDataWord("") + []string{" == ", " in ", " < ", " array-contains "}[rand.IntN(4)] + lookDataWord("") + "." + lookDataWord(""),
		tick: lookDataWord("") + "`" + lookDataWord(" ") + `\` + lookDataWord(""), down: lookDataWord("") + " desc",
		box: lookDataWord("") + " " + lookDataWord(""), slash: lookDataWord("") + `\`}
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
			s.meta: map[string]any{s.rank: float64(ranks[i]), s.op: 200 - float64(ranks[i])}, s.tick: float64(prices[i] % 4), s.down: float64(-ranks[i]),
			s.box: map[string]any{s.rank: float64(prices[i]), s.slash: map[string]any{s.rank: float64(ranks[i])}}, s.slash: float64(prices[i]), s.odd: []any{"7", 7.0, "7 == 7", nil}[i%4]}
		if i%3 > 0 {
			data[s.note] = lookDataWord([]string{"", "é", "Z"}[i%3])
		}
		doc := lookDataDoc(s.coll+"/"+lookDataWord(""), data)
		if i%4 == 1 {
			doc["types"] = map[string]any{s.price: "double", s.meta + "." + s.rank: "double"}
		}
		if i%5 == 2 {
			delete(doc, "createTime") // as it is for a document from before there was one
		}
		s.docs = append(s.docs, doc)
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
	// A name in backticks, as in the docs: a backtick or a backslash in it has a backslash before it.
	ticks := func(name string) string {
		return "`" + strings.NewReplacer("`", "\\`", `\`, `\\`).Replace(name) + "`"
	}
	opOf := func(d map[string]any) any { return d[s.meta].(map[string]any)[s.op] }
	field := func(name string) func(d map[string]any) any { return func(d map[string]any) any { return d[name] } }
	in := func(names ...string) func(d map[string]any) any {
		return func(d map[string]any) any {
			var v any = d
			for _, name := range names {
				v = v.(map[string]any)[name]
			}
			return v
		}
	}
	n := 1 + rand.IntN(5)
	first := func(n int, docs []map[string]any) []map[string]any { return docs[:min(n, len(docs))] }
	for _, c := range []struct {
		name  string
		flags [][]string
		want  []map[string]any
		most  int
	}{
		{name: "all", want: s.pick(all, nil)},
		{"true", where(s.open + " == true"), s.pick(func(d map[string]any) bool { return d[s.open] == true }, nil), 0},
		{"false", where(s.open + " == false"), s.pick(func(d map[string]any) bool { return d[s.open] == false }, nil), 0},
		{"a string with anything in it", where(s.title + " == " + quoted(some[s.title])),
			s.pick(func(d map[string]any) bool { return d[s.title] == some[s.title] }, nil), 0},
		{"a field with a space, and a string of digits", where("`" + s.odd + "` == \"7\""), s.pick(func(d map[string]any) bool { return d[s.odd] == "7" }, nil), 0},
		{"a number", where("`" + s.odd + "` == 7"), s.pick(func(d map[string]any) bool { return d[s.odd] == 7.0 }, nil), 0},
		{"a string with an operator in it", where("`" + s.odd + "` == \"7 == 7\""), s.pick(func(d map[string]any) bool { return d[s.odd] == "7 == 7" }, nil), 0},
		{"null", where("`" + s.odd + "` == null"), s.pick(func(d map[string]any) bool { return d[s.odd] == nil }, nil), 0},
		{"another", where(fmt.Sprintf("%s != %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) != mid }, byPrice), 0},
		{"less", where(fmt.Sprintf("%s < %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) < mid }, byPrice), 0},
		{"at most", where(fmt.Sprintf("%s <= %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) <= mid }, byPrice), 0},
		{"more", where(fmt.Sprintf("%s > %v", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) > mid }, byPrice), 0},
		{"at least, inside", where(fmt.Sprintf("%s.%s >= %v", s.meta, s.rank, rank(some))),
			s.pick(func(d map[string]any) bool { return rank(d).(float64) >= rank(some).(float64) }, number(rank)), 0},
		{"one of", where(fmt.Sprintf("%s in [%v, 5000, %q]", s.price, mid, "x, y")), s.pick(func(d map[string]any) bool { return price(d) == mid }, nil), 0},
		{"none of", where(fmt.Sprintf("%s not-in [%v, 5000]", s.price, mid)), s.pick(func(d map[string]any) bool { return price(d) != mid }, byPrice), 0},
		{"in a list", where(s.tags + ` array-contains "large"`), s.pick(func(d map[string]any) bool { return has(d, "large") }, nil), 0},
		{"some in a list", where(s.tags + ` array-contains-any ["red", "blue"]`),
			s.pick(func(d map[string]any) bool { return has(d, "red") || has(d, "blue") }, nil), 0},
		{"two filters", where(s.open+" == true", fmt.Sprintf("%s >= %v", s.price, mid)),
			s.pick(func(d map[string]any) bool { return d[s.open] == true && price(d) >= mid }, byPrice), 0},
		{"three filters", where(s.open+" == true", s.tags+` array-contains "red"`, fmt.Sprintf("%s < %v", s.price, mid)),
			s.pick(func(d map[string]any) bool { return d[s.open] == true && has(d, "red") && price(d) < mid }, byPrice), 0},
		{"more than one space", where(s.open + "  ==   true"), s.pick(func(d map[string]any) bool { return d[s.open] == true }, nil), 0},
		{"a field with an operator and a dot in its name", where(fmt.Sprintf("%s.%s == %v", s.meta, ticks(s.op), opOf(some))), s.pick(func(d map[string]any) bool { return opOf(d) == opOf(some) }, nil), 0},
		{"a field with a backtick and a backslash in its name", where(ticks(s.tick) + " > 1"),
			s.pick(func(d map[string]any) bool { return d[s.tick].(float64) > 1 }, number(field(s.tick))), 0},
		{"sorted by a field with an operator in its name", [][]string{order(s.meta + "." + ticks(s.op) + " desc")}, s.pick(all, down(number(opOf))), 0},
		{"sorted by a field with a backtick in its name", [][]string{order(ticks(s.tick) + " asc")}, s.pick(all, number(field(s.tick))), 0},
		{"sorted by a field with a direction in its name", [][]string{order(ticks(s.down))}, s.pick(all, number(field(s.down))), 0},
		{"a field inside one in backticks", where(fmt.Sprintf("%s.%s > %v", ticks(s.box), s.rank, in(s.box, s.rank)(some))),
			s.pick(func(d map[string]any) bool { return in(s.box, s.rank)(d).(float64) > in(s.box, s.rank)(some).(float64) }, number(in(s.box, s.rank))), 0},
		{"a name that ends in a backslash", where(fmt.Sprintf("%s == %v", ticks(s.slash), some[s.slash])), s.pick(func(d map[string]any) bool { return d[s.slash] == some[s.slash] }, nil), 0},
		{"three names, two of them in backticks", where(fmt.Sprintf("%s.%s.%s == %v", ticks(s.box), ticks(s.slash), s.rank, in(s.box, s.slash, s.rank)(some))),
			s.pick(func(d map[string]any) bool { return in(s.box, s.slash, s.rank)(d) == in(s.box, s.slash, s.rank)(some) }, nil), 0},
		{"sorted by a field inside one in backticks", [][]string{order(ticks(s.box) + "." + ticks(s.slash) + "." + s.rank + " desc")}, s.pick(all, down(number(in(s.box, s.slash, s.rank)))), 0},
		{"sorted by a name that ends in a backslash", [][]string{order(ticks(s.slash) + "   desc")}, s.pick(all, down(number(field(s.slash)))), 0},
		{"nothing", where(s.price + " > 5000"), nil, 0},
		{"sorted", [][]string{order(s.price)}, s.pick(all, byPrice), 0},
		{"sorted up", [][]string{order(s.price + " asc")}, s.pick(all, byPrice), 0},
		{"sorted down", [][]string{order(s.meta + "." + s.rank + " desc")}, s.pick(all, down(number(rank))), 0},
		{"sorted by a field that some lack", [][]string{order(s.note)}, s.pick(func(d map[string]any) bool { return d[s.note] != nil },
			func(a, b map[string]any) int { return strings.Compare(a[s.note].(string), b[s.note].(string)) }), 0},
		{"sorted by two", [][]string{order(s.open+" desc", s.price)}, s.pick(all, func(a, b map[string]any) int {
			if a[s.open] != b[s.open] {
				if a[s.open] == true {
					return -1
				}
				return 1
			}
			return byPrice(a, b)
		}), 0},
		{"some", [][]string{{"-limit", fmt.Sprint(n)}}, first(n, s.pick(all, nil)), n},
		{"more than there are", [][]string{{"-limit", "400"}}, s.pick(all, nil), 400},
		{"all at once", append(where(s.open+" == true"), order(s.price+" desc"), []string{"-limit", fmt.Sprint(n)}),
			first(n, s.pick(func(d map[string]any) bool { return d[s.open] == true }, down(byPrice))), n},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, asJSON := range []bool{false, true} {
				api.expects(c.most)
				run := lookData
				if c.name == "two filters" { // which has no limit, so that the API counts nothing
					run = lookDataBoth
				}
				r := run(t, api.env(), lookDataFlags("list", s.coll, append(lookDataSplit(asJSON), c.flags...)...)...)
				lookDataList(t, r, asJSON, c.want)
			}
		})
	}
}

// Names of fields need no backticks where docs/data-api.md says so, and a value can be any JSON.
func TestLookAtDataFieldNames(t *testing.T) {
	coll := lookDataWord("")
	upper := strings.ToUpper(lookDataWord(""))
	names := []string{lookDataWord("a") + "At", upper, lookDataWord("") + "_" + lookDataWord(""), lookDataWord("") + "-" + lookDataWord(""), lookDataWord("") + fmt.Sprint(rand.IntN(100)),
		"_" + lookDataWord(""), "__" + lookDataWord("") + "__", "Z9_-" + lookDataWord(""), "asc", "desc", "in"}
	object, list := lookDataWord("o"), lookDataWord("l")
	var docs []map[string]any
	for i := range 6 {
		data, inside := map[string]any{}, map[string]any{}
		for _, name := range names {
			data[name], inside[name] = float64(i), float64(-i)
		}
		data["In-"+names[0]] = inside
		data[object] = map[string]any{"a b": []any{float64(i / 2), nil}, "c": "x == y"}
		data[list] = []any{float64(i / 2), map[string]any{"k": float64(i)}}
		docs = append(docs, lookDataDoc(fmt.Sprintf("%s/%d%s", coll, i, lookDataWord("")), data))
	}
	empty := lookDataDoc(coll+"/9"+lookDataWord(""), map[string]any{})
	api := newLookDataAPI(t, lookDataWord("tok."), append(slices.Clone(docs), empty)...)
	run := func(want []map[string]any, flags ...string) {
		t.Helper()
		asJSON := rand.IntN(2) == 0
		lookDataList(t, lookData(t, api.env(), slices.Concat([]string{"data", "list", coll}, flags, slices.Concat(lookDataSplit(asJSON)...))...), asJSON, want)
	}
	turned := slices.Clone(docs)
	slices.Reverse(turned)
	run(append(slices.Clone(docs), empty))
	lookDataList(t, lookData(t, api.env(), "data", "list", coll, "-json"), true, append(slices.Clone(docs), empty))
	for i, name := range names {
		run(docs[4:], "-where", name+" >= 4")
		run(turned, "-order-by", name+"   desc")
		if i%2 == 0 {
			run(turned, "-order-by", "In-"+names[0]+"."+name+"   asc")
		} else {
			run(docs[3:4], "-where", "In-"+names[0]+"."+name+" == -3")
		}
	}
	id := strings.TrimPrefix(docs[2]["path"].(string), coll+"/")
	run(docs[2:3], "-where", `__name__ == "`+id+`"`)
	run(append([]map[string]any{empty}, turned...), "-order-by", "__name__ desc")
	run(docs[2:4], "-where", object+` == {"a b": [1, null], "c": "x == y"}`)
	run(docs[5:], "-where", list+` == [2, {"k": 5}]`)
	run(docs[4:5], "-where", list+` array-contains {"k": 4}`)
	run(docs[1:3], "-where", list+` array-contains-any [{"k": 1}, {"k": 2}]`)
	run(docs[4:], "-where", object+` in [{"a b": [2, null], "c": "x == y"}, []]`)
}

// The first order goes first, also where the collection stands between the two, and so do all
// filters count.
func TestLookAtDataFlagsOnBothSides(t *testing.T) {
	coll, one, two := lookDataWord(""), lookDataWord("a"), lookDataWord("b")
	var docs []map[string]any
	for i := range 12 {
		docs = append(docs, lookDataDoc(fmt.Sprintf("%s/%s", coll, lookDataWord("")), map[string]any{one: float64(i / 4), two: float64(3 - i%4)}))
	}
	api := newLookDataAPI(t, lookDataWord("tok."), docs...)
	// Within each four of the same first field, the second goes up as the number goes down.
	want := []map[string]any{docs[11], docs[10], docs[9], docs[8], docs[7], docs[6], docs[5], docs[4], docs[3], docs[2], docs[1], docs[0]}
	r := lookData(t, api.env(), "data", "list", "-order-by", one+" desc", coll, "-order-by", two)
	lookDataList(t, r, false, want)
	r = lookData(t, api.env(), "data", "list", "-where", one+" >= 1", "-order-by", one+" desc", coll, "-json", "-order-by", two, "-where", one+" < 2")
	lookDataList(t, r, true, want[4:8])
}

// lookDataNumber finds this number, and no longer one.
func lookDataNumber(number string) *regexp.Regexp {
	return regexp.MustCompile(`[^0-9.-]` + regexp.QuoteMeta(number) + `[^0-9.eE]`)
}

// A number is what it is, to the last digit, on the way to the API and back.
func TestLookAtDataKeepsNumbers(t *testing.T) {
	coll, id, field := lookDataWord(""), lookDataWord(""), lookDataWord("n")
	for _, number := range []string{fmt.Sprintf("9007199254%06d", 740995+2*rand.IntN(1000)), fmt.Sprintf("-90071992547%05d", 1+2*rand.IntN(40000)), "1234567890123456789", "0.1234567890123456",
		"18446744073709551615", fmt.Sprintf("0.12345678901234567%04d", 1+2*rand.IntN(5000)), "-3.1400", "12345678901234567890123.50"} {
		api := newLookDataAPI(t, lookDataWord("tok."))
		doc := fmt.Sprintf(`{"path":%q,"data":{%q:%s,"in":{"side":[%s]}},"version":9007199254740993}`, coll+"/"+id, field, number, number)
		asks := ""
		api.failsWith(func(w http.ResponseWriter, r *http.Request, _ int) bool {
			body := doc
			if r.Method == http.MethodPost {
				raw, _ := io.ReadAll(r.Body)
				asks = string(raw)
				body = `{"documents":[` + doc + `],"readAt":7}`
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return true
		})
		where := []string{"-where", field + " == " + number}
		among := func(op string) []string {
			return []string{"list", coll, "-where", field + " " + op + " [7, " + number + "]"}
		}
		for _, args := range [][]string{{"get", coll + "/" + id}, {"get", coll + "/" + id, "-json"}, append([]string{"list", coll}, where...), append([]string{"list", coll, "-json"}, where...),
			among("in"), among("not-in"), among("array-contains-any"), among("=="), {"list", coll, "-where", field + ` == {"a": {"b": ` + number + `}}`}} {
			r := lookData(t, api.env(), append([]string{"data"}, args...)...)
			if r.exit != 0 || len(lookDataNumber(number).FindAllString(r.stdout, -1)) != 2 || slices.Contains(args, "-json") && !strings.Contains(r.stdout, "9007199254740993") {
				t.Errorf("want the number %s as the API gives it: %v", number, r)
			}
			asked := ""
			api.set(func() { asked = asks })
			if args[0] == "list" && !lookDataNumber(number).MatchString(asked) {
				t.Errorf("the API was asked %s, want the number %s in it: %v", asked, number, r)
			}
		}
	}
}

// The API gives pages. A list goes on until it has all that was asked for.
func TestLookAtDataListGoesOn(t *testing.T) {
	coll, field := lookDataWord(""), lookDataWord("")
	var docs []map[string]any
	for i := range 2*query.MaxLimit + 1 + rand.IntN(300) {
		docs = append(docs, lookDataDoc(fmt.Sprintf("%s/%05d%s", coll, i, lookDataWord("")), map[string]any{field: float64(i)}))
	}
	list := func(api *lookDataAPI, want []map[string]any, flags ...[]string) {
		t.Helper()
		api.expects(0)
		if i := slices.IndexFunc(flags, func(f []string) bool { return f[0] == "-limit" }); i >= 0 {
			api.expects(len(want))
		}
		asJSON := rand.IntN(2) == 0
		lookDataList(t, lookData(t, api.env(), lookDataFlags("list", coll, append(flags, lookDataSplit(asJSON)...)...)...), asJSON, want)
	}
	turned := slices.Clone(docs)
	slices.Reverse(turned)
	api := newLookDataAPI(t, lookDataWord("tok."), docs...)
	list(api, docs)
	lookDataBoth(t, api.env(), "data", "list", coll)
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

	// The API may write its JSON on many lines, and list has one for each document still.
	lines := newLookDataAPI(t, lookDataWord("tok."), docs...)
	lines.set(func() { lines.indent = true })
	lookDataList(t, lookData(t, lines.env(), "data", "list", coll), false, docs)
	lookDataList(t, lookData(t, lines.env(), "data", "list", "-json", coll), true, docs)

	// Whoever answers with more than was asked for doesn't make the list longer than -limit.
	generous := newLookDataAPI(t, lookDataWord("tok."), docs...)
	generous.set(func() { generous.more = 1 + rand.IntN(20) })
	for _, n := range []int{1, 2 + rand.IntN(50), query.MaxLimit + 1 + rand.IntN(100)} {
		for _, asJSON := range []bool{false, true} {
			r := lookData(t, generous.env(), slices.Concat([]string{"data", "list", coll, "-limit", fmt.Sprint(n)}, slices.Concat(lookDataSplit(asJSON)...))...)
			lookDataList(t, r, asJSON, docs[:n])
		}
	}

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
	gaps.set(func() { gaps.hides = func(path string) bool { return hidden[path] } })
	list(gaps, seen)
	for _, n := range []int{1 + rand.IntN(50), query.DefaultLimit + rand.IntN(100), query.MaxLimit + rand.IntN(200)} {
		list(gaps, seen[:n], []string{"-limit", fmt.Sprint(n)})
	}

	// Not even with nothing in it at all.
	empty := newLookDataAPI(t, lookDataWord("tok."), docs...)
	from := query.MaxLimit + rand.IntN(200)
	empty.set(func() { empty.hides = func(path string) bool { return path < docs[from]["path"].(string) } })
	list(empty, docs[from:])
	list(empty, docs[from:from+7], []string{"-limit", "7"})

	// A rule may cap how many somebody lists at once. Who asks for a few gets them.
	capped := newLookDataAPI(t, lookDataWord("tok."), docs...)
	capped.set(func() { capped.pageCap = 5 + rand.IntN(40) })
	list(capped, docs[:capped.pageCap], []string{"-limit", fmt.Sprint(capped.pageCap)})

	good := `{"path": "` + coll + `/w", "data": {}}`
	// What breaks off isn't a list, whatever it is that comes instead of the second page.
	for _, c := range []struct {
		status int
		body   string
		says   []string
	}{
		{http.StatusNotFound, `{"error": "gone for now"}`, []string{"404", "gone for now"}},
		{http.StatusForbidden, `{"error": "not any more"}`, []string{"403", "may not read", coll, "not any more"}},
		{http.StatusUnauthorized, `{"error": "it is over"}`, []string{"401", "it is over"}},
		{http.StatusOK, `{}`, nil}, {http.StatusOK, `<html>Hello</html>`, nil}, {http.StatusOK, ``, nil}, {http.StatusOK, `{"documents": [{}]}`, nil},
		{http.StatusOK, `{"documents": [`, nil}, {http.StatusOK, `{"documents": [` + good + `, {"path": "` + coll + `/x"}]}`, nil},
		{http.StatusOK, `{"documents": [` + good + `, {"path": "` + coll + `/x", "data": []}, ` + good + `]}`, nil}, {http.StatusOK, `{"documents": [` + good + `]} and more`, nil},
	} {
		api := newLookDataAPI(t, lookDataWord("tok."), docs...)
		api.failsWith(func(w http.ResponseWriter, _ *http.Request, nth int) bool {
			if nth > 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			}
			return nth > 1
		})
		for _, args := range [][]string{{"data", "list", coll}, {"data", "list", "-json", "-limit", fmt.Sprint(query.MaxLimit + 5), coll}} {
			r := lookData(t, api.env(), args...)
			if r.exit != 1 || r.stderr == "" {
				t.Errorf("instead of the second page comes %d %s, and the command exits with %d: %.300s", c.status, c.body, r.exit, r.stderr)
			}
			if strings.Contains(r.stderr, "does not exist") {
				t.Errorf("a list is never missing, and with %d for the second page the command says so: %.300s", c.status, r.stderr)
			}
			for _, w := range c.says {
				if !strings.Contains(r.stderr, w) {
					t.Errorf("instead of the second page comes %d %s, and the command doesn't say %q: %.300s", c.status, c.body, w, r.stderr)
				}
			}
			api.set(func() { api.requests = 0 })
		}
	}
	// Nor is the token printed then, or the answer lost, whatever the status is and wherever the token is from.
	token, why := lookDataWord("tok."), lookDataWord("why ")
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken := newLookDataAPI(t, token, docs...)
	for _, status := range []int{0, 400, 401, 403, 404, 409, 429, 500, 503} {
		broken.failsWith(func(w http.ResponseWriter, _ *http.Request, nth int) bool {
			if nth > 1 && status == 0 {
				panic(http.ErrAbortHandler) // it hangs up
			}
			if nth > 1 {
				lookDataFail(w, status, why+" "+token)
			}
			return nth > 1
		})
		says := []string{fmt.Sprint(status), why}
		if status == 0 {
			says = []string{broken.Listener.Addr().String()}
		}
		for _, r := range []lookDataRun{
			lookData(t, broken.env(), "data", "list", coll),
			lookData(t, []string{"FLYERBASE_DATA_URL=" + broken.URL}, "data", "list", coll, "-token-file", file, "-json"),
		} {
			if r.exit != 1 || strings.Contains(r.stdout+r.stderr, token) || slices.ContainsFunc(says, func(w string) bool { return !strings.Contains(r.stderr, w) }) {
				t.Errorf("the second page fails with %d and the token in its words, and the command exits with %d, want %q and no token: %.300s", status, r.exit, says, r.stderr)
			}
			broken.set(func() { broken.requests = 0 })
		}
	}
}

// Whatever the API refuses, the command says what it was, and never the token.
func TestLookAtDataSaysWhatTheAPIAnswered(t *testing.T) {
	coll, id := lookDataWord(""), lookDataWord("")
	path := coll + "/" + id
	token := lookDataWord("eyJ") + "." + lookDataWord("") + "-" + lookDataWord("_")
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	why := lookDataWord("because ")
	said := `{"error": "` + why + `"}`
	page := "<html>" + why + "</html>"
	const missing, denied = "does not exist", "may not read"
	for _, c := range []struct {
		name      string
		status    int
		body      string
		get, list []string
		not       []string
	}{
		{"missing", http.StatusNotFound, said, []string{"404", missing, path, why}, []string{"404", why}, []string{"403", denied}},
		{"missing, in a proxy's words", http.StatusNotFound, page, []string{"404", missing, path}, []string{"404"}, []string{"403", denied}},
		{"denied, in a proxy's words", http.StatusForbidden, page, []string{"403", denied, path}, []string{"403", denied, coll}, []string{"404", missing}},
		{"denied, without a word", http.StatusForbidden, "", []string{"403", denied, path}, []string{"403", denied, coll}, []string{"404", missing}},
		{"denied", http.StatusForbidden, said, []string{"403", denied, path, why}, []string{"403", denied, coll, why}, []string{"404", missing}},
		{"a token that is over", http.StatusUnauthorized, said, []string{"401", why}, []string{"401", why}, []string{missing, denied}},
		{"a bad question", http.StatusBadRequest, said, []string{"400", why}, []string{"400", why}, []string{missing, denied}},
		{"no database", http.StatusServiceUnavailable, said, []string{"503", why}, []string{"503", why}, []string{missing, denied}},
		{"an answer that names the token", http.StatusUnauthorized, `{"error": "` + why + ` ` + token + `"}`, []string{"401", why}, []string{"401", why}, nil},
		{"a refusal that names the token", http.StatusForbidden, `{"error": "` + why + ` ` + token + `"}`, []string{"403", why}, []string{"403", why}, nil},
		{"no such thing, and the token", http.StatusNotFound, `{"error": "` + why + ` ` + token + `"}`, []string{"404", missing, path, why}, []string{"404", why}, []string{denied}},
		{"a bad question with the token", http.StatusBadRequest, `{"error": "` + token + ` ` + why + `"}`, []string{"400", why}, []string{"400", why}, []string{missing, denied}},
		{"a conflict with the token", http.StatusConflict, `{"error": "` + token + ` ` + why + `"}`, []string{"409", why}, []string{"409", why}, []string{missing, denied}},
		{"a mistake with the token, twice", http.StatusInternalServerError, `{"error": "` + token + ` ` + why + ` ` + token + `"}`, []string{"500", why}, []string{"500", why}, []string{missing, denied}},
		{"a pause with the token", http.StatusServiceUnavailable, `{"error": "` + token + ` ` + why + `"}`, []string{"503", why}, []string{"503", why}, []string{missing, denied}},
		{"words after the answer", http.StatusOK, `{"path": "` + path + `", "data": {"a": 1}, "documents": []} and more`, nil, nil, []string{missing, denied}},
		{"two answers", http.StatusOK, `{"path": "` + path + `", "data": {}, "documents": []}` + "\n" + `{"path": "` + path + `", "data": {}, "documents": []}`, nil, nil, []string{missing, denied}},
		{"a proxy's answer that names it", http.StatusBadGateway, "<html>Bearer " + token + "</html>", []string{"502"}, []string{"502"}, []string{missing, denied}},
		{"a page that isn't the API's", http.StatusOK, "<html>Hello " + token + "</html>", nil, nil, []string{missing, denied}},
		{"JSON that names the token", http.StatusOK, `{"token": "` + token + `", "data": null, "documents": null}`, nil, nil, []string{missing, denied}},
		{"no fields, or no document", http.StatusOK, `{"path": "` + path + `", "data": null, "documents": [null]}`, nil, nil, []string{missing, denied}},
		{"JSON that isn't the API's", http.StatusOK, `{}`, nil, nil, []string{missing, denied}},
		{"other JSON that isn't the API's", http.StatusOK, `{"status": "ok"}`, nil, nil, []string{missing, denied}},
		{"nothing at all", http.StatusOK, ``, nil, nil, []string{missing, denied}},
		{"null", http.StatusOK, `null`, nil, nil, []string{missing, denied}},
		{"a list of nothing", http.StatusOK, `[]`, nil, nil, []string{missing, denied}},
		{"a text", http.StatusOK, `"` + path + `"`, nil, nil, []string{missing, denied}},
		{"a document without its fields, or a list of it", http.StatusOK, `{"path": "` + path + `", "documents": [{"path": "` + path + `"}]}`, nil, nil, []string{missing, denied}},
		{"fields without a path, or a list of them", http.StatusOK, `{"data": {"a": 1}, "documents": [{"data": {"a": 1}}]}`, nil, nil, []string{missing, denied}},
		{"fields that are none", http.StatusOK, `{"path": "` + path + `", "data": 7, "documents": [{"path": "` + path + `", "data": [1]}]}`, nil, nil, []string{missing, denied}},
		{"documents that are none", http.StatusOK, `{"documents": {"path": "` + path + `", "data": {}}}`, nil, nil, []string{missing, denied}},
		{"a document that breaks off", http.StatusOK, `{"path": "` + path + `", "data": {"a": 1}, "documents": [{"path": "` + path + `", "data": {}}`, nil, nil, []string{missing, denied}},
		{"nothing where it should be", http.StatusNoContent, ``, []string{"204"}, []string{"204"}, []string{missing, denied}},
		{"an error in other words", http.StatusInternalServerError, `{"message": "` + why + `"}`, []string{"500"}, []string{"500"}, []string{missing, denied}},
	} {
		t.Run(c.name, func(t *testing.T) {
			api := newLookDataAPI(t, token)
			api.failsWith(func(w http.ResponseWriter, _ *http.Request, _ int) bool {
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
				return true
			})
			for _, args := range [][]string{{"get", path}, {"get", "-json", path}, {"list", coll}, {"list", coll, "-json"}} {
				want := c.get
				if args[0] == "list" {
					want = c.list
				}
				run := lookData
				if c.name == "missing" || c.name == "a refusal that names the token" || c.name == "null" {
					run = lookDataBoth
				}
				for _, r := range []lookDataRun{
					run(t, api.env(), append([]string{"data"}, args...)...),
					run(t, []string{"FLYERBASE_DATA_URL=" + api.URL}, append([]string{"data", args[0], "-token-file", file}, args[1:]...)...),
				} {
					if r.exit != 1 || r.stdout != "" || r.stderr == "" {
						t.Errorf("the API answers %d %s, so want an error that exits with 1, and nothing on the standard output: %v", c.status, c.body, r)
					}
					for _, w := range want {
						if !strings.Contains(r.stderr, w) {
							t.Errorf("the API answers %d %s, and the command doesn't say %q: %v", c.status, c.body, w, r)
						}
					}
					// A collection without documents is empty, and never missing.
					if args[0] == "list" && strings.Contains(r.stderr, missing) {
						t.Errorf("the API answers %d on a list, and the command says that something %q: %v", c.status, missing, r)
					}
					for _, w := range c.not {
						if strings.Contains(strings.ReplaceAll(r.stderr, api.Listener.Addr().String(), ""), w) {
							t.Errorf("the API answers %d, and the command says %q: %v", c.status, w, r)
						}
					}
					if strings.Contains(r.stdout+r.stderr, token) {
						t.Errorf("the command prints the token: %v", r)
					}
				}
			}
		})
	}
}

// The token comes from a file or the environment, and goes to the API and nowhere else.
func TestLookAtDataToken(t *testing.T) {
	doc := lookDataDoc(lookDataWord("")+"/"+lookDataWord(""), lookDataAnything())
	path := doc["path"].(string)
	coll, _, _ := strings.Cut(path, "/")
	fromFile, fromEnv := lookDataWord("file."), lookDataWord("env.")
	file := filepath.Join(t.TempDir(), lookDataWord("token "))
	if err := os.WriteFile(file, []byte(" "+fromFile+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ask := func(token string, env []string, flags ...[]string) {
		t.Helper()
		for _, under := range []string{"", "/" + lookDataWord(""), "/" + lookDataWord("") + "/" + lookDataWord("")} {
			api := newLookDataAPI(t, token, doc)
			api.set(func() { api.at = under })
			base := api.URL + under + []string{"", "/"}[rand.IntN(2)]
			url, elsewhere := []string{"-url", base}, "FLYERBASE_DATA_URL=http://127.0.0.1:1"
			for i, env := range [][]string{append([]string{"FLYERBASE_DATA_URL=" + base}, env...), append([]string{elsewhere}, env...), env} {
				all := slices.Clone(flags)
				if i > 0 {
					all = append(all, url)
				}
				r := lookData(t, env, lookDataFlags("get", path, all...)...)
				if r.exit != 0 || !reflect.DeepEqual(any(lookDataObject(t, r, r.stdout)), doc["data"]) {
					t.Errorf("want the document: %v", r)
				}
				asJSON := rand.IntN(2) == 0
				r = lookData(t, env, lookDataFlags("list", coll, append(all, lookDataSplit(asJSON)...)...)...)
				lookDataList(t, r, asJSON, []map[string]any{doc})
				if token != "" && strings.Contains(r.stdout+r.stderr, token) {
					t.Errorf("the command prints the token: %v", r)
				}
			}
		}
	}
	inEnv := []string{"FLYERBASE_TOKEN=" + fromEnv}
	ask(fromEnv, inEnv)
	ask(fromFile, nil, []string{"-token-file", file})
	ask(fromFile, inEnv, []string{"-token-file", file})
	// Without a token, the API sees somebody who isn't signed in.
	ask("", nil)
	// The program itself reads the same variables and the same file.
	both := newLookDataAPI(t, fromFile, doc)
	lookDataBoth(t, append(both.env(), inEnv...), "data", "get", path, "-token-file", file)
	both = newLookDataAPI(t, "", doc)
	lookDataBoth(t, both.env(), "data", "list", coll)

	// A token that can't be read isn't the same as none: then the API isn't asked.
	api := newLookDataAPI(t, fromEnv, doc)
	files := []string{file + "-gone"}
	for i, white := range []string{"", "\n", "\t", " \t \r\n\n"} {
		files = append(files, fmt.Sprint(file, "-empty", i))
		if err := os.WriteFile(files[i+1], []byte(white), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"get", path}, {"list", coll}} {
		if r := lookData(t, api.env(), "data", args[0], "-token-file", "", args[1]); r.exit != 1 || r.stdout != "" || r.stderr == "" {
			t.Errorf("-token-file names no file, so want an error: %v", r)
		}
	}
	for _, f := range files {
		for _, args := range [][]string{{"get", path}, {"list", coll}} {
			if r := lookData(t, api.env(), "data", args[0], "-token-file", f, args[1]); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, filepath.Base(f)) {
				t.Errorf("there is no token in its file, so want an error that names the file: %v", r)
			}
		}
	}
	// No flag takes the token itself, where other programs could see it.
	for _, args := range [][]string{{"get", path}, {"list", coll}} {
		for _, flag := range []string{"-token", "-bearer", "-auth", "-jwt", "-t", "-access-token", "-id-token", "-key", "-password"} {
			if r := lookData(t, api.env(), "data", args[0], flag, fromEnv, args[1]); r.exit != 1 || r.stdout != "" || r.stderr == "" {
				t.Errorf("there is no flag %s, so want an error: %v", flag, r)
			}
		}
	}
	if n := api.asked(); n > 0 {
		t.Errorf("no command had a token that it could use, and the API was asked %d times", n)
	}
}

// Without an address, the API is the one on this computer.
func TestLookAtDataHere(t *testing.T) {
	doc := lookDataDoc(lookDataWord("")+"/"+lookDataWord(""), lookDataAnything())
	path := doc["path"].(string)
	coll, _, _ := strings.Cut(path, "/")
	// Another run of these tests may have the port for a moment.
	here, err := net.Listen("tcp", "127.0.0.1:8080")
	for until := time.Now().Add(30 * time.Second); err != nil && time.Now().Before(until); here, err = net.Listen("tcp", "127.0.0.1:8080") {
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Skipf("another program has the port, so this isn't tried here: %v", err)
	}
	api := &lookDataAPI{t: t, token: lookDataWord("tok."), docs: []map[string]any{doc}, cursors: map[string]lookDataCursor{}}
	api.Server = httptest.NewUnstartedServer(api)
	_ = api.Listener.Close()
	api.Listener = here
	api.Start()
	t.Cleanup(api.Close)
	env := []string{"FLYERBASE_TOKEN=" + api.token}
	lookDataList(t, lookDataBoth(t, env, "data", "list", coll), false, []map[string]any{doc})
	if r := lookData(t, env, "data", "get", path); r.exit != 0 || !reflect.DeepEqual(any(lookDataObject(t, r, r.stdout)), doc["data"]) {
		t.Errorf("want the document: %v", r)
	}
}

// What the command doesn't understand it doesn't ask, and there is nothing that it could write.
func TestLookAtDataRefuses(t *testing.T) {
	coll := lookDataWord("")
	doc := lookDataDoc(coll+"/"+lookDataWord(""), map[string]any{"published": true, "title": "a"})
	path := doc["path"].(string)
	api := newLookDataAPI(t, lookDataWord("tok."), doc)
	if r := lookData(t, api.env(), "data", "list", coll, "-where", "published == true", "-order-by", "title", "-limit", "3"); r.exit != 0 {
		t.Fatalf("want a list: %v", r)
	}
	asked := api.asked()
	bad := [][]string{
		{"data"},
		{"data", "get"}, {"data", "list"}, {"data", "get", path, path}, {"data", "list", coll, coll},
		{"data", "list", coll, "-where", "published"}, {"data", "list", coll, "-where", "published =="},
		{"data", "list", coll, "-where", "published = true"}, {"data", "list", coll, "-where", "published == tru"},
		{"data", "list", coll, "-where", "title == a"}, {"data", "list", coll, "-where", "published == true true"},
		{"data", "list", coll, "-where", ""}, {"data", "list", coll, "-order-by", "title sideways"},
		{"data", "list", coll, "-where", "a..b == 1"}, {"data", "list", coll, "-where", "1a == 1"}, {"data", "list", coll, "-where", "`a == 1"},
		{"data", "list", coll, "-where", "title in 5"}, {"data", "list", coll, "-where", `title in "a"`}, {"data", "list", coll, "-where", "title in []"},
		{"data", "list", coll, "-where", "title not-in []"}, {"data", "list", coll, "-where", "title array-contains-any []"}, {"data", "list", coll, "-where", "title not-in 5"},
		{"data", "list", coll, "-where", "a. == 1"}, {"data", "list", coll, "-where", ".a == 1"}, {"data", "list", coll, "-where", "`` == 1"}, {"data", "list", coll, "-where", "`a`b == 1"},
		{"data", "list", coll, "-where", "a.`b == 1"}, {"data", "list", coll, "-where", "a b == 1"}, {"data", "list", coll, "-where", "title==1"}, {"data", "list", coll, "-where", "title ==1"},
		{"data", "list", coll, "-where", "`title`== 1"}, {"data", "list", coll, "-where", "== 1"}, {"data", "list", coll, "-where", "title === 1"}, {"data", "list", coll, "-where", "title IN [1]"},
		{"data", "list", coll, "-where", "title == 'a'"}, {"data", "list", coll, "-where", "title == [1"}, {"data", "list", coll, "-order-by", "a b desc"}, {"data", "list", coll, "-order-by", "desc desc desc"},
		{"data", "list", coll, "-order-by", "a,b"}, {"data", "list", coll, "-order-by", "`a` `b`"}, {"data", "list", coll, "-order-by", "a.`` asc"},
		{"data", "get", path, "-where", "published == true"}, {"data", "get", path, "-order-by", "title"}, {"data", "get", "-limit", "3", path},
		{"data", "list", coll, "-where", "title not-in {}"}, {"data", "list", coll, "-where", `title array-contains-any "a"`},
		{"data", "list", coll, "-where", "published == true", "-where", "title"},
		{"data", "list", coll, "-order-by", ""}, {"data", "list", coll, "-order-by", "a..b"}, {"data", "list", coll, "-order-by", "a. desc"},
		{"data", "list", coll, "-order-by", "`a"}, {"data", "list", coll, "-order-by", "title", "-order-by", "title desc asc"},
		{"data", "list", coll, "-limit", "3x"}, {"data", "list", coll, "-limit", "2.5"}, {"data", "list", coll, "-nope"}, {"data", "get", "-nope", path},
		{"data", "list", coll, "-limit", "0"}, {"data", "list", coll, "-limit", "-3"}, {"data", "list", coll, "-limit", "ten"},
		{"data", "set", path, `{"title": "b"}`}, {"data", "delete", path}, {"data", "update", path, `{"title": "b"}`},
		{"data", "create", coll + "/new", `{"title": "b"}`},
	}
	for _, field := range []string{"a$b", "a/b", "-a", "a[0]", "a@b", "a.1b", "1a", ".a", "a.", "a..b", "a*", "é", "a.-b", "a#", "`a`.`", "`a`b", "a`b`", "/a"} {
		bad = append(bad, []string{"data", "list", coll, "-where", field + " == 1"}, []string{"data", "list", coll, "-order-by", field}, []string{"data", "list", "-order-by", field + " desc", coll})
	}
	for _, order := range []string{"`title`desc", "`title`asc", "title DESC", "title Asc", "title descending", "title, published", "title desc,"} {
		bad = append(bad, []string{"data", "list", coll, "-order-by", order})
	}
	for _, command := range []string{"patch", "put", "rm", "add", "write", "remove", "del", "post", "import", "merge", "GET"} {
		bad = append(bad, []string{"data", command, path}, []string{"data", command, path, `{"title": "b"}`})
	}
	for i, args := range bad {
		run := lookData
		if i%40 == 0 {
			run = lookDataBoth
		}
		if r := run(t, api.env(), args...); r.exit != 1 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error that exits with 1, and nothing on the standard output: %v", r)
		}
		if n := api.asked(); n != asked {
			t.Errorf("flyerbase %q makes no sense, and still asked the API", args)
			asked = n
		}
	}
	// These the API refuses: a collection isn't a document, nor the other way round.
	for _, args := range [][]string{{"data", "get", coll}, {"data", "list", path}} {
		if r := lookData(t, api.env(), args...); r.exit != 1 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error that exits with 1, and nothing on the standard output: %v", r)
		}
	}
	// Nobody is there to answer, or whoever is there hangs up.
	api.failsWith(func(http.ResponseWriter, *http.Request, int) bool {
		panic(http.ErrAbortHandler)
	})
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(api.token), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, there := range []bool{true, false} {
		if !there {
			api.Close()
		}
		for _, args := range [][]string{{"get", path}, {"list", coll}, {"list", coll, "-json"}} {
			run := lookData
			if !there && args[0] == "get" {
				run = lookDataBoth
			}
			for _, r := range []lookDataRun{run(t, api.env(), append([]string{"data"}, args...)...),
				lookData(t, nil, append([]string{"data", args[0], "-url", api.URL, "-token-file", file}, args[1:]...)...)} {
				if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, api.Listener.Addr().String()) || strings.Contains(r.stderr, api.token) {
					t.Errorf("the API isn't there, so want an error with its address and without the token: %v", r)
				}
			}
		}
	}
}

// What a person sees: a document, a list, and the two ways not to get one.
func TestLookAtDataDemo(t *testing.T) {
	post := func(id, title string, published bool) map[string]any {
		return lookDataDoc("posts/"+id, map[string]any{"title": title, "published": published})
	}
	api := newLookDataAPI(t, "demo-token", post("p1", "Jazz night", true), post("p2", "Draft", false), post("p3", "Book fair", true))
	api.failsWith(func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if strings.HasSuffix(r.URL.Path, "/p2") {
			lookDataFail(w, http.StatusForbidden, "permission denied")
			return true
		}
		return false
	})
	var wrong []string
	show := func(line string, exit int, words []string, args ...string) {
		r := lookDataBoth(t, api.env(), args...)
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
