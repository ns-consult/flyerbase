package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"net"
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
	"time"

	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/query"
)

// changeDataAPI stands in for the Data API: it writes and reads documents as that does, and
// keeps what it was asked.
type changeDataAPI struct {
	*httptest.Server
	t     *testing.T
	token string // nothing for whoever isn't signed in
	// moved and missing are the API's words for a conflict and for a document that isn't there.
	moved, missing string
	// at is the path that the API is under, such as /flyers, or nothing.
	at string
	// lags is whether reads only find the last write if they ask to wait for it.
	lags bool
	// step is how much each version is more than the last, or 0 for something else each time.
	step uint64

	mu      sync.Mutex
	version uint64
	docs    map[string]*changeDataDoc
	asked   []changeDataAsked
	// fails answers instead, if it is set and says so.
	fails func(w http.ResponseWriter, r *http.Request) bool
}

// changeDataDoc is a document in the log. One that was deleted has no data, and the version of
// its delete.
type changeDataDoc struct {
	data    map[string]any
	version uint64
	// before is what a read finds that doesn't wait for the last write.
	before *changeDataDoc
}

type changeDataAsked struct {
	method, path, body string
	header             http.Header
}

func newChangeDataAPI(t *testing.T) *changeDataAPI {
	t.Helper()
	a := &changeDataAPI{t: t, token: lookDataWord("tok."), moved: lookDataWord("moved "), missing: lookDataWord("missing "), version: uint64(1000 + rand.IntN(1e6)), docs: map[string]*changeDataDoc{}}
	checked := openapitest.DataAPI(t, http.HandlerFunc(a.serve))
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		a.mu.Lock()
		a.asked = append(a.asked, changeDataAsked{r.Method, r.URL.Path, string(body), r.Header.Clone()})
		fails, at := a.fails, a.at
		a.mu.Unlock()
		var want []string
		if a.token != "" {
			want = []string{"Bearer " + a.token}
		}
		if got := r.Header.Values("Authorization"); !slices.Equal(got, want) {
			t.Errorf("%s %s came with Authorization %q, want %q", r.Method, r.URL, got, want)
		}
		if fails != nil && fails(w, r) {
			return
		}
		if at != "" {
			rest, ok := strings.CutPrefix(r.URL.Path, at+"/")
			if !ok {
				t.Errorf("the command asked for %s, and the API is under %s", r.URL, at)
			}
			r.URL.Path, r.URL.RawPath = "/"+rest, strings.TrimPrefix(r.URL.RawPath, at)
		}
		checked.ServeHTTP(w, r)
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *changeDataAPI) failsWith(fails func(w http.ResponseWriter, r *http.Request) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fails = fails
}

func (a *changeDataAPI) env() []string {
	if a.token == "" {
		return []string{"FLYERBASE_DATA_URL=" + a.URL + a.at}
	}
	return []string{"FLYERBASE_DATA_URL=" + a.URL + a.at, "FLYERBASE_TOKEN=" + a.token}
}

// put writes a document as somebody else, and nil deletes it.
func (a *changeDataAPI) put(path string, data map[string]any) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.write(path, data)
}

func (a *changeDataAPI) write(path string, data map[string]any) uint64 {
	step := a.step
	if step == 0 {
		step = uint64(1 + rand.IntN(40))
	}
	a.version += step
	before := a.docs[path]
	if before != nil {
		before = &changeDataDoc{data: before.data, version: before.version}
	}
	a.docs[path] = &changeDataDoc{data: data, version: a.version, before: before}
	return a.version
}

// all is the documents that are there, and forgets what was asked until now.
func (a *changeDataAPI) all() (map[string]map[string]any, []changeDataAsked) {
	a.mu.Lock()
	defer a.mu.Unlock()
	docs := map[string]map[string]any{}
	for path, d := range a.docs {
		if d.data != nil {
			docs[path] = d.data
		}
	}
	asked := a.asked
	a.asked = nil
	return docs, asked
}

func (a *changeDataAPI) versionOf(path string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if d := a.docs[path]; d != nil {
		return d.version
	}
	return 0
}

func (a *changeDataAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	path, ok := strings.CutPrefix(r.URL.Path, "/v1/documents/")
	if !ok || strings.Count(path, "/")%2 != 1 {
		a.t.Errorf("the command asked for %s %s, which is no document", r.Method, r.URL)
		lookDataFail(w, http.StatusBadRequest, "bad request: not a document path")
		return
	}
	doc := a.docs[path]
	if doc == nil {
		doc = &changeDataDoc{}
	}
	q := r.URL.Query()
	if r.Method == http.MethodGet {
		least, _ := strconv.ParseUint(q.Get("minVersion"), 10, 64)
		if least > doc.version {
			// Nothing has said that there is such a version. The API waits for it, and gives up.
			lookDataFail(w, http.StatusServiceUnavailable, "minVersion was not reached in time")
			return
		}
		if a.lags && doc.before != nil && q.Get("consistency") != "strong" && least < doc.version {
			doc = doc.before // the projection isn't there yet
		}
		if doc.data == nil {
			lookDataFail(w, http.StatusNotFound, a.missing)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprint(doc.version)))
		changeDataReply(w, http.StatusOK, map[string]any{"path": path, "data": doc.data, "version": doc.version})
		return
	}
	if match := strings.Trim(r.Header.Get("If-Match"), `"`); match != "" && match != "*" {
		v, err := strconv.ParseUint(match, 10, 64)
		if err != nil {
			lookDataFail(w, http.StatusBadRequest, "bad request: bad version")
			return
		}
		if v != doc.version && (v != 0 || doc.data != nil) {
			// The version is that of the log, also if it is the one of a delete.
			changeDataReply(w, http.StatusConflict, map[string]any{"error": a.moved, "path": path, "version": doc.version})
			return
		}
	}
	var body, next map[string]any
	if r.Method != http.MethodDelete {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body == nil {
			a.t.Errorf("%s %s came with something else than a JSON object", r.Method, r.URL)
			lookDataFail(w, http.StatusBadRequest, "bad request")
			return
		}
	}
	switch r.Method {
	case http.MethodPut:
		next = body
		if len(q) > 0 {
			a.t.Errorf("a PUT takes no parameters: %s", r.URL)
		}
	case http.MethodPatch:
		if doc.data == nil {
			lookDataFail(w, http.StatusNotFound, a.missing)
			return
		}
		next = maps.Clone(doc.data)
		if q.Get("updateMask") == "" {
			maps.Copy(next, body)
			break
		}
		for f := range strings.SplitSeq(q.Get("updateMask"), ",") {
			segs, err := query.FieldPath(f)
			if err != nil {
				segs = []string{f}
			}
			if len(segs) != 1 {
				a.t.Errorf("the mask %q names a field inside of another one", q.Get("updateMask"))
				continue
			}
			if v, ok := body[segs[0]]; ok {
				next[segs[0]] = v
			} else {
				delete(next, segs[0])
			}
		}
	case http.MethodDelete:
		if doc.data == nil {
			lookDataFail(w, http.StatusNotFound, a.missing)
			return
		}
	default:
		a.t.Errorf("the command asked for %s %s", r.Method, r.URL)
	}
	v := doc.version
	if doc.data == nil || !reflect.DeepEqual(doc.data, next) { // a write that changes nothing adds no version
		v = a.write(path, next)
	}
	w.Header().Set("ETag", fmt.Sprintf("%q", fmt.Sprint(v)))
	changeDataReply(w, http.StatusOK, changeDataResult(path, v))
}

