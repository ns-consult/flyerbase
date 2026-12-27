package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/ns-consult/flyerbase/internal/query"
)

// watchDataAPI stands in for the realtime gateway at the Data API's address: it keeps documents,
// and sends each listener a snapshot and then the changes, as docs/realtime.md has them.
type watchDataAPI struct {
	*httptest.Server
	t *testing.T

	mu      sync.Mutex
	token   string
	at      string
	seq     uint64
	shard   string                    // what the ids begin with, if there are shards
	skew    uint64                    // how far the ids are from the positions
	cut     bool                      // hang up after the first of some changes
	docs    map[string]map[string]any // path, data, version and more, as the API gives them
	changed map[string]uint64         // when a path last changed, deletes too
	streams map[*watchDataStream]bool
	asked   []watchDataAsked
	// fails answers instead, if it is set and says so.
	fails func(w http.ResponseWriter, r *http.Request) bool
}

type watchDataAsked struct {
	at                    time.Time
	resume, token, target string
}

type watchDataStream struct {
	w    http.ResponseWriter
	doc  string
	q    *query.Query
	view []map[string]any
	over chan struct{}
}

func newWatchDataAPI(t *testing.T) *watchDataAPI {
	t.Helper()
	a := &watchDataAPI{t: t, token: lookDataWord("tok."), seq: 1<<53 + uint64(rand.IntN(1e6)), skew: 1 + uint64(rand.IntN(1e6)), docs: map[string]map[string]any{}, changed: map[string]uint64{}, streams: map[*watchDataStream]bool{}}
	if rand.IntN(2) == 0 {
		a.shard = fmt.Sprintf("%d.", rand.IntN(100))
	}
	a.Server = httptest.NewServer(a)
	t.Cleanup(func() {
		a.drop()
		a.CloseClientConnections() // a command that should have ended may still listen
		a.Close()
	})
	return a
}

func (a *watchDataAPI) env() []string {
	return []string{"FLYERBASE_DATA_URL=" + a.URL + a.at, "FLYERBASE_TOKEN=" + a.token}
}

func (a *watchDataAPI) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *watchDataAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	q := r.URL.Query()
	resume := r.Header.Get("Last-Event-ID")
	if resume == "" {
		resume = q.Get("resumeAfter")
	}
	token, signedIn := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if signedIn != (a.token != "") || !signedIn && len(r.Header["Authorization"]) > 0 {
		a.t.Errorf("the request has the Authorization %q", r.Header["Authorization"])
	}
	a.asked = append(a.asked, watchDataAsked{at: time.Now(), resume: resume, token: token, target: q.Get("doc") + q.Get("query")})
	if r.Method != http.MethodGet || r.URL.Path != a.at+"/v1/listen" {
		a.t.Errorf("the command asked for %s %s, want GET %s/v1/listen", r.Method, r.URL, a.at)
	}
	if fails := a.fails; fails != nil {
		a.mu.Unlock()
		if fails(w, r) {
			return
		}
		a.mu.Lock()
	}
	if token != a.token {
		a.mu.Unlock()
		lookDataFail(w, http.StatusUnauthorized, "invalid token")
		return
	}
	s := &watchDataStream{w: w, doc: q.Get("doc"), over: make(chan struct{})}
	if s.doc == "" {
		dec := json.NewDecoder(strings.NewReader(q.Get("query")))
		dec.DisallowUnknownFields()
		var asked query.Query
		err := dec.Decode(&asked)
		if err == nil {
			asked, err = asked.Normalize()
		}
		if err != nil {
			a.mu.Unlock()
			a.t.Errorf("the query %s makes no sense: %v", q.Get("query"), err)
			lookDataFail(w, http.StatusBadRequest, "bad request: "+err.Error())
			return
		}
		s.q = &asked
	}
	s.view = a.look(s)
	w.Header().Set("Content-Type", []string{"text/event-stream", "text/event-stream; charset=utf-8", "text/event-stream;charset=UTF-8"}[rand.IntN(3)])
	w.WriteHeader(http.StatusOK)
	after, err := strconv.ParseUint(strings.TrimPrefix(resume, a.shard), 10, 64)
	after -= a.skew
	fresh := err != nil
	for path, at := range a.changed {
		fresh = fresh || at > after && s.follows(path)
	}
	if fresh {
		out := map[string]any{"documents": s.view, "readAt": a.seq}
		if s.q != nil && len(s.view) == s.q.Limit {
			out["nextCursor"] = "more"
		}
		s.send("snapshot", a.id(a.seq), out)
	} else {
		s.send("sync", a.id(a.seq), map[string]any{"position": a.seq})
	}
	a.streams[s] = true
	a.mu.Unlock()
	select {
	case <-s.over:
	case <-r.Context().Done():
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.streams, s)
}

func (a *watchDataAPI) id(seq uint64) string { return a.shard + fmt.Sprint(seq+a.skew) }

func (s *watchDataStream) follows(path string) bool {
	return path == s.doc || s.q != nil && s.q.Scope(path)
}

// send writes an event, now and then in another of the forms that server-sent events can have.
func (s *watchDataStream) send(kind, id string, v any) {
	b, _ := json.Marshal(v)
	switch rand.IntN(3) {
	case 0:
		_, _ = fmt.Fprintf(s.w, ": a comment\r\nevent:%s\r\nid:%s\r\ndata:%s\r\n\r\n", kind, id, b)
	case 1:
		at := bytes.IndexByte(b, ':') + 1 // JSON can have a line break there
		_, _ = fmt.Fprintf(s.w, "id: %s\nevent: %s\nretry: 10\ndata: %s\ndata: %s\n\n", id, kind, b[:at], b[at:])
	default:
		_, _ = fmt.Fprintf(s.w, "id: %s\nevent: %s\ndata: %s\n\n", id, kind, b)
	}
	s.w.(http.Flusher).Flush()
}

// look is what a listener sees now.
func (a *watchDataAPI) look(s *watchDataStream) []map[string]any {
	view := []map[string]any{}
	if s.q == nil {
		if d := a.docs[s.doc]; d != nil {
			view = append(view, d)
		}
		return view
	}
	var found []query.Document
	for path, d := range a.docs {
		if doc := (query.Document{Path: path, Data: d["data"].(map[string]any)}); s.q.Scope(path) && query.Match(*s.q, doc) {
			found = append(found, doc)
		}
	}
	slices.SortFunc(found, func(x, y query.Document) int {
		c, _ := query.Compare(*s.q, x, y)
		return c
	})
	for _, d := range found[:min(len(found), s.q.Limit)] {
		view = append(view, a.docs[d.Path])
	}
	return view
}

// write changes some documents at once, where nil deletes one, and tells the listeners.
func (a *watchDataAPI) write(docs map[string]map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.seq
	for _, path := range slices.Sorted(maps.Keys(docs)) {
		a.seq += uint64(1 + rand.IntN(9))
		a.changed[path] = a.seq
		if delete(a.docs, path); docs[path] != nil {
			a.docs[path] = map[string]any{"path": path, "data": docs[path], "version": a.seq, "createTime": "2026-01-02T03:04:05Z", "updateTime": "2026-12-02T03:04:05Z"}
		}
	}
	for s := range a.streams {
		view := a.look(s)
		var changes []map[string]any
		in := func(view []map[string]any, path any) map[string]any {
			for _, d := range view {
				if d["path"] == path {
					return d
				}
			}
			return nil
		}
		for _, d := range s.view {
			if in(view, d["path"]) == nil {
				changes = append(changes, map[string]any{"type": "removed", "path": d["path"], "version": a.seq, "eventId": "e", "newIndex": -1})
			}
		}
		for i, d := range view {
			was := in(s.view, d["path"])
			if was != nil && was["version"] == d["version"] {
				continue
			}
			c := maps.Clone(d)
			c["type"], c["eventId"], c["newIndex"] = "added", "e", i
			if was != nil {
				c["type"] = "modified"
			}
			changes = append(changes, c)
		}
		s.view = view
		for i, c := range changes {
			id := a.seq
			if i < len(changes)-1 {
				c["more"], id = true, before
			}
			s.send("change", a.id(id), c)
			if a.cut {
				close(s.over)
				delete(a.streams, s)
				break
			}
		}
		if len(changes) == 0 && rand.IntN(2) == 0 {
			s.send("sync", a.id(a.seq), map[string]any{"position": a.seq})
		}
	}
}

func (a *watchDataAPI) put(path string, data map[string]any) {
	a.write(map[string]map[string]any{path: data})
}

// last sends each listener one more event, and hangs up.
func (a *watchDataAPI) last(kind string, v any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for s := range a.streams {
		s.send(kind, a.id(a.seq), v)
		close(s.over)
		delete(a.streams, s)
	}
}

// drop hangs up on each listener without a word.
func (a *watchDataAPI) drop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for s := range a.streams {
		close(s.over)
		delete(a.streams, s)
	}
}

func (a *watchDataAPI) all() []watchDataAsked {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

// watchDataOut is an output that is read while the command still writes.
type watchDataOut struct {
	mu     sync.Mutex
	b      bytes.Buffer
	closed bool
}

func (o *watchDataOut) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0, os.ErrClosed
	}
	return o.b.Write(p)
}

func (o *watchDataOut) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

// watchDataRun is a command that is under way.
type watchDataRun struct {
	t           *testing.T
	api         *watchDataAPI
	args        []string
	out, errOut watchDataOut
	done        chan struct{}
	err         error
	read        int  // lines that a test has looked at
	over        bool // a test has seen it end
}

func (r *watchDataRun) String() string {
	return fmt.Sprintf("flyerbase %q has printed\n%s%s", r.args, r.out.String(), r.errOut.String())
}

// watchData starts flyerbase data watch in this process. A test that is through with it ends it.
// Without env, which a test that runs beside others can't set, it gets its address and its token
// from flags.
func watchData(t *testing.T, api *watchDataAPI, env []string, args ...string) *watchDataRun {
	t.Helper()
	if args[0] != "data" { // which lookDataFlags has put there
		args = append([]string{"data"}, args...)
	}
	r := &watchDataRun{t: t, api: api, args: args, done: make(chan struct{})}
	if env == nil {
		r.args = append(r.args, "-url", api.URL+api.at)
		if !slices.Contains(args, "-token-file") {
			r.args = append(r.args, "-token-file", watchDataTokenFile(t, api.token))
		}
		r.start()
		return r
	}
	was := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "FLYERBASE_") {
			was[k] = v
			_ = os.Unsetenv(k)
		}
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
	}
	t.Cleanup(func() {
		for _, kv := range env {
			k, _, _ := strings.Cut(kv, "=")
			_ = os.Unsetenv(k)
		}
		for k, v := range was {
			_ = os.Setenv(k, v)
		}
	})
	r.start()
	return r
}

func (r *watchDataRun) start() {
	go func() {
		defer close(r.done)
		r.err = dataCmd(r.args[1:], &r.out, &r.errOut)
	}()
	r.t.Cleanup(r.end)
}