// changeDataReply answers on one line or on many.
func changeDataReply(w http.ResponseWriter, status int, v any) {
	if rand.IntN(2) == 0 {
		lookDataReply(w, status, v)
		return
	}
	b, _ := json.MarshalIndent(v, "", "   ")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, "\n\n"...))
}

// changeDataResult is what the API answers to a write.
func changeDataResult(path string, version uint64) map[string]any {
	return map[string]any{"path": path, "version": version, "eventId": lookDataWord("ev"), "rulesetRevision": lookDataWord("r"), "updateTime": "2026-12-02T03:04:05.123456Z"}
}

// changeData runs flyerbase in this process, with this on its standard input.
func changeData(t *testing.T, stdin string, env []string, args ...string) lookDataRun {
	t.Helper()
	return changeDataWith(t, lookData, stdin, env, args...)
}

func changeDataWith(t *testing.T, run func(t *testing.T, env []string, args ...string) lookDataRun, stdin string, env []string, args ...string) lookDataRun {
	t.Helper()
	name := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(name, []byte(stdin), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stdin
	os.Stdin = f
	defer func() {
		os.Stdin = was
		_ = f.Close()
	}()
	return run(t, env, args...)
}

// changeDataFrom gives a command its content, in one of the three ways.
func changeDataFrom(t *testing.T, way, content, command, path string, flags ...[]string) (stdin string, args []string) {
	t.Helper()
	switch way {
	case "file":
		file := filepath.Join(t.TempDir(), lookDataWord("content "))
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return lookDataWord("not this "), lookDataFlags(command, path, append(flags, []string{"-file", file})...)
	case "stdin":
		return content, lookDataFlags(command, path, append(flags, []string{"-file", "-"})...)
	}
	args = lookDataFlags(command, path, flags...)
	i := slices.Index(args, path)
	if rand.IntN(2) == 0 { // flags can stand between the path and the content too
		return lookDataWord("not this "), append(args, content)
	}
	return lookDataWord("not this "), slices.Insert(args, i+1, content)
}

var changeDataWays = []string{"argument", "file", "stdin"}

// changeDataGone finds the word, and not a made-up one that has it inside.
var changeDataGone = regexp.MustCompile(`\bgone\b`)

// changeDataPaths are documents whose ids have anything in them.
func changeDataPaths() []string {
	coll := lookDataWord("")
	return []string{coll + "/" + lookDataWord("P-"), coll + "/" + lookDataWord("a b"), coll + "/" + lookDataWord("50%25"), coll + "/" + lookDataWord("q?x=1&y#"), coll + "/" + lookDataWord("naïve+"),
		coll + "/" + lookDataWord("") + "/" + lookDataWord("sub") + "/" + lookDataWord("")}
}

// one wants just one request, and that it is this one.
func changeDataOne(t *testing.T, r lookDataRun, asked []changeDataAsked, method, path, match string) string {
	t.Helper()
	if len(asked) != 1 || asked[0].method != method || !strings.HasSuffix(asked[0].path, "/v1/documents/"+path) {
		t.Fatalf("want one request, %s of %s, and not %.2000v: %v", method, path, asked, r)
	}
	if got, there := asked[0].header["If-Match"]; there != (match != "") || there && strings.Trim(got[0], `"`) != match {
		t.Fatalf("want If-Match %q, not %q: %v", match, got, r)
	}
	return asked[0].body
}

// changeDataSays wants what a write prints: the document's new version, or with -json the
// API's answer.
func changeDataSays(t *testing.T, r lookDataRun, asJSON bool, path, line string, version uint64) {
	t.Helper()
	if r.exit != 0 {
		t.Fatalf("want the change: %v", r)
	}
	if !asJSON {
		if r.stdout != line+"\n" {
			t.Fatalf("want the line %q: %v", line, r)
		}
		return
	}
	got := lookDataObject(t, r, r.stdout)
	if strings.Count(r.stdout, "\n") != 1 || got["path"] != path || got["version"] != float64(version) || got["updateTime"] == nil || got["eventId"] == nil || got["rulesetRevision"] == nil || len(got) != 5 {
		t.Fatalf("want the API's answer on one line, for %s at version %d: %v", path, version, r)
	}
}

func changeDataCheck(t *testing.T, r lookDataRun, got, want map[string]map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the documents are\n%v, want\n%v\nafter %v", got, want, r)
	}
}

// set writes the whole document, whether it was there or not.
func TestChangeDataSet(t *testing.T) {
	api := newChangeDataAPI(t)
	want := map[string]map[string]any{}
	for _, there := range []bool{false, true} {
		for i, path := range changeDataPaths() {
			if there {
				want[path] = lookDataAnything()
				api.put(path, want[path])
			}
			for j, way := range changeDataWays {
				asJSON := (i+j)%2 == 0
				want[path] = lookDataAnything()
				content, _ := json.MarshalIndent(want[path], "", strings.Repeat(" ", i%3))
				if i%2 == 0 {
					content = []byte("\n " + string(content) + "\r\n\n")
				}
				stdin, args := changeDataFrom(t, way, string(content), "set", path, lookDataSplit(asJSON)...)
				r := changeData(t, stdin, api.env(), args...)
				docs, asked := api.all()
				changeDataSays(t, r, asJSON, path, fmt.Sprintf("%s is at version %d", path, api.versionOf(path)), api.versionOf(path))
				changeDataOne(t, r, asked, http.MethodPut, path, "")
				changeDataCheck(t, r, docs, want)
			}
		}
	}
	// It can be long.
	long := lookDataWord("") + "/" + lookDataWord("")
	for i, way := range changeDataWays {
		want[long] = map[string]any{lookDataWord(""): strings.Repeat(lookDataText(), 20000+i), "last": float64(i)}
		content, _ := json.Marshal(want[long])
		stdin, args := changeDataFrom(t, way, string(content), "set", long)
		r := changeData(t, stdin, api.env(), args...)
		if docs, _ := api.all(); r.exit != 0 || !reflect.DeepEqual(docs[long], want[long]) {
			t.Fatalf("a document of %d bytes doesn't arrive: %.300s", len(content), r.stderr)
		}
	}
	// A document can be empty. Writing the same once more is fine, and leaves its version as it is.
	path := lookDataWord("") + "/" + lookDataWord("")
	for range 2 {
		r := changeData(t, "", api.env(), "data", "set", path, "{}")
		want[path] = map[string]any{}
		docs, _ := api.all()
		changeDataCheck(t, r, docs, want)
		changeDataSays(t, r, false, path, fmt.Sprintf("%s is at version %d", path, api.versionOf(path)), 0)
	}
}