func watchDataTokenFile(t *testing.T, token string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), lookDataWord("token "))
	if err := os.WriteFile(file, []byte(" "+token+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// end makes the gateway refuse the command for good, and waits until it is through.
func (r *watchDataRun) end() {
	r.t.Helper()
	if r.over {
		return
	}
	r.api.set(func() {
		r.api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
			lookDataFail(w, http.StatusForbidden, "that was all")
			return true
		}
	})
	r.api.last("error", map[string]any{"error": "that was all", "status": http.StatusForbidden})
	r.fails("that was all")
}

// fails waits for the end of the command, with an error that says all this.
func (r *watchDataRun) fails(says ...string) {
	r.t.Helper()
	select {
	case <-r.done:
	case <-time.After(20 * time.Second):
		r.t.Fatalf("the command goes on, and should have ended with %q: %v", says, r)
	}
	r.over = true
	if r.err == nil {
		r.t.Fatalf("the command ends without an error, want one with %q: %v", says, r)
	}
	for _, s := range says {
		if !strings.Contains(r.err.Error(), s) {
			r.t.Errorf("the command ends with %q, want %q in it", r.err, s)
		}
	}
	if token := r.api.token; token != "" && strings.Contains(r.err.Error()+r.out.String()+r.errOut.String(), token) {
		r.t.Errorf("the command prints the token, with %q: %v", r.err, r)
	}
}

// watchDataLine is what one line says.
type watchDataLine struct {
	kind, path    string
	data, version any // the version only with -json
}

func watchDataLines(kind string, docs ...map[string]any) []watchDataLine {
	var out []watchDataLine
	for _, d := range docs {
		version, _ := d["version"].(uint64)
		l := watchDataLine{kind, d["path"].(string), d["data"], version}
		if kind == "removed" {
			l.data, l.version = nil, nil
		}
		out = append(out, l)
	}
	return out
}

// next waits for that many more lines.
func (r *watchDataRun) next(n int) []watchDataLine {
	r.t.Helper()
	var lines []string
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		if s := r.out.String(); strings.HasSuffix(s, "\n") {
			lines = strings.Split(strings.TrimSuffix(s, "\n"), "\n")
		}
		if len(lines) >= r.read+n {
			break
		}
		ended := false
		select {
		case <-r.done:
			ended = true
		default:
		}
		if ended || time.Now().After(until) {
			r.t.Fatalf("want %d lines after the first %d (it has ended: %v, %v): %.3000v", n, r.read, ended, r.err, r)
		}
	}
	var out []watchDataLine
	for _, line := range lines[r.read : r.read+n] {
		var l watchDataLine
		if r.json() {
			var v map[string]any
			if err := json.Unmarshal([]byte(line), &v); err != nil {
				r.t.Fatalf("the line %.500q isn't a JSON object: %v", line, err)
			}
			l.kind, _ = v["type"].(string)
			l.path, _ = v["path"].(string)
			l.data = v["data"]
			if data, there := v["data"]; l.kind == "removed" && there {
				r.t.Errorf("a document that is removed has no data, and not %v", data)
			}
			if l.kind != "removed" {
				var exact struct{ Version uint64 }
				if err := json.Unmarshal([]byte(line), &exact); err != nil {
					r.t.Fatalf("the version in %.500q: %v", line, err)
				}
				l.version = exact.Version
			}
		} else {
			parts := strings.SplitN(line, "\t", 3)
			l.kind = parts[0]
			if len(parts) > 1 {
				l.path = parts[1]
			}
			if len(parts) > 2 {
				var data map[string]any
				if err := json.Unmarshal([]byte(parts[2]), &data); err != nil {
					r.t.Fatalf("the fields in the line %.500q aren't a JSON object: %v", line, err)
				}
				l.data = data
			}
		}
		out = append(out, l)
	}
	r.read += n
	return out
}

// wants is what these lines say in the form that they have.
func (r *watchDataRun) wants(lines []watchDataLine) []watchDataLine {
	if !r.json() {
		for i := range lines {
			lines[i].version = nil
		}
	}
	return lines
}

func (r *watchDataRun) json() bool {
	return slices.ContainsFunc(r.args, func(s string) bool { return strings.HasPrefix(strings.TrimLeft(s, "-"), "json") })
}

// prints waits for these lines and wants them in this order.
func (r *watchDataRun) prints(want ...watchDataLine) {
	r.t.Helper()
	want = r.wants(want)
	if got := r.next(len(want)); !reflect.DeepEqual(got, want) {
		r.t.Fatalf("the next lines are\n%.2000v, want\n%.2000v", got, want)
	}
}

// printsSome is prints, in any order.
func (r *watchDataRun) printsSome(want ...watchDataLine) {
	r.t.Helper()
	by := func(a, b watchDataLine) int { return strings.Compare(a.path+a.kind, b.path+b.kind) }
	want = r.wants(want)
	got := slices.SortedFunc(slices.Values(r.next(len(want))), by)
	if slices.SortFunc(want, by); !reflect.DeepEqual(got, want) {
		r.t.Fatalf("the next lines are, in some order\n%.2000v, want\n%.2000v", got, want)
	}
}

// quiet wants no line but those that a test has seen, and nothing on the error output. A write
// that has to show comes first, so that nothing is still on its way.
func (r *watchDataRun) quiet() {
	r.t.Helper()
	if n := strings.Count(r.out.String(), "\n"); n != r.read || r.errOut.String() != "" {
		r.t.Fatalf("want the %d lines from before, and no more: %.3000v", r.read, r)
	}
}

func (a *watchDataAPI) doc(path string) map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.docs[path]
}

// waits until the command listens again, for the nth time in all.
func (a *watchDataAPI) waits(r *watchDataRun, n int) {
	a.t.Helper()
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
		a.mu.Lock()
		there, asked := len(a.streams), len(a.asked)
		a.mu.Unlock()
		if there > 0 && asked >= n {
			return
		}
		ended := false
		select {
		case <-r.done:
			ended = true
		default:
		}
		if ended || time.Now().After(until) {
			a.t.Fatalf("the command has asked %d times, want it to listen for the %d. time: %v", asked, n, r)
		}
	}
}

// A collection: what is there, in order, and then each change.
func TestWatchDataCollection(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		api := newWatchDataAPI(t)
		coll := lookDataWord("")
		if asJSON {
			coll = lookDataWord("") + "/" + lookDataWord("a b") + "/" + lookDataWord("")
		}
		var paths []string
		for i := range 4 + rand.IntN(4) {
			paths = append(paths, fmt.Sprintf("%s/%d%s", coll, i, lookDataWord("ü ")))
			api.put(paths[i], lookDataAnything())
		}
		api.put(coll+"x/"+lookDataWord(""), lookDataAnything())
		r := watchData(t, api, api.env(), lookDataFlags("watch", coll, lookDataSplit(asJSON)...)...)
		var there []map[string]any
		for _, p := range paths {
			there = append(there, api.doc(p))
		}
		r.prints(watchDataLines("added", there...)...)
		for range 3 {
			// One is changed, one is new, one goes away, and others are none of its business.
			p := paths[rand.IntN(len(paths))]
			api.put(p, lookDataAnything())
			r.prints(watchDataLines("changed", api.doc(p))...)
			api.put(coll+"x/"+lookDataWord(""), lookDataAnything())
			fresh := coll + "/" + lookDataWord("new")
			api.put(fresh, map[string]any{})
			r.prints(watchDataLines("added", api.doc(fresh))...)
			gone := api.doc(fresh)
			api.put(fresh, nil)
			r.prints(watchDataLines("removed", gone)...)
			api.put(fresh, lookDataAnything())
			r.prints(watchDataLines("added", api.doc(fresh))...)
		}
		// Some at once.
		gone := api.doc(paths[0])
		api.write(map[string]map[string]any{paths[0]: nil, paths[1]: lookDataAnything(), paths[2]: lookDataAnything()})
		r.printsSome(append(watchDataLines("removed", gone), watchDataLines("changed", api.doc(paths[1]), api.doc(paths[2]))...)...)
		// The same once more is a new version.
		api.put(paths[1], api.doc(paths[1])["data"].(map[string]any))
		r.prints(watchDataLines("changed", api.doc(paths[1]))...)
		// A document can be long.
		api.put(paths[3], map[string]any{"long": strings.Repeat(lookDataText(), 40000)})
		r.prints(watchDataLines("changed", api.doc(paths[3]))...)
		r.quiet()
		if n := len(api.all()); n != 1 {
			t.Errorf("the command asked %d times, and nobody hung up", n)
		}
		r.end()
	}
}

// The filters, the order and the limit are those of list, and what no longer fits is removed.
func TestWatchDataFilters(t *testing.T) {
	api := newWatchDataAPI(t)
	coll, open, price := lookDataWord(""), lookDataWord("o "), lookDataWord("p")
	doc := func(i int, isOpen bool, p float64) string {
		path := fmt.Sprintf("%s/%d", coll, i)
		api.put(path, map[string]any{open: isOpen, price: p})
		return path
	}
	var paths []string
	for i := range 6 {
		paths = append(paths, doc(i, i != 1, float64(10*i)))
	}
	r := watchData(t, api, api.env(), "watch", "-where", "`"+open+"` == true", "-order-by", price+" desc", coll, "-limit", "3", "-where", price+" < 50")
	r.prints(watchDataLines("added", api.doc(paths[4]), api.doc(paths[3]), api.doc(paths[2]))...)
	// It is closed, and the next one takes its place.
	was := api.doc(paths[3])
	doc(3, false, 30)
	r.printsSome(append(watchDataLines("removed", was), watchDataLines("added", api.doc(paths[0]))...)...)
	// One that comes in pushes the last one out.
	was = api.doc(paths[0])
	doc(1, true, 25)
	r.printsSome(append(watchDataLines("removed", was), watchDataLines("added", api.doc(paths[1]))...)...)
	doc(4, true, 1)
	r.prints(watchDataLines("changed", api.doc(paths[4]))...)
	r.quiet()
	r.end()
	for _, a := range api.all() {
		var q map[string]any
		if err := json.Unmarshal([]byte(a.target), &q); err != nil || q["limit"] != 3.0 {
			t.Errorf("want a query with the limit 3, not %s", a.target)
		}
	}
}

// One document, that is there or not yet.
func TestWatchDataDocument(t *testing.T) {
	for _, there := range []bool{true, false} {
		api := newWatchDataAPI(t)
		path := lookDataWord("") + "/" + lookDataWord("a b&c=%2F")
		if there {
			api.put(path, lookDataAnything())
		} else {
			api.token = "" // some data is for everybody
		}
		r := watchData(t, api, api.env(), lookDataFlags("watch", path, lookDataSplit(there)...)...)
		api.waits(r, 1)
		first := 1
		if !there {
			// That nothing is there is an answer too: from here on, it connects again.
			first = 2
			time.Sleep(50 * time.Millisecond)
			api.drop()
			api.waits(r, first)
			api.put(path, lookDataAnything())
		}
		r.prints(watchDataLines("added", api.doc(path))...)
		api.put(path, lookDataAnything())
		r.prints(watchDataLines("changed", api.doc(path))...)
		was := api.doc(path)
		api.put(path+"x", lookDataAnything())
		api.put(path, nil)
		r.prints(watchDataLines("removed", was)...)
		r.quiet()
		if asked := api.all(); len(asked) != first || asked[first-1].target != path {
			t.Errorf("want %d listeners on %s, not %v", first, path, asked)
		}
		// It comes and goes while the connection is gone.
		for range 2 {
			api.drop()
			api.put(path, lookDataAnything())
			r.prints(watchDataLines("added", api.doc(path))...)
			was, asked := api.doc(path), len(api.all())
			api.drop()
			api.put(path, nil)
			r.prints(watchDataLines("removed", was)...)
			api.waits(r, asked+1)
		}
		r.quiet()
		r.end()
	}
}

// When the connection drops, the command connects again and shows only what is new.
func TestWatchDataConnectsAgain(t *testing.T) {
	t.Parallel()
	api := newWatchDataAPI(t)
	api.shard = "12.0." // a database in parts has ids like this one
	coll := lookDataWord("")
	var paths []string
	for i := range 7 {
		paths = append(paths, fmt.Sprintf("%s/%d%s", coll, i, lookDataWord("")))
		api.put(paths[i], lookDataAnything())
	}
	r := watchData(t, api, nil, "watch", coll)
	r.next(7)
	asked := 1
	for i, how := range []func(){api.drop, func() { api.last("expired", map[string]any{"resumeAfter": "1"}) }, func() { api.last("reset", map[string]any{"reason": "it can't keep up"}) }, func() { api.last("error", map[string]any{"error": "for a moment"}) }, func() {
		api.last("error", map[string]any{"error": "for a moment", "status": []int{http.StatusInternalServerError, http.StatusServiceUnavailable}[rand.IntN(2)]})
	}} {
		// Nothing has happened meanwhile.
		goesOn := func() {
			t.Helper()
			want := api.id(api.seq) // only this test changes it
			if i == 2 {
				want = ""
			}
			how()
			asked++
			for until := time.Now().Add(20 * time.Second); len(api.all()) < asked && time.Now().Before(until); {
				time.Sleep(time.Millisecond)
			}
			if all := api.all(); len(all) < asked || all[asked-1].resume != want {
				t.Fatalf("after the end number %d, want the command to go on from the last event's id, %q: %+v", i, want, all[len(all)-1])
			}
		}
		goesOn()
		api.waits(r, asked)
		// A document that is written as it was has another version, and that is a change.
		api.put(paths[i], []map[string]any{lookDataAnything(), api.doc(paths[i])["data"].(map[string]any)}[i%2])
		r.prints(watchDataLines("changed", api.doc(paths[i]))...)

		// Something has, more than once, while nobody listened.
		busy := make(chan struct{})
		api.set(func() {
			api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
				select {
				case <-busy:
					return false
				default:
				}
				if i%2 == 0 {
					panic(http.ErrAbortHandler)
				}
				lookDataFail(w, []int{http.StatusServiceUnavailable, http.StatusBadGateway}[i/2%2], "not now")
				return true
			}
		})
		goesOn()
		was := []map[string]any{api.doc(paths[5]), api.doc(paths[6]), api.doc(paths[(i+1)%5])}
		api.put(paths[(i+1)%5], lookDataAnything())
		api.put(paths[(i+1)%5], []map[string]any{was[2]["data"].(map[string]any), lookDataAnything()}[i%2])
		api.put(paths[5], nil)
		api.put(paths[6], nil)
		fresh, passing := coll+"/"+lookDataWord("new"), coll+"/"+lookDataWord("passing")
		api.put(fresh, lookDataAnything())
		api.put(passing, lookDataAnything())
		api.put(passing, nil)
		for before, until := len(api.all()), time.Now().Add(20*time.Second); len(api.all()) < before+1 && time.Now().Before(until); {
			time.Sleep(time.Millisecond)
		}
		close(busy)
		r.printsSome(slices.Concat(watchDataLines("removed", was[:2]...), watchDataLines("changed", api.doc(paths[(i+1)%5])), watchDataLines("added", api.doc(fresh)))...)
		api.waits(r, 1)
		asked = len(api.all())
		for _, back := range paths[5:] {
			api.put(back, lookDataAnything())
			r.prints(watchDataLines("added", api.doc(back))...)
		}
		r.quiet()
	}
	// It drops in the middle of what one write did.
	gone := api.doc(paths[0])
	api.set(func() { api.cut = true })
	api.write(map[string]map[string]any{paths[0]: nil, paths[1]: lookDataAnything(), paths[2]: lookDataAnything()})
	api.set(func() { api.cut = false })
	r.printsSome(append(watchDataLines("removed", gone), watchDataLines("changed", api.doc(paths[1]), api.doc(paths[2]))...)...)
	r.quiet()
	r.end()
}