// update changes the fields that are named, each of them as a whole, and no others.
func TestChangeDataUpdate(t *testing.T) {
	api := newChangeDataAPI(t)
	want := map[string]map[string]any{}
	for i, path := range changeDataPaths() {
		names := []string{lookDataWord("n"), lookDataWord("a.") + "." + lookDataWord(""), lookDataWord("b") + "," + lookDataWord(""), lookDataWord("`c"), lookDataWord("d e"), lookDataWord("ü&f=%2C"), lookDataWord(`\`), "0" + lookDataWord("")}
		doc := map[string]any{}
		for _, name := range names {
			doc[name] = map[string]any{"stays": lookDataText(), "in": map[string]any{lookDataWord(""): 1.0}}
		}
		outer, inner, _ := strings.Cut(names[1], ".")
		doc[outer] = map[string]any{inner: "not this one"}
		doc[lookDataWord("other")] = lookDataAnything()
		api.put(path, maps.Clone(doc))
		want[path] = doc
		for j, way := range changeDataWays {
			asJSON := (i+j)%2 == 0
			change := map[string]any{lookDataWord("new"): lookDataText()}
			for k, name := range names {
				if (k+j)%2 == 0 {
					change[name] = []any{map[string]any{lookDataWord("only"): float64(rand.IntN(100))}, nil, []any{}, lookDataText(), map[string]any{}, false}[(k+i+j)%6]
				}
			}
			maps.Copy(doc, change)
			content, _ := json.Marshal(change)
			if i%2 == 1 {
				content = []byte(" \r\n\t" + string(content) + "\n \n")
			}
			stdin, args := changeDataFrom(t, way, string(content), "update", path, lookDataSplit(asJSON)...)
			r := changeData(t, stdin, api.env(), args...)
			docs, asked := api.all()
			changeDataSays(t, r, asJSON, path, fmt.Sprintf("%s is at version %d", path, api.versionOf(path)), api.versionOf(path))
			changeDataOne(t, r, asked, http.MethodPatch, path, "")
			changeDataCheck(t, r, docs, want)
		}
	}
}

func TestChangeDataDelete(t *testing.T) {
	api := newChangeDataAPI(t)
	want := map[string]map[string]any{}
	paths := changeDataPaths()
	for _, path := range paths {
		want[path] = lookDataAnything()
		api.put(path, want[path])
	}
	for i, path := range paths {
		asJSON := i%2 == 1
		r := changeData(t, lookDataWord("not this "), api.env(), lookDataFlags("delete", path, lookDataSplit(asJSON)...)...)
		delete(want, path)
		docs, asked := api.all()
		changeDataSays(t, r, asJSON, path, path+" is deleted", api.versionOf(path))
		if body := changeDataOne(t, r, asked, http.MethodDelete, path, ""); body != "" {
			t.Errorf("a delete has no content, and not %q", body)
		}
		changeDataCheck(t, r, docs, want)
	}
}

// Neither update nor delete makes a document of one that isn't there.
func TestChangeDataMissing(t *testing.T) {
	api := newChangeDataAPI(t)
	gone, never := lookDataWord("")+"/"+lookDataWord(""), lookDataWord("")+"/"+lookDataWord("")
	api.put(gone, map[string]any{"a": 1.0})
	api.put(gone, nil)
	for _, path := range []string{gone, never} {
		for _, args := range [][]string{{"data", "update", path, `{"a": 2}`}, {"data", "update", path, `{}`}, {"data", "delete", path}, {"data", "delete", "-json", path}, {"data", "update", "-if-version", "0", path, `{"a": 2}`}} {
			r := changeData(t, "", api.env(), args...)
			docs, asked := api.all()
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, path+" does not exist") || !strings.Contains(r.stderr, "404") || !strings.Contains(r.stderr, api.missing) {
				t.Errorf("want an error that says that %s does not exist: %v", path, r)
			}
			if len(docs) > 0 || len(asked) == 0 {
				t.Errorf("%v is there, after %d requests: %v", docs, len(asked), r)
			}
		}
	}
}

// With -if-version, the API is told the version, and decides in one step.
func TestChangeDataIfVersion(t *testing.T) {
	api := newChangeDataAPI(t)
	api.lags = true
	commands := func(path string) [][]string {
		return [][]string{{"set", path, `{"by": "me"}`}, {"update", path, `{"by": "me"}`}, {"delete", path}}
	}
	method := map[string]string{"set": http.MethodPut, "update": http.MethodPatch, "delete": http.MethodDelete}
	number := func(v uint64) *regexp.Regexp { return regexp.MustCompile(`version ` + fmt.Sprint(v) + `\b`) }
	ways := 0
	run := func(args []string, version uint64, flags ...string) lookDataRun {
		stdin := ""
		if len(args) == 3 { // its content can come from anywhere
			switch ways++; ways % 3 {
			case 1:
				file := filepath.Join(t.TempDir(), "content")
				if err := os.WriteFile(file, []byte(args[2]), 0o600); err != nil {
					t.Fatal(err)
				}
				args, flags = args[:2], append(slices.Clone(flags), "-file", file)
			case 2:
				stdin, args, flags = args[2], args[:2], append(slices.Clone(flags), "-file", "-")
			}
		}
		flag := [][]string{{"-if-version", fmt.Sprint(version)}, {"-if-version=" + fmt.Sprint(version)}}[rand.IntN(2)]
		flag = append(flag, flags...)
		at := rand.IntN(len(args)) + 1
		return changeData(t, stdin, api.env(), slices.Concat([]string{"data"}, args[:at], flag, args[at:])...)
	}
	for i := range 6 {
		for _, args := range commands(changeDataPaths()[i]) {
			path := args[1]
			// At that version, it goes through.
			version := api.put(path, map[string]any{"by": "you", "n": float64(i)})
			api.all()
			r := run(args, version)
			docs, asked := api.all()
			changeDataOne(t, r, asked, method[args[0]], path, fmt.Sprint(version))
			if r.exit != 0 || reflect.DeepEqual(docs[path], map[string]any{"by": "you", "n": float64(i)}) {
				t.Fatalf("%s is at version %d, so want the change: %v", path, version, r)
			}

			// Once somebody else has written, it doesn't, and says what the version is now.
			version = api.put(path, map[string]any{"by": "you", "n": float64(i)})
			now := api.put(path, map[string]any{"by": "somebody", "n": float64(i)})
			for _, old := range []uint64{version, version - 1, 1, now + 1, 0} {
				api.all()
				r = run(args, old, slices.Concat(lookDataSplit(i%2 == 0)...)...)
				docs, asked = api.all()
				if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, path) || !number(now).MatchString(r.stderr) || !strings.Contains(r.stderr, "409") || !strings.Contains(r.stderr, api.moved) || changeDataGone.MatchString(r.stderr) {
					t.Errorf("%s has moved on to version %d, so want an error that says so: %v", path, now, r)
				}
				if !reflect.DeepEqual(docs[path], map[string]any{"by": "somebody", "n": float64(i)}) {
					t.Fatalf("%s has changed to %v: %v", path, docs[path], r)
				}
				if len(asked) == 0 {
					t.Fatalf("nobody asked the API: %v", r)
				}
				changeDataOne(t, r, asked[:1], method[args[0]], path, fmt.Sprint(old))
				for _, a := range asked[1:] {
					if a.method != http.MethodGet {
						t.Errorf("after the API has said no, there is a %s: %v", a.method, r)
					}
				}
			}

			// One that is deleted has a version still, that of its delete.
			for _, gone := range []string{path, changeDataPaths()[i]} {
				if gone == path {
					api.put(path, nil)
				}
				again := slices.Clone(args)
				again[1] = gone
				r = run(again, version)
				docs, _ = api.all()
				if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, gone+" is gone") {
					t.Errorf("%s isn't there any more, so want an error that says that it is gone: %v", gone, r)
				}
				if docs[gone] != nil {
					t.Fatalf("%s is back: %v", gone, r)
				}
			}
		}
	}
	// 0 is a version too: the document may not be there yet.
	path := lookDataWord("") + "/" + lookDataWord("")
	r := run([]string{"set", path, `{"n": 1}`}, 0)
	docs, asked := api.all()
	changeDataOne(t, r, asked, http.MethodPut, path, "0")
	if r.exit != 0 || !reflect.DeepEqual(docs[path], map[string]any{"n": 1.0}) {
		t.Errorf("there is no %s, so -if-version 0 creates it: %v", path, r)
	}
}

// When the API can't say more about a conflict, the command doesn't make it up.
func TestChangeDataConflictWithoutMore(t *testing.T) {
	api := newChangeDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	why := lookDataWord("moved ")
	now := uint64(1<<53 + 1 + 2*rand.IntN(1e6)) // which no float64 can be
	elsewhere := newChangeDataAPI(t)
	const page = "<html>No</html>" // what a proxy says needs no JSON
	for _, c := range []struct {
		conflict map[string]any
		read     func(w http.ResponseWriter)
		says     string
	}{
		{nil, func(w http.ResponseWriter) { lookDataFail(w, http.StatusServiceUnavailable, "later") }, "409"},
		{nil, func(w http.ResponseWriter) {
			changeDataReply(w, http.StatusOK, map[string]any{"path": path, "data": map[string]any{}, "version": now})
		}, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why}, func(w http.ResponseWriter) {
			changeDataReply(w, http.StatusOK, map[string]any{"path": path, "data": map[string]any{}, "version": uint64(math.MaxUint64)})
		}, "version 18446744073709551615"},
		{map[string]any{"error": why}, func(w http.ResponseWriter) { lookDataFail(w, http.StatusServiceUnavailable, "later") }, why},
		{map[string]any{"error": why, "path": path, "version": now}, func(w http.ResponseWriter) { lookDataFail(w, http.StatusForbidden, "denied") }, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why, "path": path, "version": now}, func(w http.ResponseWriter) { lookDataFail(w, http.StatusServiceUnavailable, "later") }, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why, "path": path, "version": now}, func(w http.ResponseWriter) { _, _ = w.Write([]byte("<html>Hello</html>")) }, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why, "path": path, "version": now}, func(w http.ResponseWriter) { lookDataFail(w, http.StatusUnauthorized, api.token+" "+api.token) }, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why + " " + api.token, "path": path, "version": now}, func(w http.ResponseWriter) {
			w.Header().Set("Location", elsewhere.URL+"/v1/documents/"+path)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why, "path": path, "version": uint64(math.MaxUint64)}, func(w http.ResponseWriter) { lookDataFail(w, http.StatusServiceUnavailable, "later") }, "version 18446744073709551615"},
		// The answer to the write needn't say the version. The read does then.
		{map[string]any{"error": why}, func(w http.ResponseWriter) {
			changeDataReply(w, http.StatusOK, map[string]any{"path": path, "data": map[string]any{"version": 3}, "version": now})
		}, fmt.Sprintf("version %d", now)},
		{map[string]any{"error": why, "path": path, "version": now}, func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, fmt.Sprintf("version %d", now)},
	} {
		api.failsWith(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet {
				changeDataWaits(t, r, c.conflict["version"])
				c.read(w)
			} else {
				changeDataNo(w, c.conflict, page)
			}
			return true
		})
		for _, args := range [][]string{{"set", path, `{}`}, {"update", path, `{"a": 1}`}, {"delete", path}} {
			r := changeData(t, "", api.env(), append([]string{"data", "-if-version", "7"}, args...)...)
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, c.says) || !strings.Contains(r.stderr, "409") || c.conflict != nil && !strings.Contains(r.stderr, why) {
				t.Errorf("the API answers 409 with %v, so want an error with %q: %v", c.conflict, c.says, r)
			}
			if changeDataGone.MatchString(r.stderr) || strings.Contains(r.stderr, "version 0") || strings.Contains(r.stderr, "does not exist") {
				t.Errorf("nothing says that %s isn't there: %v", path, r)
			}
			if strings.Contains(r.stderr, api.token) {
				t.Errorf("the command prints the token: %v", r)
			}
		}
	}
	if _, asked := elsewhere.all(); len(asked) > 0 {
		t.Errorf("the API pointed elsewhere, and the command went there with %v", asked)
	}
	// Whether the answer to the write says a version or not, one that isn't there is gone.
	for _, conflict := range []map[string]any{nil, {"error": why}, {"error": why, "path": path, "version": now}, {"error": why, "path": path, "version": 0}} {
		api.failsWith(func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet {
				changeDataWaits(t, r, conflict["version"])
				lookDataFail(w, http.StatusNotFound, "not found")
			} else {
				changeDataNo(w, conflict, page)
			}
			return true
		})
		for _, args := range [][]string{{"set", path, `{}`}, {"update", path, `{"a": 1}`}, {"delete", path}} {
			if r := changeData(t, "", api.env(), append([]string{"data", "-if-version", "7"}, args...)...); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, path+" is gone") {
				t.Errorf("the API answers 409 with %v, and then 404, so want an error that says that %s is gone: %v", conflict, path, r)
			}
		}
	}
}

// changeDataNo answers a write with a conflict, or with a page if there is nothing to say.
func changeDataNo(w http.ResponseWriter, conflict map[string]any, page string) {
	if conflict != nil {
		changeDataReply(w, http.StatusConflict, conflict)
		return
	}
	w.WriteHeader(http.StatusConflict)
	_, _ = w.Write([]byte(page))
}

// changeDataWaits checks that a read after a conflict waits for the version of the conflict, or
// for all that is written if that has none.
func changeDataWaits(t *testing.T, r *http.Request, version any) {
	t.Helper()
	q := r.URL.Query()
	if q.Get("consistency") == "strong" {
		return
	}
	if version == nil || q.Get("minVersion") != fmt.Sprint(version) && fmt.Sprint(version) != "0" {
		t.Errorf("after a conflict at version %v, the command reads %s, want minVersion with that version or consistency=strong", version, r.URL)
	}
}

// What a number is, it stays, to the last digit, and a version too.
func TestChangeDataKeepsNumbers(t *testing.T) {
	api := newChangeDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	version, later := "", lookDataWord("later")
	api.failsWith(func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = fmt.Fprintf(w, "{\"path\": %q,\n  \"version\": %s,\n  \"eventId\": \"<e> & more\", \"rulesetRevision\": \"r\", %q: [{\"n\": 1.50}]}\n\n", path, version, later)
		return true
	})
	for _, version = range []string{"0", "18446744073709551615", "9007199254740993"} {
		for _, args := range [][]string{{"set", path, `{}`}, {"update", path, `{"a": 1}`}, {"delete", path}} {
			for _, asJSON := range []bool{false, true} {
				r := changeData(t, "", api.env(), slices.Concat([]string{"data", "-if-version", version}, args, slices.Concat(lookDataSplit(asJSON)...))...)
				_, asked := api.all()
				if len(asked) != 1 || strings.Trim(asked[0].header.Get("If-Match"), `"`) != version {
					t.Errorf("want one request at version %s, not %v: %v", version, asked, r)
				}
				if !asJSON {
					if want := map[bool]string{true: path + " is deleted\n", false: path + " is at version " + version + "\n"}[args[0] == "delete"]; r.exit != 0 || r.stdout != want {
						t.Errorf("want %q: %v", want, r)
					}
					continue
				}
				// All of the answer, with what the API may say one day too.
				var said map[string]json.RawMessage
				want := map[string]string{"path": strconv.Quote(path), "version": version, "eventId": `"<e> & more"`, "rulesetRevision": `"r"`, later: `[{"n":1.50}]`}
				err := json.Unmarshal([]byte(r.stdout), &said)
				got := map[string]string{}
				for k, v := range said {
					got[k] = strings.ReplaceAll(string(v), ": ", ":")
				}
				if err != nil || r.exit != 0 || strings.Count(r.stdout, "\n") != 1 || !strings.HasSuffix(r.stdout, "\n") || !maps.Equal(got, want) {
					t.Errorf("want the API's answer on one line, %v: %v", want, r)
				}
			}
		}
	}
	for _, number := range []string{fmt.Sprintf("1234567890123%06d", rand.IntN(1e6)), fmt.Sprintf("0.12345678901234567%04d", 1+rand.IntN(9000)), "-3.1400", "18446744073709551615"} {
		for _, way := range changeDataWays {
			for _, command := range []string{"set", "update"} {
				content := fmt.Sprintf(`{"a<b>&": %s, "in": [{"side": %s}]}`, number, number)
				stdin, args := changeDataFrom(t, way, content, command, path)
				r := changeData(t, stdin, api.env(), args...)
				_, asked := api.all()
				if len(asked) != 1 || len(lookDataNumber(number).FindAllString(asked[0].body, -1)) != 2 {
					t.Errorf("want one request with the number %s twice, not %v: %v", number, asked, r)
				}
				if r.exit != 0 || r.stdout != path+" is at version "+version+"\n" {
					t.Errorf("want the version %s: %v", version, r)
				}
				if r = changeData(t, stdin, api.env(), append(args, "-json")...); r.exit != 0 || !strings.Contains(r.stdout, version) {
					t.Errorf("want the version %s in the API's answer: %v", version, r)
				}
				api.all()
			}
		}
	}
}

// Whatever the API refuses, the command says what it was, and neither that something has
// changed nor the token.
func TestChangeDataSaysWhatTheAPIAnswered(t *testing.T) {
	api := newChangeDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(api.token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	why := lookDataWord("because ")
	elsewhere := newChangeDataAPI(t)
	const denied = "may not change"
	for _, c := range []struct {
		status int
		body   string
		says   []string
		not    string
	}{
		{http.StatusForbidden, `{"error": "` + why + `"}`, []string{"403", denied + " " + path, why}, "does not exist"},
		{http.StatusForbidden, `<html>No</html>`, []string{"403", denied + " " + path}, "does not exist"},
		{http.StatusForbidden, `{"error": "` + why + " " + api.token + `"}`, []string{"403", denied + " " + path, why}, "does not exist"},
		{http.StatusUnauthorized, `{"error": "` + why + `"}`, []string{"401", why}, denied},
		{http.StatusUnauthorized, `{"error": "` + api.token + " " + why + " " + api.token + `"}`, []string{"401", why}, denied},
		{http.StatusBadRequest, `{"error": "` + why + " " + api.token + `"}`, []string{"400", why}, denied},
		{http.StatusConflict, `{"error": "` + why + " " + api.token + `"}`, []string{"409", why}, denied},
		{http.StatusNotFound, `{"error": "` + why + `"}`, []string{"404", path + " does not exist", why}, denied},
		{http.StatusNotFound, `{"error": "` + why + " " + api.token + `"}`, []string{"404", path + " does not exist", why}, denied},
		{http.StatusNotFound, `<html>` + api.token + `</html>`, []string{"404", path + " does not exist"}, denied},
		{http.StatusUnprocessableEntity, `{"error": "` + why + `"}`, []string{"422", why}, denied},
		{http.StatusInternalServerError, `{"error": "` + why + `"}`, []string{"500", why}, denied},
		{http.StatusServiceUnavailable, `{"error": "` + why + `"}`, []string{"503", why}, denied},
		{http.StatusGatewayTimeout, `{"error": "` + why + `", "outcome": "unknown"}`, []string{"504", why}, denied},
		{http.StatusBadGateway, `<html>` + api.token + `</html>`, []string{"502"}, denied},
		{http.StatusTemporaryRedirect, ``, []string{"307"}, denied},
		{http.StatusPermanentRedirect, ``, []string{"308"}, denied},
		{http.StatusFound, ``, []string{"302"}, denied},
		{http.StatusCreated, `{"path": "` + path + `", "version": 12, "eventId": "e", "rulesetRevision": "r"}`, []string{"201"}, denied},
		{http.StatusAccepted, `{"path": "` + path + `", "version": 12, "eventId": "e", "rulesetRevision": "r"}`, []string{"202"}, denied},
		{http.StatusNoContent, ``, []string{"204"}, denied},
		{http.StatusOK, `<html>Hello ` + api.token + `</html>`, nil, denied},
		{http.StatusOK, `{}`, nil, denied},
		{http.StatusOK, ``, nil, denied},
		{http.StatusOK, `null`, nil, denied},
		{http.StatusOK, `[]`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `"}`, nil, denied},
		{http.StatusOK, `{"version": 12}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": "12"}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": null}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": true}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": -12}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": 1.5}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": 18446744073709551616}`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": [12]}`, nil, denied},
		{http.StatusOK, `{"path": "", "version": 12}`, nil, denied},
		{http.StatusOK, `{"path": 7, "version": 12}`, nil, denied},
		{http.StatusOK, `{"path": null, "version": 12}`, nil, denied},
		{http.StatusOK, `[{"path": "` + path + `", "version": 12}]`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": 12`, nil, denied},
		{http.StatusOK, `{"path": "` + path + `", "version": 12} and more`, nil, denied},
		{http.StatusOK, `{"status": "ok", "token": "` + api.token + `"}`, nil, denied},
	} {
		api.failsWith(func(w http.ResponseWriter, _ *http.Request) bool {
			if c.status/100 == 3 {
				w.Header().Set("Location", elsewhere.URL+"/v1/documents/"+path)
			}
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
			return true
		})
		for i, args := range [][]string{{"set", path, `{"a": 1}`}, {"update", path, `{"a": 1}`}, {"delete", path}, {"set", path, `{}`, "-json"}, {"update", path, `{"a": 1}`, "-json"}, {"delete", path, "-json"}} {
			env := api.env()
			if i%2 == 0 {
				env, args = env[:1], append(slices.Clone(args), "-token-file", file)
			}
			api.all()
			r := changeData(t, "", env, append([]string{"data"}, args...)...)
			_, asked := api.all()
			if r.exit != 1 || r.stdout != "" || r.stderr == "" {
				t.Errorf("the API answers %d %s, so want an error that exits with 1, and nothing on the standard output: %v", c.status, c.body, r)
			}
			for _, w := range c.says {
				if !strings.Contains(r.stderr, w) {
					t.Errorf("the API answers %d %s, and the command doesn't say %q: %v", c.status, c.body, w, r)
				}
			}
			if strings.Contains(r.stderr, c.not) || strings.Contains(r.stderr, "is deleted") {
				t.Errorf("the API answers %d %s, and the command says something else: %v", c.status, c.body, r)
			}
			if strings.Contains(r.stderr, api.token) {
				t.Errorf("the command prints the token: %v", r)
			}
			if len(asked) != 1 {
				t.Errorf("the API answers %d %s, and without -if-version there is nothing else to ask, not %v: %v", c.status, c.body, asked, r)
			}
		}
	}
	if _, asked := elsewhere.all(); len(asked) > 0 {
		t.Errorf("the API pointed elsewhere, and the command went there with %v", asked)
	}

	// The API hangs up, or isn't there.
	api.failsWith(func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) })
	for _, there := range []bool{true, false} {
		if !there {
			api.Close()
		}
		for _, args := range [][]string{{"set", path, `{"a": 1}`}, {"update", path, `{"a": 1}`}, {"delete", path}} {
			r := changeData(t, "", api.env(), append([]string{"data"}, args...)...)
			_, asked := api.all()
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, api.Listener.Addr().String()) || strings.Contains(r.stderr, api.token) || len(asked) > 1 {
				t.Errorf("the API isn't there, so want one try and an error with its address and without the token: %v", r)
			}
		}
	}
}