// However the gateway fails once the documents were there, the command tries again and again, with
// longer waits each time.
func TestWatchDataWaits(t *testing.T) {
	t.Parallel()
	stream := func(w http.ResponseWriter, events string) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, events)
	}
	elsewhere := newWatchDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	half := "id: 99999999\nevent: change\ndata: {\"type\":\"modified\",\"path\":\"" + path + "\",\"data\":{\"half\":1},\"version\":99999999,\"eventId\":\"e\",\"newIndex\":0}"
	for name, fails := range map[string]func(w http.ResponseWriter, api *watchDataAPI){
		"it isn't there": func(w http.ResponseWriter, api *watchDataAPI) {
			if len(api.all())%2 == 0 {
				panic(http.ErrAbortHandler)
			}
			lookDataFail(w, http.StatusServiceUnavailable, "not now")
		},
		"it shows a web page": func(w http.ResponseWriter, _ *watchDataAPI) { _, _ = fmt.Fprint(w, "<html>We are back soon</html>") },
		"it points elsewhere": func(w http.ResponseWriter, _ *watchDataAPI) {
			w.Header().Set("Location", elsewhere.URL+"/v1/listen")
			w.WriteHeader(http.StatusFound)
		},
		"it says that all is well and hangs up": func(w http.ResponseWriter, api *watchDataAPI) { // somebody writes elsewhere all the time
			var id string
			api.set(func() { api.seq++; id = api.id(api.seq) })
			stream(w, "id: "+id+"\nevent: sync\ndata: {}\n\n")
		},
		// An event ends with an empty line. Without one it is no event, whatever is there of it.
		"it breaks off in an event": func(w http.ResponseWriter, api *watchDataAPI) {
			stream(w, []string{half + "\n", half, half[:len(half)-9]}[len(api.all())%3])
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api := newWatchDataAPI(t)
			api.put(path, lookDataAnything())
			r := watchData(t, api, nil, "watch", path)
			r.next(1)
			api.set(func() {
				api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
					fails(w, api)
					return true
				}
			})
			last := time.Now()
			api.drop()
			time.Sleep(3 * time.Second)
			asked := api.all()[1:]
			if len(asked) < 1 || len(asked) > 10 {
				t.Fatalf("in three seconds, the command has tried %d times, want 1 to 10", len(asked))
			}
			var waits []time.Duration
			for _, a := range asked {
				if a.resume == "99999999" {
					t.Error("the command goes on from the id of an event that never came whole")
				}
				waits, last = append(waits, a.at.Sub(last)), a.at
			}
			if len(waits) > 2 && 2*slices.Max(waits) < 3*slices.Min(waits) {
				t.Errorf("the command waits %v, want longer waits each time", waits)
			}
			r.quiet()
			api.set(func() { api.fails = nil })
			api.put(path, lookDataAnything())
			r.prints(watchDataLines("changed", api.doc(path))...)
			r.quiet()
			if n := len(elsewhere.all()); n > 0 {
				t.Errorf("the command took its token elsewhere %d times", n)
			}
		})
	}
}

// What doesn't work from the start is an error at once.
func TestWatchDataRefusedAtTheStart(t *testing.T) {
	why := lookDataWord("because ")
	coll := lookDataWord("")
	for _, target := range []string{coll, coll + "/" + lookDataWord("")} {
		for _, c := range []struct {
			status int
			body   string
			says   []string
		}{
			{http.StatusForbidden, `{"error": "` + why + ` TOKEN"}`, []string{"403", "may not read " + target, why}},
			{http.StatusForbidden, `<html>TOKEN</html>`, []string{"403", "may not read " + target}},
			{http.StatusUnauthorized, `{"error": "` + why + `"}`, []string{"401", why}},
			{http.StatusNotFound, `{"error": "` + why + `"}`, []string{"404", why}},
			{http.StatusBadRequest, `{"error": "TOKEN ` + why + ` TOKEN"}`, []string{"400", why}},
			{http.StatusServiceUnavailable, `{"error": "` + why + `"}`, []string{"503", why}},
			{http.StatusBadGateway, ``, []string{"502"}},
			{http.StatusTemporaryRedirect, ``, []string{"307"}},
			{http.StatusOK, `<html>Hello TOKEN</html>`, nil},
			{http.StatusOK, `{"documents": []}`, nil},
			{http.StatusOK, `event: sync`, []string{"127.0.0.1"}},
			{http.StatusOK, "event: snapshot\ndata: {\"documents\": [{\"path\n\n", nil},
			{http.StatusOK, "event: error\ndata: {\"error\": \"" + why + " TOKEN\", \"status\": 503}\n\n", []string{why}},
			{http.StatusOK, "event: error\ndata: {\"error\": \"" + why + "\", \"status\": 403}\n\n", []string{why}},
			{0, ``, []string{"127.0.0.1"}},
		} {
			api, elsewhere := newWatchDataAPI(t), newWatchDataAPI(t)
			api.set(func() {
				api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
					if c.status == 0 {
						panic(http.ErrAbortHandler)
					}
					if c.status == http.StatusTemporaryRedirect {
						w.Header().Set("Location", elsewhere.URL+"/v1/listen")
					}
					if strings.HasPrefix(c.body, "event") {
						w.Header().Set("Content-Type", "text/event-stream")
					}
					w.WriteHeader(c.status)
					_, _ = w.Write([]byte(strings.ReplaceAll(c.body, "TOKEN", api.token)))
					return true
				}
			})
			r := watchData(t, api, api.env(), "watch", target)
			r.fails(c.says...)
			if strings.Contains(r.err.Error(), "run out") {
				t.Errorf("no token has run out yet: %v", r.err)
			}
			if n := len(api.all()); n != 1 || r.out.String() != "" || len(elsewhere.all()) > 0 {
				t.Errorf("the API answers %d, and the command asks %d times, and elsewhere %d times: %v", c.status, n, len(elsewhere.all()), r)
			}
		}
	}
	api := newWatchDataAPI(t)
	api.Close()
	watchData(t, api, api.env(), "watch", coll).fails(api.Listener.Addr().String())
}