// What the command can't make sense of never reaches the API.
func TestChangeDataRefuses(t *testing.T) {
	api := newChangeDataAPI(t)
	coll := lookDataWord("")
	path := coll + "/" + lookDataWord("")
	api.put(path, map[string]any{"a": 1.0})
	refuse := func(stdin string, args ...string) lookDataRun {
		t.Helper()
		r := changeData(t, stdin, api.env(), args...)
		if r.exit != 1 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error that exits with 1, and nothing on the standard output: %v", r)
		}
		if _, asked := api.all(); len(asked) > 0 {
			t.Errorf("this makes no sense, and still the API was asked %v: %v", asked, r)
		}
		return r
	}
	for _, content := range []string{``, ` `, "\n", `null`, `[]`, `[{"a": 1}]`, `"a"`, `7`, `true`, `{`, `{"a": 1`, `{"a": 1}}`, `{"a": 1} {"b": 2}`, `{"a": 1}, {}`, `{"a": 1} x`, `{"a": 1,}`, `{a: 1}`, `{'a': 1}`, `{"a": tru}`, `{"a"}`, `{"a": 1 "b": 2}`, `a=1`, `'{"a": 1}'`, `"{}"`, "```{}```", lookDataWord("")} {
		for _, command := range []string{"set", "update"} {
			for _, way := range changeDataWays {
				stdin, args := changeDataFrom(t, way, content, command, path)
				refuse(stdin, args...)
			}
		}
	}
	file := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(file, []byte(`{"a": 2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const some = `{"a": 2}`
	for _, args := range [][]string{
		{"set"}, {"update"}, {"delete"}, {"set", some}, {"set", path, some, some}, {"update", path, some, some}, {"delete", path, path}, {"delete", path, some},
		{"set", path, some, "-file", file}, {"update", path, some, "-file", file}, {"set", path, some, "-file", "-"}, {"set", path, "-file", t.TempDir()},
		{"set", path, "-file", ""}, {"update", path, "-file", ""}, {"set", path, some, "-file", ""}, {"update", path, some, "-file="}, {"delete", path, "-file", ""}, {"get", path, "-file", ""}, {"list", coll, "-file", ""},
		{"get", path, "-if-version", "0"}, {"list", coll, "-if-version", "0"}, {"get", path, "-file", "-"}, {"list", coll, "-file", "-"}, {"delete", path, "-file", "-"},
		{"Set", path, some}, {"SET", path, some}, {"Update", path, some}, {"UPDATE", path, some}, {"Delete", path}, {"DELETE", path}, {"put", path, some}, {"patch", path, some}, {"rm", path},
		{"delete", path, "-file", file}, {"get", path, "-file", file}, {"list", coll, "-file", file}, {"get", path, "-if-version", "3"}, {"list", coll, "-if-version", "3"},
		{"set", path, some, "-nope"}, {"delete", path, "-nope"}, {"delete", path, "-force"},
	} {
		refuse(some, append([]string{"data"}, args...)...)
	}
	// What is for a list alone.
	for _, flag := range [][]string{{"-where", "a == 1"}, {"-order-by", "a"}, {"-limit", "1"}} {
		for _, args := range [][]string{{"set", path, some}, {"set", path, "-file", file}, {"update", path, some}, {"update", path, "-file", file}, {"delete", path}} {
			refuse("", slices.Concat([]string{"data"}, args, flag)...)
			refuse("", slices.Concat([]string{"data"}, flag, args, []string{"-if-version", "3"})...)
		}
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{empty, empty + "-gone"} {
		for _, args := range [][]string{{"set", path, some}, {"update", path, some}, {"delete", path}} {
			if r := refuse("", append([]string{"data", "-token-file", token}, args...)...); !strings.Contains(r.stderr, filepath.Base(token)) {
				t.Errorf("there is no token in the file, so want an error that names it: %v", r)
			}
		}
	}
	missing := file + lookDataWord("-gone")
	for _, command := range []string{"set", "update"} {
		if r := refuse(some, "data", command, path, "-file", missing); !strings.Contains(r.stderr, filepath.Base(missing)) {
			t.Errorf("there is no such file, so want an error that names it: %v", r)
		}
	}
	for _, args := range [][]string{{"set", "", some}, {"update", "", some}, {"delete", ""}} {
		for _, bad := range []string{coll, path + "/" + coll, "", "/", coll + "//" + coll, coll + "//" + coll + "/x", coll + "/" + coll + "//x", coll + "/./" + coll + "/x", coll + "/", coll + "/..", coll + "/.", coll + "/../" + coll + "/x", path + "/../" + lookDataWord(""), "../" + coll, "./" + coll} {
			args = slices.Clone(args)
			args[1] = bad
			refuse("", append([]string{"data"}, args...)...)
		}
	}
	for _, version := range []string{"", "x", "-1", "1.5", "12x", "1e3", "0x1", "1_000", "+5", "+0", "-0", " 5", "5 ", "*", `"12"`, "18446744073709551616", "99999999999999999999999"} {
		for _, args := range [][]string{{"set", path, some}, {"update", path, some}, {"delete", path}} {
			refuse("", append([]string{"data", "-if-version", version}, args...)...)
		}
	}
	// Who forgets the content isn't left waiting for the standard input, nor is anybody else whose
	// command makes no sense with whatever comes from there.
	for _, command := range []string{"set", "update"} {
		for _, args := range [][]string{{path}, {coll, "-file", "-"}, {coll + "/..", "-file", "-"}, {path, "-file", "-", "-limit", "1"}, {path, "-file", "-", "-if-version", "x"}, {path, some, "-file", "-"}, {path, "-file", "-", "-token-file", empty}} {
			r := changeDataWaiting(t, api, append([]string{"data", command}, args...)...)
			if _, asked := api.all(); r.exit != 1 || r.stdout != "" || r.stderr == "" || len(asked) > 0 {
				t.Errorf("this makes no sense, so want an error and no request, not %v: %v", asked, r)
			}
		}
	}
	docs, _ := api.all()
	if !reflect.DeepEqual(docs, map[string]map[string]any{path: {"a": 1.0}}) {
		t.Errorf("the documents have changed to %v", docs)
	}
}

// changeDataWaiting runs a command whose standard input never ends, as that of a terminal.
func changeDataWaiting(t *testing.T, api *changeDataAPI, args ...string) lookDataRun {
	t.Helper()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	late := time.AfterFunc(10*time.Second, func() { _ = out.Close() })
	was := os.Stdin
	os.Stdin = in
	r := lookData(t, api.env(), args...)
	os.Stdin = was
	if !late.Stop() {
		t.Errorf("the command waits for the standard input, which nobody told it to read: %v", r)
	}
	_, _ = out.Close(), in.Close()
	return r
}

// Only -file - reads the standard input.
func TestChangeDataLeavesTheInput(t *testing.T) {
	api := newChangeDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	file := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(file, []byte(`{"from": "file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, more := range [][]string{nil, {"-json"}, {"-if-version", "*"}} {
		for _, c := range []struct {
			args []string
			want map[string]any
		}{
			{[]string{"set", path, `{"from": "set"}`}, map[string]any{"from": "set"}},
			{[]string{"set", path, "-file", file}, map[string]any{"from": "file"}},
			{[]string{"update", path, `{"by": "update"}`}, map[string]any{"from": "file", "by": "update"}},
			{[]string{"update", path, "-file", file}, map[string]any{"from": "file", "by": "update"}},
			{[]string{"delete", path}, nil},
		} {
			flags := slices.Clone(more)
			if len(flags) == 2 {
				now := api.versionOf(path)
				if docs, _ := api.all(); docs[path] == nil {
					now = 0
				}
				flags[1] = fmt.Sprint(now)
			}
			r := changeDataWaiting(t, api, slices.Concat([]string{"data"}, c.args, flags)...)
			if docs, _ := api.all(); r.exit != 0 || !reflect.DeepEqual(docs[path], c.want) {
				t.Errorf("want the document %v, not %v: %v", c.want, docs[path], r)
			}
		}
	}
}

// Without a token nobody is signed in, and some data is for everybody. Without an address, the
// API is on this machine, at port 8080.
func TestChangeDataHere(t *testing.T) {
	api := newChangeDataAPI(t)
	api.token = ""
	change := func(env []string) {
		t.Helper()
		path := lookDataWord("") + "/" + lookDataWord("")
		for _, args := range [][]string{{"set", path, `{"a": 1}`}, {"update", path, `{"b": 2}`}, {"delete", path}} {
			r := changeData(t, "", env, append([]string{"data"}, args...)...)
			want := map[string]map[string]any{"set": {"a": 1.0}, "update": {"a": 1.0, "b": 2.0}}[args[0]]
			if docs, asked := api.all(); r.exit != 0 || len(asked) != 1 || !reflect.DeepEqual(docs[path], want) {
				t.Errorf("nobody is signed in, and that is fine here. Want %v, not %v: %v", want, docs[path], r)
			}
		}
	}
	change(api.env())
	// Another run of these tests may have the port for a moment.
	here, err := net.Listen("tcp", "127.0.0.1:8080")
	for until := time.Now().Add(30 * time.Second); err != nil && time.Now().Before(until); here, err = net.Listen("tcp", "127.0.0.1:8080") {
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Skipf("another program has the port, so this isn't tried here: %v", err)
	}
	server := &httptest.Server{Listener: here, Config: &http.Server{Handler: api.Config.Handler}} //nolint:gosec // only this test asks it
	server.Start()
	t.Cleanup(server.Close)
	change(nil)
}

// The address and the token come from where they do for get and list, and the program itself does
// what these tests see in this process.
func TestChangeDataAsAProgram(t *testing.T) {
	api := newChangeDataAPI(t)
	api.at = "/" + lookDataWord("") + "/" + lookDataWord("")
	path := lookDataWord("") + "/" + lookDataWord("")
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(api.token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrong := []string{"FLYERBASE_TOKEN=" + lookDataWord("wrong."), "FLYERBASE_DATA_URL=http://127.0.0.1:1"}
	given := []string{"-url", api.URL + api.at + "/", "-token-file", file}
	want := map[string]any{"from": lookDataText()}
	content, _ := json.Marshal(want)
	for i, run := range []func(t *testing.T, env []string, args ...string) lookDataRun{lookData, lookDataProgram} {
		for _, args := range [][]string{{"set", path, "-file", "-"}, {"update", path, "-file", "-"}, {"delete", path}} {
			r := changeDataWith(t, run, string(content), wrong, slices.Concat([]string{"data"}, args, given)...)
			docs, asked := api.all()
			if r.exit != 0 || len(asked) != 1 {
				t.Errorf("want one request and the change, not %v: %v", asked, r)
			}
			if there := docs[path] != nil; there != (args[0] != "delete") || there && !reflect.DeepEqual(docs[path], want) {
				t.Errorf("the document is %v: %v", docs[path], r)
			}
		}
		if r := changeDataWith(t, run, "", api.env(), "data", "delete", path); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "does not exist") {
			t.Errorf("nothing is there to delete, the second time (%d): %v", i, r)
		}
		api.all()
	}
}

// What the commands print goes to the writer that they are given, and nowhere else.
func TestChangeDataPrintsWhereItIsTold(t *testing.T) {
	api := newChangeDataAPI(t)
	path := lookDataWord("") + "/" + lookDataWord("")
	outer := os.Stdout
	past, err := os.Create(filepath.Join(t.TempDir(), "past"))
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = past
	defer func() {
		os.Stdout = outer
		_ = past.Close()
	}()
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(api.token), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{false, true} {
		for _, args := range [][]string{{"set", path, `{"a": 1}`}, {"update", path, `{"a": 2}`}, {"delete", path}} {
			var stdout, stderr bytes.Buffer
			err := dataCmd(slices.Concat(args, []string{"-url", api.URL, "-token-file", file}, slices.Concat(lookDataSplit(asJSON)...)), &stdout, &stderr)
			r := lookDataRun{args: args, stdout: stdout.String(), stderr: stderr.String()}
			if err != nil || r.stderr != "" {
				t.Errorf("want the change, and nothing on the error output, not %v: %v", err, r)
			}
			line := path + " is deleted"
			if args[0] != "delete" {
				line = fmt.Sprintf("%s is at version %d", path, api.versionOf(path))
			}
			changeDataSays(t, r, asJSON, path, line, api.versionOf(path))
		}
	}
	if b, err := os.ReadFile(past.Name()); err != nil || len(b) > 0 {
		t.Errorf("the commands print %q past the writer that they are given, or %v", b, err)
	}
}

// The help and the docs name the commands.
func TestChangeDataHelp(t *testing.T) {
	r := changeDataHelp(t)
	docs, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	// What a reader sees of the part on this command.
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, shown, _ = strings.Cut(shown, "\n## From a terminal\n")
	shown, _, _ = strings.Cut(shown, "\n## ")
	for _, w := range []string{"data get", "data list", "data set", "data update", "data delete", "-file", "-if-version"} {
		if !strings.Contains(r, w) {
			t.Errorf("flyerbase data -h doesn't have %q:\n%s", w, r)
		}
		if !strings.Contains(shown, w) {
			t.Errorf("docs/data-api.md doesn't have %q under \"From a terminal\"", w)
		}
	}
	for name, s := range map[string]string{"flyerbase data -h": r, "docs/data-api.md, under \"From a terminal\",": shown} {
		for _, command := range []string{"get", "list", "set", "update", "delete"} {
			if !regexp.MustCompile(`(?m)flyerbase data (-\S+ )*` + command + ` +[^\s,.;:)]`).MatchString(s) {
				t.Errorf("%s doesn't show how to call flyerbase data %s:\n%s", name, command, s)
			}
		}
	}
	if only := regexp.MustCompile(`(?i)\bonly\s+reads?\b`); only.MatchString(r) || only.MatchString(shown) {
		t.Errorf("the commands don't only read any more, and docs/data-api.md or this still says so:\n%s", r)
	}
}

func changeDataHelp(t *testing.T) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := dataCmd([]string{"-h"}, &stdout, &stderr); err != nil {
		t.Error(err)
	}
	return stdout.String() + stderr.String()
}

// What a person sees: a document is written, changed and deleted, and a change that comes too
// late is refused.
func TestChangeDataDemo(t *testing.T) {
	api := newChangeDataAPI(t)
	api.token, api.version, api.step = "demo-token", 11, 1
	var wrong []string
	show := func(line string, exit int, word string, args ...string) {
		r := changeData(t, "", api.env(), args...)
		said := r.stderr
		if lines := strings.Split(said, "\n"); len(lines) > 3 {
			said = strings.Join(lines[:2], "\n") + "\n...\n" // the usage, before there is such a command
		}
		fmt.Printf("$ %s\n%s", line, r.stdout+said)
		if r.exit != exit || !strings.Contains(r.stdout+r.stderr, word) {
			wrong = append(wrong, fmt.Sprintf("%s: exits with %d, want %d and %q", line, r.exit, exit, word))
		}
	}
	show(`flyerbase data set posts/p1 '{"title": "Jazz night", "likes": 2}'`, 0, "posts/p1 is at version 12\n", "data", "set", "posts/p1", `{"title": "Jazz night", "likes": 2}`)
	show(`flyerbase data update posts/p1 '{"likes": 3}'`, 0, "posts/p1 is at version 13\n", "data", "update", "posts/p1", `{"likes": 3}`)
	show(`flyerbase data get posts/p1`, 0, "Jazz night", "data", "get", "posts/p1")
	show(`flyerbase data update posts/p1 '{"likes": 4}' -if-version 12`, 1, "version 13", "data", "update", "posts/p1", `{"likes": 4}`, "-if-version", "12")
	show("flyerbase data delete posts/p1", 0, "posts/p1 is deleted", "data", "delete", "posts/p1")
	show("flyerbase data delete posts/p1", 1, "does not exist", "data", "delete", "posts/p1")
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