// Later, too, a refusal is the end, whether it comes on the stream or when connecting again.
func TestWatchDataRefusedLater(t *testing.T) {
	t.Parallel()
	coll, why := lookDataWord(""), lookDataWord("because ")
	for i := range 8 {
		api := newWatchDataAPI(t)
		api.put(coll+"/"+lookDataWord(""), lookDataAnything())
		r := watchData(t, api, nil, "watch", coll)
		r.next(1)
		status := []int{http.StatusForbidden, http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity}[i/2]
		if i%2 == 0 {
			api.last("error", map[string]any{"error": why + " " + api.token, "status": status})
		} else {
			api.set(func() {
				api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
					lookDataFail(w, status, why+" "+api.token)
					return true
				}
			})
			api.drop()
		}
		r.fails(why)
		if n := len(api.all()); n > 2 {
			t.Errorf("the API refused with %d, and the command asked %d times", status, n)
		}
	}
}

// The token in a file is read again when the old one runs out.
func TestWatchDataToken(t *testing.T) {
	coll := lookDataWord("")
	file := watchDataTokenFile(t, "")
	write := func(token string) {
		if err := os.WriteFile(file, []byte(" "+token+"\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	api := newWatchDataAPI(t)
	api.at = "/" + lookDataWord("")
	path := coll + "/" + lookDataWord("")
	api.put(path, lookDataAnything())
	write(api.token)
	r := watchData(t, api, []string{"FLYERBASE_TOKEN=" + lookDataWord("wrong."), "FLYERBASE_DATA_URL=http://127.0.0.1:1"}, "watch", coll, "-url", api.URL+api.at+"/", "-token-file", file)
	r.next(1)
	for i := range 4 {
		old, asked := api.token, len(api.all())
		fresh := lookDataWord("fresh.")
		write(fresh)
		api.set(func() { api.token = fresh })
		if i%2 == 0 {
			api.last("expired", map[string]any{"resumeAfter": "1"})
		} else {
			api.drop()
		}
		api.put(path, lookDataAnything())
		r.prints(watchDataLines("changed", api.doc(path))...)
		if next := api.all()[asked:]; len(next) != 1 || next[0].token != fresh || next[0].resume == "" {
			t.Errorf("the token was %s and is %s, and the command goes on with %+v", old, fresh, next)
		}
		if strings.Contains(r.out.String()+r.errOut.String(), old) {
			t.Errorf("the command prints a token: %v", r)
		}
	}
	r.quiet()
	r.end()
}

// Without a newer token, that is the end. A listener can also be over long before its token.
func TestWatchDataTokenRunsOut(t *testing.T) {
	path := lookDataWord("") + "/" + lookDataWord("")
	for i, from := range []string{"file", "gone", "empty", "older", "env", "event"} {
		t.Run(from, func(t *testing.T) {
			api := newWatchDataAPI(t)
			api.put(path, lookDataAnything())
			old, file := api.token, ""
			env, args := api.env(), []string{"watch", path}
			if from != "env" {
				t.Parallel()
				file = watchDataTokenFile(t, old)
				env, args = nil, append(args, "-token-file", file)
			}
			r := watchData(t, api, env, args...)
			r.next(1)
			var err error
			switch from {
			case "gone":
				err = os.Remove(file)
			case "empty":
				err = os.WriteFile(file, []byte(" \n"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			api.last("expired", map[string]any{"resumeAfter": "1"})
			api.waits(r, 2)
			api.put(path, lookDataAnything())
			r.prints(watchDataLines("changed", api.doc(path))...)
			another := lookDataWord("another.")
			if from == "older" { // there is another one, and it has run out too
				if err := os.WriteFile(file, []byte(another), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			api.set(func() {
				api.token = lookDataWord("fresh.")
				api.fails = func(w http.ResponseWriter, r *http.Request) bool { // it says too much
					lookDataFail(w, http.StatusUnauthorized, "invalid token: neither "+old+" nor "+strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
					return true
				}
			})
			switch {
			case from == "event":
				api.last("error", map[string]any{"error": "invalid token " + old, "status": http.StatusUnauthorized})
			case i%2 == 0:
				api.last("expired", map[string]any{"resumeAfter": "1"})
			default:
				api.drop()
			}
			r.fails("token has run out")
			if s := r.err.Error() + r.out.String() + r.errOut.String(); strings.Contains(s, old) || strings.Contains(s, another) {
				t.Errorf("the command prints a token: %s", s)
			}
			if n := len(api.all()); n > 5 {
				t.Errorf("the token has run out, and the command asked %d times", n)
			}
		})
	}
}

// Numbers stay as they are, to the last digit.
func TestWatchDataKeepsNumbers(t *testing.T) {
	const version = "9007199254740993"
	coll := lookDataWord("")
	number := fmt.Sprintf("1234567890123%06d", rand.IntN(1e6))
	created, updated, also, odd := lookDataWord("2026-01-02T"), lookDataWord("2026-02-03T"), lookDataWord("also"), "b\n\t\r\x1b[2J\u009b\u202ec"
	doc := func(path, more string) string {
		name, _ := json.Marshal(path)
		return fmt.Sprintf(`{%s"path":%s,"data":{"a<b>&":%s,"in":[{"side":%s}],"text":"\u001b[2J\u009b\u202e"},"version":%s,"types":{"at":"timestamp"},"createTime":%q,"updateTime":%q,%q:[%s]}`, more, name, number, number, version, created, updated, also, version)
	}
	for _, asJSON := range []bool{false, true} {
		over := make(chan struct{})
		hangUp := sync.OnceFunc(func() { close(over) })
		api := newWatchDataAPI(t)
		api.set(func() {
			api.fails = func(w http.ResponseWriter, r *http.Request) bool {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "id: 7\nevent: snapshot\ndata: {\"documents\":[%s],\"readAt\":7}\n\nid: 8\nevent: change\ndata: %s\n\n", doc(coll+"/a", ""), doc(coll+"/"+odd, `"type":"added","eventId":"e","newIndex":1,`))
				w.(http.Flusher).Flush()
				select {
				case <-over:
					_, _ = fmt.Fprint(w, "event: error\ndata: {\"error\":\"that was all\",\"status\":403}\n\n")
				case <-r.Context().Done():
				}
				return true
			}
		})
		r := watchData(t, api, api.env(), slices.Concat([]string{"watch", coll}, slices.Concat(lookDataSplit(asJSON)...))...)
		t.Cleanup(hangUp) // before it waits for the command's end
		r.next(2)
		for line := range strings.Lines(r.out.String()) {
			if len(lookDataNumber(number).FindAllString(line, -1)) != 2 || !strings.Contains(line, "a<b>&") {
				t.Errorf("want the number %s twice in %s", number, line)
			}
			// What a terminal would act on is spelled as in a list, in a path and in a field.
			if strings.ContainsFunc(strings.TrimSuffix(line, "\n"), func(r rune) bool { return r != '\t' && unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) {
				t.Errorf("want no control characters in %q", line)
			}
			if !asJSON {
				if strings.Contains(line, "added\t"+coll+"/b") && !strings.Contains(line, coll+`/b\u000a\u0009\u000d\u001b[2J\u009b\u202ec`+"\t{") {
					t.Errorf("want the document's id spelled as in a list, in %q", line)
				}
				continue
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal([]byte(line), &got); err != nil {
				t.Fatal(err)
			}
			for field, want := range map[string]string{"version": version, "types": `{"at":"timestamp"}`, "createTime": `"` + created + `"`, "updateTime": `"` + updated + `"`, also: "[" + version + "]"} {
				if string(got[field]) != want {
					t.Errorf("want the document's %s, %s, as the API gives it, in %s", field, want, line)
				}
			}
		}
		hangUp()
		r.fails("that was all")
	}
}

// What makes no sense never reaches the API.
func TestWatchDataRefuses(t *testing.T) {
	api, works := newWatchDataAPI(t), newWatchDataAPI(t)
	coll := lookDataWord("")
	path := coll + "/" + lookDataWord("")
	// This makes sense, with a slash at both ends too.
	works.put(path, lookDataAnything())
	for _, target := range []string{coll, "/" + path + "/"} {
		r := watchData(t, works, works.env(), "watch", target)
		r.prints(watchDataLines("added", works.doc(path))...)
		r.end()
		works.set(func() { works.fails = nil })
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	two := watchDataTokenFile(t, lookDataWord("")+" "+lookDataWord(""))
	for _, args := range [][]string{
		{"watch"}, {"watch", coll, coll}, {"watch", ""}, {"watch", coll + "//" + coll}, {"watch", coll + "/.."}, {"watch", "."}, {"watch", coll + "/."}, {"watch", coll + "/./" + coll}, {"watch", coll + "/../" + coll + "/x"},
		{"watch", path, "-where", "a == 1"}, {"watch", path, "-order-by", "a"}, {"watch", path, "-limit", "3"},
		{"watch", coll, "-where", "a = 1"}, {"watch", coll, "-where", "a == x"}, {"watch", coll, "-where", "a in 5"}, {"watch", coll, "-order-by", "a sideways"}, {"watch", coll, "-order-by", "a..b"},
		{"watch", coll, "-limit", "0"}, {"watch", coll, "-limit", "-1"}, {"watch", coll, "-limit", "1001"}, {"watch", coll, "-nope"}, {"watch", coll, "-token-file", empty}, {"watch", path, "-token-file", empty + "-gone"}, {"watch", coll, "-token-file", two}, {"watch", coll, "-url", "localhost:8080"}, {"watch", coll, "-url", "ftp://" + api.Listener.Addr().String()},
	} {
		r := watchData(t, api, api.env(), args...)
		r.fails()
		if n := len(api.all()); n > 0 || r.out.String() != "" {
			t.Fatalf("this makes no sense, and the API was asked %d times: %v", n, r)
		}
	}
}

// Without -limit, a listener follows as many documents as one can, and says so if there are more.
func TestWatchDataMany(t *testing.T) {
	coll := lookDataWord("")
	for _, c := range []struct {
		n     int
		flags []string
	}{{query.MaxLimit - 1, nil}, {query.MaxLimit + 1, nil}, {query.MaxLimit + 1, []string{"-limit", fmt.Sprint(query.MaxLimit)}}} {
		n, says := c.n, c.n > query.MaxLimit && c.flags == nil
		api := newWatchDataAPI(t)
		docs := map[string]map[string]any{}
		for i := range n {
			docs[fmt.Sprintf("%s/%05d", coll, i)] = map[string]any{"n": float64(i)}
		}
		api.write(docs)
		r := watchData(t, api, api.env(), append([]string{"watch", coll}, c.flags...)...)
		for i, l := range r.next(min(n, query.MaxLimit)) {
			if l.kind != "added" || l.path != fmt.Sprintf("%s/%05d", coll, i) {
				t.Fatalf("line %d is %v", i+1, l)
			}
		}
		path := fmt.Sprintf("%s/%05d", coll, 7)
		api.put(path, map[string]any{"n": -1.0})
		r.prints(watchDataLines("changed", api.doc(path))...)
		if said := r.errOut.String(); (said != "") != says || said != "" && !strings.Contains(said, fmt.Sprint(query.MaxLimit)) {
			t.Errorf("there are %d documents, the flags are %q, and on the error output is %q", n, c.flags, said)
		}
		said := r.errOut.String()
		api.drop()
		api.put(path, map[string]any{"n": -2.0})
		r.prints(watchDataLines("changed", api.doc(path))...)
		if again := r.errOut.String(); again != said {
			t.Errorf("it said %q, and once more after it has connected again: %q", said, again)
		}
		r.end()
	}
}

// When nobody reads what it prints any more, as after | head, there is nothing left to do.
func TestWatchDataOutputCloses(t *testing.T) {
	t.Parallel()
	api := newWatchDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	api.put(path, lookDataAnything())
	r := watchData(t, api, nil, "watch", path)
	r.next(1)
	r.out.mu.Lock()
	r.out.closed = true
	r.out.mu.Unlock()
	api.put(path, lookDataAnything())
	r.fails(os.ErrClosed.Error())
}

// Ctrl-C ends the program itself, without an error.
func TestWatchDataInterrupted(t *testing.T) {
	api := newWatchDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	api.put(path, map[string]any{"title": "a"})
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, away := range []bool{false, true} { // also while it waits to connect again
		var out, errOut watchDataOut
		cmd := exec.CommandContext(t.Context(), self, "data", "watch", path)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "FLYERBASE_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(append(cmd.Env, lookDataEnv+"=1", "GORACE=atexit_sleep_ms=0"), api.env()...)
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		want := "added\t" + path + "\t{\"title\":\"a\"}\n"
		for until := time.Now().Add(20 * time.Second); out.String() != want && time.Now().Before(until) && len(ended) == 0; {
			time.Sleep(time.Millisecond)
		}
		if out.String() != want {
			_ = cmd.Process.Kill()
			t.Fatalf("the program has printed %q and %q, want %q", out.String(), errOut.String(), want)
		}
		if away {
			before := len(api.all())
			api.set(func() {
				api.fails = func(w http.ResponseWriter, _ *http.Request) bool {
					lookDataFail(w, http.StatusServiceUnavailable, "not now")
					return true
				}
			})
			api.drop()
			for until := time.Now().Add(20 * time.Second); len(api.all()) <= before && time.Now().Before(until); {
				time.Sleep(time.Millisecond)
			}
		}
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		late := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
		err := <-ended
		late.Stop()
		if err != nil || out.String() != want || errOut.String() != "" {
			t.Errorf("after Ctrl-C, the program ends with %v, having printed %q and %q, want no error and %q", err, out.String(), errOut.String(), want)
		}
	}
}

// The help and the docs name the command.
func TestWatchDataHelp(t *testing.T) {
	var out bytes.Buffer
	if err := dataCmd([]string{"-h"}, &out, &out); err != nil {
		t.Error(err)
	}
	docs, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	// What a reader sees of the part on this command.
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, shown, _ = strings.Cut(shown, "\n## From a terminal\n")
	shown, _, _ = strings.Cut(shown, "\n## ")
	for name, s := range map[string]string{"flyerbase data -h": out.String(), "docs/data-api.md, under \"From a terminal\",": shown} {
		if !strings.Contains(s, "data watch") {
			t.Errorf("%s doesn't have the command:\n%.3000s", name, s)
		}
	}
}

// Without an address, the API is on this machine, at port 8080. Without a token nobody is signed
// in, and some data is for everybody.
func TestWatchDataHere(t *testing.T) {
	api := newWatchDataAPI(t)
	api.token = ""
	path := lookDataWord("") + "/" + lookDataWord("")
	api.put(path, lookDataAnything())
	// Another run of these tests may have the port for a moment.
	here, err := net.Listen("tcp", "127.0.0.1:8080")
	for until := time.Now().Add(30 * time.Second); err != nil && time.Now().Before(until); here, err = net.Listen("tcp", "127.0.0.1:8080") {
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Skipf("another program has the port, so this isn't tried here: %v", err)
	}
	server := &httptest.Server{Listener: here, Config: &http.Server{Handler: api}} //nolint:gosec // only this test asks it
	server.Start()
	t.Cleanup(server.Close)
	r := watchData(t, api, []string{}, "watch", path)
	r.prints(watchDataLines("added", api.doc(path))...)
	api.put(path, lookDataAnything())
	r.prints(watchDataLines("changed", api.doc(path))...)
	r.end()
}

// What a person sees: the documents, and then each change as it happens, also after the
// connection was gone for a moment.
func TestWatchDataDemo(t *testing.T) {
	api := newWatchDataAPI(t)
	api.token = "demo-token"
	api.put("posts/p1", map[string]any{"title": "Jazz night", "open": true})
	api.put("posts/p2", map[string]any{"title": "Book fair", "open": true})
	fmt.Println("$ flyerbase data watch posts -where 'open == true'")
	r := watchData(t, api, api.env(), "watch", "posts", "-where", "open == true")
	shown := 0
	show := func(what string, change func()) {
		if what != "" {
			fmt.Printf("(%s)\n", what)
		}
		if change != nil {
			change()
		}
		for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
			select {
			case <-r.done:
				until = time.Now()
			default:
			}
			if strings.Count(r.out.String(), "\n") > shown {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		lines := strings.SplitAfter(r.out.String(), "\n")
		fmt.Print(strings.Join(lines[min(shown, len(lines)):], ""))
		shown = strings.Count(r.out.String(), "\n")
	}
	show("", nil)
	show("somebody adds a post", func() { api.put("posts/p3", map[string]any{"title": "Flea market", "open": true}) })
	show("somebody closes one", func() { api.put("posts/p1", map[string]any{"title": "Jazz night", "open": false}) })
	show("the connection drops, and a post changes meanwhile", func() {
		api.drop()
		api.put("posts/p2", map[string]any{"title": "Book fair, day two", "open": true})
	})
	r.printsSome(append(watchDataLines("added", map[string]any{"path": "posts/p1", "data": map[string]any{"title": "Jazz night", "open": true}}, map[string]any{"path": "posts/p2", "data": map[string]any{"title": "Book fair", "open": true}}, api.doc("posts/p3")),
		append(watchDataLines("removed", api.doc("posts/p1")), watchDataLines("changed", api.doc("posts/p2"))...)...)...)
	r.quiet()
	r.end()
}
