package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	"time"
	"unicode"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// keepTypesAPI is the Data API itself, over a log in this process. It has no database, so what it reads comes
// straight from the log.
type keepTypesAPI struct {
	*httptest.Server
	t     *testing.T
	log   *commitlog.Log
	token string
	base  string // the server's address, and the path under which the API is there

	mu    sync.Mutex
	asked []keepTypesAsked
	// instead answers a request, if it is set and says so.
	instead func(w http.ResponseWriter, r *http.Request) bool
}

type keepTypesAsked struct{ method, path, query, body string }

// keepTypesTokens takes just one token.
type keepTypesTokens string

func (k keepTypesTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	if token != string(k) {
		return nil, errors.New("another token")
	}
	return json.RawMessage(`{"sub": "ana"}`), nil
}

func newKeepTypesAPI(t *testing.T) *keepTypesAPI {
	t.Helper()
	_, js := testenv.NATS(t)
	a := &keepTypesAPI{t: t, token: lookDataWord("tok."), log: &commitlog.Log{JS: js, Scope: subject.Scope{Project: "demo", Env: "dev", Database: "default"}}}
	if err := a.log.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"s.cedarschema": `entity User; entity Doc; entity Locked;
action get, create, update, delete appliesTo { principal: [User], resource: [Doc, Locked] };`,
		"p.cedar": `@id("open") permit (principal, action, resource is Doc);`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := openapitest.DataAPI(t, (&dataapi.API{
		Log: a.log, Rules: rules.New(rs), Types: map[string]string{"*": "Doc", "locked": "Locked"}, Source: "//flyerbase/test",
		Verifier: keepTypesTokens(a.token),
	}).Handler())
	under := ""
	if rand.IntN(4) > 0 { // the API needn't be at the top of its address
		under = "/" + lookDataWord("api")
	}
	a.Server = httptest.NewServer(http.StripPrefix(under, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		a.mu.Lock()
		a.asked = append(a.asked, keepTypesAsked{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
		instead := a.instead
		a.mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer "+a.token {
			t.Errorf("%s %s came with Authorization %q, want the token", r.Method, r.URL, got)
		}
		switch path, document := strings.CutPrefix(r.URL.Path, "/v1/documents/"); {
		case instead != nil && instead(w, r):
		case r.Method == http.MethodGet && document:
			if d := a.read(path); d != nil {
				lookDataReply(w, http.StatusOK, d)
			} else {
				lookDataFail(w, http.StatusNotFound, "not found")
			}
		default:
			api.ServeHTTP(w, r)
		}
	})))
	a.base = a.URL + under
	t.Cleanup(a.Close)
	return a
}

// answers sets instead.
func (a *keepTypesAPI) answers(instead func(w http.ResponseWriter, r *http.Request) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.instead = instead
}

// since is what the API was asked since the last time.
func (a *keepTypesAPI) since() []keepTypesAsked {
	a.mu.Lock()
	defer a.mu.Unlock()
	asked := a.asked
	a.asked = nil
	return asked
}

// read is a document as the API gives it, or nil if it isn't there.
func (a *keepTypesAPI) read(path string) *dataapi.Doc {
	a.t.Helper()
	ev, version, found, err := a.log.Latest(a.t.Context(), path)
	if err != nil {
		a.t.Error(err)
	}
	if err != nil || !found {
		return nil
	}
	d, err := ev.Document()
	if err != nil {
		a.t.Error(err)
		return nil
	}
	if d.New == nil {
		d.New = map[string]any{}
	}
	return &dataapi.Doc{Path: path, Data: d.New, Version: version, CreateTime: &ev.Time, UpdateTime: &ev.Time, Types: d.Types}
}

// put writes a document as another program does, and returns its version.
func (a *keepTypesAPI) put(path string, data map[string]any, types map[string]string) uint64 {
	a.t.Helper()
	body, err := json.Marshal(map[string]any{"writes": []dataapi.BatchWrite{{Op: "set", Path: path, Data: data, Types: types}}})
	if err != nil {
		a.t.Fatal(err)
	}
	a.do(http.MethodPost, "/v1/batch", body)
	return a.read(path).Version
}

func (a *keepTypesAPI) do(method, path string, body []byte) {
	a.t.Helper()
	req, _ := http.NewRequestWithContext(a.t.Context(), method, a.base+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if said, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusOK {
		a.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, said)
	}
	a.since()
}

func (a *keepTypesAPI) env() []string {
	return []string{"FLYERBASE_DATA_URL=" + a.base + []string{"", "/"}[rand.IntN(2)], "FLYERBASE_TOKEN=" + a.token}
}

// run runs flyerbase data, with this on its standard input.
func (a *keepTypesAPI) run(stdin string, args ...string) lookDataRun {
	a.t.Helper()
	return changeData(a.t, stdin, a.env(), append([]string{"data"}, args...)...)
}

// wrote wants one change of the document, by one request, and that the command says so.
func (a *keepTypesAPI) wrote(r lookDataRun, asJSON bool, path string, data map[string]any, types map[string]string) {
	a.t.Helper()
	asked := a.since()
	d := a.read(path)
	if r.exit != 0 || d == nil {
		a.t.Fatalf("want the change of %q: %v", path, r)
	}
	if len(asked) != 1 {
		a.t.Errorf("want one request, not %.2000v: %v", asked, r)
	}
	a.is(r, path, data, types)
	changeDataSays(a.t, r, asJSON, path, fmt.Sprintf("%s is at version %d", onOneLine(path), d.Version), d.Version)
}

// is wants the document to have these fields and types, and no others.
func (a *keepTypesAPI) is(r lookDataRun, path string, data map[string]any, types map[string]string) {
	a.t.Helper()
	d := a.read(path)
	if d == nil {
		a.t.Fatalf("%q isn't there: %v", path, r)
	}
	got, _ := json.Marshal(d.Data)
	want, _ := json.Marshal(data)
	if !bytes.Equal(got, want) {
		a.t.Errorf("%q has the fields\n%.2000s, want\n%.2000s\nafter %.2000v", path, got, want, r)
	}
	if len(d.Types) != len(types) || len(types) > 0 && !maps.Equal(d.Types, types) {
		a.t.Errorf("%q has the types\n%q, want\n%q\nafter %.2000v", path, d.Types, types, r)
	}
}

// refused wants an error with these words, and that the document is as it was.
func (a *keepTypesAPI) refused(r lookDataRun, was *dataapi.Doc, path string, says ...string) {
	a.t.Helper()
	if r.exit != 1 || r.stdout != "" || r.stderr == "" {
		a.t.Errorf("want an error that exits with 1, and nothing on the standard output: %v", r)
	}
	for _, s := range says {
		if !strings.Contains(r.stderr, s) {
			a.t.Errorf("want an error with %q: %v", s, r)
		}
	}
	if strings.Contains(r.stderr, a.token) {
		a.t.Errorf("the command prints the token: %v", r)
	}
	keepTypesPlain(a.t, r)
	if now := a.read(path); !reflect.DeepEqual(now, was) {
		a.t.Errorf("%q has changed from %v to %v: %v", path, was, now, r)
	}
}

// keepTypesPlain wants nothing in an error that a terminal would act on.
func keepTypesPlain(t *testing.T, r lookDataRun) {
	t.Helper()
	if i := strings.IndexFunc(r.stderr, func(c rune) bool {
		return c != '\n' && c != '\t' && unicode.IsControl(c) || unicode.Is(unicode.Bidi_Control, c)
	}); i >= 0 {
		t.Errorf("the error has the character %+q: %v", []rune(r.stderr[i:])[0], r)
	}
}

// notSent wants that no request has reached the API.
func (a *keepTypesAPI) notSent(r lookDataRun) {
	a.t.Helper()
	if asked := a.since(); len(asked) > 0 {
		a.t.Errorf("this is refused before anything is sent, and still the API was asked %.2000v: %v", asked, r)
	}
}

func keepTypesTime() string {
	return time.Unix(rand.Int64N(4e9), 1000*rand.Int64N(1e6)).UTC().Format("2006-01-02T15:04:05.000000Z")
}

// keepTypesValue makes up a value of a type.
func keepTypesValue(typ string) any {
	switch typ {
	case "timestamp":
		return keepTypesTime()
	case "bytes":
		return base64.StdEncoding.EncodeToString([]byte(lookDataText()))
	case "reference":
		return lookDataWord("") + "/" + lookDataWord("a b")
	case "geopoint":
		return map[string]any{"latitude": float64(rand.IntN(180) - 90), "longitude": float64(rand.IntN(180)) + 0.5}
	}
	return []any{float64(rand.IntN(1000)), 0.5 + float64(rand.IntN(9)), "NaN", "Infinity", "-Infinity"}[rand.IntN(5)]
}

var keepTypesAll = []string{"timestamp", "bytes", "reference", "geopoint", "double"}

// keepTypesDocument makes up a document with values of all types, in other objects and lists too, and under any
// names, next to texts and numbers that look the same and have none.
func keepTypesDocument() (data map[string]any, types map[string]string) {
	data, types = lookDataAnything(), map[string]string{}
	in, deep, list := map[string]any{}, map[string]any{}, []any{lookDataText(), nil}
	outer := []string{lookDataWord("in"), lookDataWord("in there "), lookDataWord("7")}[rand.IntN(3)]
	inner := []string{lookDataWord("a.b"), lookDataWord("`"), lookDataWord(`\`), strconv.Itoa(rand.IntN(100)), lookDataWord("ü=")}[rand.IntN(5)]
	many := lookDataWord("list")
	key := func(segs ...string) string { return query.FormatTypePath(segs) }
	for i, typ := range keepTypesAll {
		name := []string{lookDataWord("f"), lookDataWord("a b"), lookDataWord("x.y"), lookDataWord("x=y"), lookDataWord("é"), strconv.Itoa(rand.IntN(1e6)), lookDataWord("q`"), lookDataWord("u,")}[rand.IntN(8)] + fmt.Sprint(i)
		data[name], types[key(name)] = keepTypesValue(typ), typ
		in[name], types[key(outer, name)] = keepTypesValue(typ), typ
		deep[name], types[key(outer, inner, name)] = keepTypesValue(typ), typ
		types[key(many, strconv.Itoa(len(list)))] = typ
		list = append(list, keepTypesValue(typ))
		plain := lookDataWord("plain")
		data[plain] = keepTypesValue(typ)
		list = append(list, keepTypesValue(typ))
	}
	in[inner] = deep
	data[outer], data[many] = in, list
	return data, types
}

func keepTypesPath() string { return lookDataWord("") + "/" + lookDataWord("") }

// keepTypesFile writes a file.
func keepTypesFile(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), lookDataWord("doc ")+".json")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// keepTypesFrom gives set a document, as a file or on the standard input.
func keepTypesFrom(t *testing.T, stdin bool, content, path string, flags ...[]string) (in string, args []string) {
	t.Helper()
	file := "-"
	if !stdin {
		file, in = keepTypesFile(t, content), "{}"
	} else {
		in = content
	}
	return in, lookDataFlags("set", path, append(flags, []string{"-document", file})...)[1:]
}

// What get -json prints, set -document writes back, to the same document and to others, with each value's type.
func TestKeepTypesThereAndBack(t *testing.T) {
	a := newKeepTypesAPI(t)
	for i := range 12 {
		data, types := keepTypesDocument()
		if i == 0 { // most documents have no types
			types = nil
		}
		path := changeDataPaths()[i%6]
		a.put(path, data, types)
		saved := a.run("", "get", path, "-json")
		if saved.exit != 0 {
			t.Fatalf("%v", saved)
		}
		a.since()
		// Meanwhile somebody else writes, and that is no reason to refuse: only -if-version is.
		other, otherTypes := keepTypesDocument()
		a.put(path, other, otherTypes)
		content := saved.stdout
		if i%3 == 1 { // as an editor leaves it
			var b bytes.Buffer
			if err := json.Indent(&b, []byte(content), " ", "\t"); err != nil {
				t.Fatal(err)
			}
			content = "\n" + strings.ReplaceAll(b.String(), "\n", "\r\n") + "\n\n"
		}
		asJSON := i%2 == 0
		for j, to := range []string{path, changeDataPaths()[(i+1)%6], path} {
			as := []string{to, "/" + to + "/"}[(i+j)%4/3] // slashes around a path don't matter
			in, args := keepTypesFrom(t, (i+j)%2 == 0, content, as, lookDataSplit(asJSON)...)
			a.wrote(a.run(in, args...), asJSON, to, data, types)
		}
		in, args := keepTypesFrom(t, true, content, path)
		before := a.read(path).Version
		if r := a.run(in, args...); r.exit != 0 || a.read(path).Version != before {
			t.Errorf("the document is as it was, so it stays at version %d: %v", before, r)
		}
		a.since()
	}
}

// One can change the file in between, and what the file says beside the fields and their types plays no part.
func TestKeepTypesChangedFile(t *testing.T) {
	a := newKeepTypesAPI(t)
	for i := range 6 {
		data, types := keepTypesDocument()
		path := keepTypesPath()
		a.put(path, data, types)
		var d map[string]any
		if err := json.Unmarshal([]byte(a.run("", "get", path, "-json").stdout), &d); err != nil {
			t.Fatal(err)
		}
		a.since()
		// Another value, a new one, one less, and one that is plain now.
		added, at := lookDataWord("added"), keepTypesTime()
		data = d["data"].(map[string]any)
		data[added], types[added] = at, "timestamp"
		dropped := 0
		for _, k := range slices.Sorted(maps.Keys(types)) {
			segs, err := query.TypePath(k)
			if err != nil {
				t.Fatal(err)
			}
			if len(segs) > 1 || k == added {
				continue
			}
			switch dropped++; dropped {
			case 1:
				delete(data, segs[0])
				delete(types, k)
			case 2:
				delete(types, k)
			case 3:
				typ := keepTypesAll[rand.IntN(len(keepTypesAll))]
				data[segs[0]], types[k] = keepTypesValue(typ), typ
			}
		}
		d["types"] = types
		for _, k := range []string{"version", "createTime", "updateTime"} {
			switch i % 4 {
			case 1:
				delete(d, k)
			case 2:
				d[k] = nil
			case 3:
				d[k] = []any{lookDataText(), -1}
			}
		}
		d["path"] = []string{path, keepTypesPath(), lookDataText()}[i%3]
		d[lookDataWord("later")] = map[string]any{"data": map[string]any{"not": "this"}, "types": map[string]any{"not": "timestamp"}}
		d["type"] = "added"                                                                             // as watch -json has it
		d["Data"], d["TYPES"], d["Path"] = map[string]any{added: 7}, map[string]any{added: "double"}, 7 // other names
		content, _ := json.Marshal(d)
		in, args := keepTypesFrom(t, i%2 == 0, string(content), path)
		a.wrote(a.run(in, args...), false, path, data, types)
	}
	// Documents without types, and without fields.
	for _, c := range []struct {
		content string
		data    map[string]any
	}{
		{`{"path": "a/b", "data": {}}`, map[string]any{}},
		{`{"path": "a/b", "data": {}, "types": {}}`, map[string]any{}},
		{`{"path": "a/b", "data": {"n": 1, "at": "2026-12-27T20:00:00.000000Z"}, "types": {}}`, map[string]any{"n": 1.0, "at": "2026-12-27T20:00:00.000000Z"}},
		{`{"types": {}, "data": {"data": {"types": {"a": "b"}}, "types": 7, "path": null}, "path": "a/b"}`, map[string]any{"data": map[string]any{"types": map[string]any{"a": "b"}}, "types": 7.0, "path": nil}},
	} {
		path := keepTypesPath()
		a.put(path, map[string]any{"old": keepTypesTime()}, map[string]string{"old": "timestamp"})
		in, args := keepTypesFrom(t, false, c.content, path)
		a.wrote(a.run(in, args...), false, path, c.data, nil)
	}
}

// -type tells set and update the types of fields.
func TestKeepTypesOfFields(t *testing.T) {
	a := newKeepTypesAPI(t)
	flags := func(types map[string]string) (flags [][]string) {
		for k, typ := range types {
			flags = append(flags, []string{"-type", k + "=" + typ})
		}
		return flags
	}
	for i := range 12 {
		data, types := keepTypesDocument()
		path := changeDataPaths()[i%6]
		content, _ := json.Marshal(data)
		asJSON, way := i%2 == 0, changeDataWays[i%3]
		some := maps.Clone(types)
		for k := range some { // from one of them to all
			if len(some) > 1 && rand.IntN(12) < i {
				delete(some, k)
			}
		}
		stdin, args := changeDataFrom(t, way, string(content), "set", path, append(flags(some), lookDataSplit(asJSON)...)...)
		a.wrote(changeData(t, stdin, a.env(), args...), asJSON, path, data, some)

		// An update says the types of what it changes, and leaves alone the others and theirs.
		a.put(path, data, types)
		change, changeTypes := map[string]any{}, map[string]string{}
		wantTypes := maps.Clone(types)
		for j, name := range slices.Sorted(maps.Keys(data)) {
			if (i+j)%2 == 0 {
				continue
			}
			for k := range wantTypes {
				if segs, _ := query.TypePath(k); segs[0] == name {
					delete(wantTypes, k)
				}
			}
			switch typ := keepTypesAll[rand.IntN(5)]; j % 5 {
			case 0:
				change[name], changeTypes[query.FormatTypePath([]string{name})] = keepTypesValue(typ), typ
			case 1:
				change[name] = map[string]any{"at it": []any{1.0, keepTypesValue(typ)}, "not": keepTypesValue(typ)}
				changeTypes[query.FormatTypePath([]string{name, "at it", "1"})] = typ
			default:
				change[name] = keepTypesValue(typ)
			}
		}
		added := lookDataWord("new.")
		change[added], changeTypes["`"+added+"`"] = keepTypesTime(), "timestamp"
		want := maps.Clone(data)
		maps.Copy(want, change)
		maps.Copy(wantTypes, changeTypes)
		content, _ = json.Marshal(change)
		stdin, args = changeDataFrom(t, way, string(content), "update", path, append(flags(changeTypes), lookDataSplit(asJSON)...)...)
		a.wrote(changeData(t, stdin, a.env(), args...), asJSON, path, want, wantTypes)
	}

	// A path can be written in more than one way, and a name with a = in it needs no more than others.
	at := keepTypesTime()
	path := keepTypesPath()
	a.wrote(a.run("", "set", path, fmt.Sprintf(`{"a": %q, "b": [1, {"c": %[1]q}], "x=y=z": %[1]q, "timestamp": %[1]q, "3": %[1]q}`, at),
		"-type", "`a`=timestamp", "-type=b.`1`.c=timestamp", "--type", "`x=y=z`=timestamp", "--type=timestamp=timestamp", "-type", "3=timestamp"),
		false, path, map[string]any{"a": at, "b": []any{1.0, map[string]any{"c": at}}, "x=y=z": at, "timestamp": at, "3": at},
		map[string]string{"a": "timestamp", "b.1.c": "timestamp", "`x=y=z`": "timestamp", "timestamp": "timestamp", "3": "timestamp"})
	// With a document, -type goes over what the file says of the field, however each writes its path, and adds to it.
	path = keepTypesPath()
	data, types, said, over := map[string]any{"b": at, "c": 1.0, "d": at}, map[string]string{"c": "double", "d": "timestamp"}, map[string]string{"`d`": "timestamp"}, [][]string{{"-type", "c=double"}}
	for range 9 {
		name := lookDataWord("f")
		data[name], types[name], said["`"+name+"`"] = "x/y", "reference", "bytes"
		over = append(over, []string{"-type", name + "=reference"})
	}
	content, _ := json.Marshal(map[string]any{"path": "a/b", "data": data, "types": said})
	in, args := keepTypesFrom(t, true, string(content), path, over...)
	a.wrote(a.run(in, args...), false, path, data, types)
	// So it does with what is in an object or a list, and one can say the same twice.
	path = keepTypesPath()
	data = map[string]any{"in": map[string]any{"a.b": at, "c": at, "7": 7.0}, "list": []any{at, map[string]any{"d": at}, at}}
	content, _ = json.Marshal(map[string]any{"path": "a/b", "data": data, "types": map[string]string{
		"in.`c`": "bytes", "`in`.`7`": "timestamp", "list.`0`": "reference", "`list`.1.`d`": "bytes", "list.2": "double"}})
	in, args = keepTypesFrom(t, true, string(content), path, []string{"-type", "in.c=timestamp"}, []string{"-type", "in.7=double"}, []string{"-type", "list.0=timestamp"},
		[]string{"-type", "list.1.d=timestamp"}, []string{"-type", "list.`2`=timestamp"}, []string{"-type", "`list`.2=timestamp"}, []string{"-type", "in.`a.b`=timestamp"}, []string{"-type", "in.`a.b`=timestamp"})
	a.wrote(a.run(in, args...), false, path, data, map[string]string{"in.c": "timestamp", "in.7": "double", "list.0": "timestamp", "list.1.d": "timestamp", "list.2": "timestamp", "in.`a.b`": "timestamp"})
	// It isn't there, so there is nothing to update.
	gone := keepTypesPath()
	a.refused(a.run("", "update", gone, fmt.Sprintf(`{"a": %q}`, at), "-type", "a=timestamp"), nil, gone, gone+" does not exist", "404")
}

// Without the new flags, a write goes as it did, and what it names is plain JSON.
func TestKeepTypesAsBefore(t *testing.T) {
	a := newKeepTypesAPI(t)
	path, at := keepTypesPath(), keepTypesTime()
	a.wrote(a.run("", "set", path, fmt.Sprintf(`{"a": %q, "b": %[1]q}`, at), "-type", "a=timestamp", "-type", "b=timestamp"), false, path,
		map[string]any{"a": at, "b": at}, map[string]string{"a": "timestamp", "b": "timestamp"})
	later := keepTypesTime()
	content := fmt.Sprintf(`{"a": %q}`, later)
	for _, c := range []struct {
		command, method string
		data            map[string]any
		types           map[string]string
	}{
		{"update", http.MethodPatch, map[string]any{"a": later, "b": at}, map[string]string{"b": "timestamp"}},
		{"set", http.MethodPut, map[string]any{"a": later}, nil},
	} {
		r := a.run("", c.command, path, content)
		asked := a.since()
		if r.exit != 0 || !slices.Equal(asked, []keepTypesAsked{{c.method, "/v1/documents/" + path, "", content}}) {
			t.Errorf("want %s with %s, not %v: %v", c.method, content, asked, r)
		}
		a.is(r, path, c.data, c.types)
	}
	// A document as get -json prints it is a JSON object like any other to -file.
	d := `{"path": "a/b", "data": {"a": 1}, "version": 3}`
	r := a.run(d, "set", path, "-file", "-")
	a.is(r, path, map[string]any{"path": "a/b", "data": map[string]any{"a": 1.0}, "version": 3.0}, nil)
}

// Only -if-version makes a write with types depend on the document's version.
func TestKeepTypesIfVersion(t *testing.T) {
	a := newKeepTypesAPI(t)
	at := keepTypesTime()
	fields, types := fmt.Sprintf(`{"at": %q}`, at), map[string]string{"at": "timestamp"}
	for i, args := range [][]string{{"set", "-document", "-"}, {"set", "-type", "at=timestamp", "-file", "-"}, {"update", "-type", "at=timestamp", "-file", "-"}} {
		in := fields
		if i == 0 {
			in = fmt.Sprintf(`{"path": "a/b", "data": %s, "types": {"at": "timestamp"}, "version": %d}`, fields, 1+rand.IntN(3))
		}
		path := keepTypesPath()
		run := func(version uint64, more ...string) lookDataRun {
			return a.run(in, slices.Concat([]string{args[0], path, "-if-version", fmt.Sprint(version)}, args[1:], more)...)
		}
		first := a.put(path, map[string]any{"at": keepTypesTime()}, types)
		a.wrote(run(first), false, path, map[string]any{"at": at}, types)
		now := a.put(path, map[string]any{"at": "later"}, nil)
		was := a.read(path)
		for _, old := range []uint64{first, now + 1, 0} {
			a.refused(run(old, slices.Concat(lookDataSplit(old == 0)...)...), was, path, fmt.Sprintf("%s is at version %d now", path, now), "nothing has changed", "409")
			// It reads the version once all writes until now are in: a read can lag behind.
			if asked := a.since(); len(asked) != 2 || asked[0].method == http.MethodGet || asked[1].method != http.MethodGet || asked[1].query != "consistency=strong" {
				t.Errorf("want one request that writes, and one that reads with consistency=strong, not %v", asked)
			}
		}
		a.do(http.MethodDelete, "/v1/documents/"+path, nil)
		a.refused(run(now), nil, path, path+" is gone", "409")
		a.since()
		if args[0] == "set" { // 0 is for a document that isn't there
			a.wrote(run(0), false, path, map[string]any{"at": at}, types)
		}
		was = a.read(path)
		if args[0] == "update" {
			a.refused(run(0), nil, path, path+" does not exist", "404")
		} else {
			a.refused(run(0), was, path, "version", "409")
		}
	}
}

// A type that isn't one, one for a field that isn't there, and a value that doesn't fit are errors that name the
// field, and nothing changes.
func TestKeepTypesThatDoNotFit(t *testing.T) {
	a := newKeepTypesAPI(t)
	path := keepTypesPath()
	a.put(path, map[string]any{"there": keepTypesTime(), "other": 1.0}, map[string]string{"there": "timestamp"})
	was := a.read(path)
	name := lookDataWord("f")
	for _, c := range []struct{ value, typ string }{
		{`"2026-12-27T20:00:00.000000Z"`, "date"}, {`"2026-12-27T20:00:00.000000Z"`, "Timestamp"}, {`"2026-12-27T20:00:00.000000Z"`, " timestamp"},
		{`1`, "number"}, {`"x"`, "string"}, {`1`, lookDataWord("")}, {`null`, "null"},
		{`"2026-12-27T20:00:00Z"`, "timestamp"}, {`"2026-12-27T20:00:00.000Z"`, "timestamp"}, {`"2026-12-27T20:00:00.000000+01:00"`, "timestamp"},
		{`"2026-12-27 20:00:00.000000Z"`, "timestamp"}, {`"2026-02-30T20:00:00.000000Z"`, "timestamp"}, {`"2026-12-27"`, "timestamp"},
		{`"soon"`, "timestamp"}, {`""`, "timestamp"}, {`1798409991`, "timestamp"}, {`null`, "timestamp"}, {`["2026-12-27T20:00:00.000000Z"]`, "timestamp"},
		{`"not base64!"`, "bytes"}, {`"aGk"`, "bytes"}, {`"_-8="`, "bytes"}, {`7`, "bytes"}, {`null`, "bytes"},
		{`"posts"`, "reference"}, {`"/posts/p1"`, "reference"}, {`"posts/p1/likes"`, "reference"}, {`"posts//p1/x"`, "reference"}, {`""`, "reference"}, {`{}`, "reference"},
		{`{"latitude": 91, "longitude": 0}`, "geopoint"}, {`{"latitude": 0, "longitude": -180.5}`, "geopoint"}, {`{"latitude": 1}`, "geopoint"},
		{`{"latitude": 1, "longitude": 2, "altitude": 3}`, "geopoint"}, {`{"latitude": "1", "longitude": "2"}`, "geopoint"}, {`[1, 2]`, "geopoint"}, {`{"lat": 1, "lng": 2}`, "geopoint"},
		{`"1.5"`, "double"}, {`"nan"`, "double"}, {`"+Infinity"`, "double"}, {`true`, "double"}, {`null`, "double"}, {`{}`, "double"},
	} {
		content := fmt.Sprintf(`{%q: %s, "good": 1}`, name, c.value)
		for _, command := range []string{"set", "update"} {
			a.refused(a.run("", command, path, content, "-type", name+"="+c.typ, "-type", "good=double"), was, path, name)
		}
		types, _ := json.Marshal(map[string]string{name: c.typ, "good": "double"})
		a.refused(a.run(fmt.Sprintf(`{"path": %q, "data": %s, "types": %s}`, path, content, types), "set", path, "-document", "-"), was, path, name)
	}
	// What is no path of a field, and one that a terminal would take for a command.
	for _, field := range []string{"", "good.", "good..x", "`good", "go od", "\x1b[31mred", "good\nposts/p1 is at version 7"} {
		types, _ := json.Marshal(map[string]string{field: "double"})
		r := a.run(fmt.Sprintf(`{"path": %q, "data": {"good": 1}, "types": %s}`, path, types), "set", path, "-document", "-")
		a.refused(r, was, path)
		if strings.ContainsRune(r.stderr, 0x1b) || strings.Count(r.stderr, "\n") != 1 {
			t.Errorf("want one line without control characters: %v", r)
		}
	}
	// Names of fields and types can have anything in them, and so can what the error says of them.
	const odd = "\x1b[31m\u009b\u202e\n\r\x07"
	for _, field := range []string{"`" + name + odd + "`", "`" + odd + name + "`", "a.`" + name + odd + "x`"} {
		types, _ := json.Marshal(map[string]string{field: "double"})
		for _, r := range []lookDataRun{
			a.run(fmt.Sprintf(`{"path": %q, "data": {"good": 1}, "types": %s}`, path, types), "set", path, "-document", "-"),
			a.run("", "set", path, `{"good": 1}`, "-type", field+"=double"), a.run("", "update", path, `{"good": 1}`, "-type", field+"=double"),
		} {
			a.refused(r, was, path, name)
			if strings.Count(r.stderr, "\n") != 1 {
				t.Errorf("want one line: %v", r)
			}
		}
		// Here the help follows the error.
		a.refused(a.run("", "set", path, `{"good": 1}`, "-type", field+"=double", "-type", field+"=bytes"), was, path)
	}
	a.refused(a.run("", "set", path, `{"good": 1}`, "-type", "good="+odd), was, path)
	a.refused(a.run(`{"path": "a/b", "data": {"good": 1}, "types": {"good": "\u001b[31m\u202e\n"}}`, "set", path, "-document", "-"), was, path, "good")
	// Fields that aren't in the content, also if the document has them.
	for _, field := range []string{lookDataWord("none"), "there", "a." + lookDataWord("none"), "list.3", "list.x", "a.b.c", "`a.b`", "A"} {
		content := `{"a": {"b": 1}, "list": [1, 2, 3], "other": 2}`
		segs, err := query.TypePath(field)
		if err != nil {
			t.Fatal(err)
		}
		last := segs[len(segs)-1]
		for _, command := range []string{"set", "update"} {
			a.refused(a.run("", command, path, content, "-type", field+"=double"), was, path, last)
			a.refused(a.run("", command, path, `{}`, "-type", field+"=double"), was, path, last)
		}
		types, _ := json.Marshal(map[string]string{field: "double"})
		a.refused(a.run(fmt.Sprintf(`{"path": %q, "data": %s, "types": %s}`, path, content, types), "set", path, "-document", "-"), was, path, last)
	}
}

// What is no document, and flags that make no sense, never reach the API.
func TestKeepTypesRefuses(t *testing.T) {
	a := newKeepTypesAPI(t)
	coll := lookDataWord("")
	path := coll + "/" + lookDataWord("")
	a.put(path, map[string]any{"a": keepTypesTime()}, map[string]string{"a": "timestamp"})
	was := a.read(path)
	line := strings.TrimSpace(a.run("", "get", path, "-json").stdout)
	fields := a.run("", "get", path).stdout
	a.since()
	for _, content := range []string{
		``, ` `, `null`, `[]`, `7`, `"x"`, `{`, `{}`, `[` + line + `]`, line + "\n" + line, line + "}", line[:len(line)-1], fields, "\xff" + line, strings.Replace(line, coll, coll+"\xff", 1),
		`{"title": "Hello"}`, `{"path": "a/b"}`, `{"path": "a/b", "version": 3}`, `{"data": {"a": 1}}`, `{"path": "a/b", "data": null}`, `{"path": "a/b", "data": []}`,
		`{"path": "a/b", "data": "x"}`, `{"path": "a/b", "data": 7}`, `{"path": 7, "data": {}}`, `{"path": null, "data": {}}`, `{"path": "", "data": {}}`,
		`{"path": "a/b", "data": {"a": 1}, "types": "a"}`, `{"path": "a/b", "data": {"a": 1}, "types": ["a"]}`, `{"path": "a/b", "data": {"a": 1}, "types": {"a": 7}}`,
		`{"path": "a/b", "data": {"a": 1}, "types": {"a": {"b": "double"}}}`, `{"path": "a/b", "data": {"a": 1}, "types": [{"a": "double"}]}`, `{"document": ` + line + `}`,
		`{"error": "not found"}`, `{"path": "a/b", "data": {"a": 1}, "types": null}`, `{"path": "a/b", "data": {"a": 1}, "types": {"a": null}}`,
		`{"path": "a/b", "data": {"a": 1, "b": 2}, "types": {"b": "double", "a": null}}`, `{"Path": "a/b", "Data": {"a": 1}}`, `{"path": "a/b", "DATA": {"a": 1}}`,
	} {
		file := keepTypesFile(t, content)
		r := a.run("", "set", path, "-document", file)
		a.refused(r, was, path, filepath.Base(file))
		a.notSent(r)
		r = a.run(content, "set", path, "-document", "-")
		a.refused(r, was, path, "standard input")
		a.notSent(r)
	}
	file, none := keepTypesFile(t, line), filepath.Join(t.TempDir(), lookDataWord("none"))
	r := a.run("", "set", path, "-document", none)
	a.refused(r, was, path, filepath.Base(none))
	a.notSent(r)
	r = a.run("", "set", path, "-document", none+"\x1b[31m\u202e\nx")
	a.refused(r, was, path, filepath.Base(none))
	a.notSent(r)
	const some = `{"a": "2026-12-27T20:00:00.000000Z"}`
	for _, args := range [][]string{
		{"set", path, "-document", ""}, {"set", path, "-document", t.TempDir()}, {"set", path, some, "-document", file}, {"set", path, "-file", file, "-document", file},
		{"set", path, some, "-document", ""}, {"set", path, "-file", file, "-document", ""}, {"set", path, "-file", "", "-document", file},
		{"set", path, "-file", "-", "-document", "-"}, {"set", path, line, "-document", file}, {"update", path, line, "-document", file}, {"set", coll, "-document", file}, {"set", "-document", file}, {"set", path, path, "-document", file},
		{"update", path, "-document", file}, {"update", path, some, "-document", file}, {"delete", path, "-document", file}, {"get", path, "-document", file},
		{"list", coll, "-document", file}, {"watch", coll, "-document", file}, {"delete", path, "-document", ""}, {"get", path, "-document="},
		{"delete", path, "-type", "a=timestamp"}, {"get", path, "-type", "a=timestamp"}, {"list", coll, "-type", "a=timestamp"}, {"watch", path, "-type", "a=timestamp"},
		{"history", path, "-type", "a=timestamp"}, {"history", path, "-document", file},
		{"set", path, "-type", "a=timestamp"}, {"update", path, "-type", "a=timestamp"},
		{"set", path, some, "-type", ""}, {"set", path, some, "-type", "a"}, {"update", path, some, "-type", "timestamp"}, {"set", path, some, "-type", "=timestamp"},
		{"update", path, some, "-type", "a="}, {"set", path, some, "-type", "="}, {"set", path, some, "-type", "a.=timestamp"}, {"set", path, some, "-type", "`a=timestamp"},
		{"update", path, some, "-type", "a b=timestamp"}, {"update", path, some, "-type", "a..b=timestamp"}, {"set", path, some, "-type", "``=timestamp"},
		{"set", path, some, "-type", "a=timestamp", "-type", "a=bytes"}, {"update", path, some, "-type", "a=bytes", "-type", "`a`=timestamp"},
		{"set", path, "-document", file, "-type", "a.b=timestamp", "-type", "a.`b`=bytes"}, {"update", path, some, "-type", "`a`.0=double", "-type", "a.`0`=bytes"},
		{"set", path, "-document", "-", "-type", "a"}, {"set", path, "-document", "-", "-type", "a..b=double"}, {"set", path, "-document", "-", "-type", "a=timestamp", "-type", "`a`=bytes"},
		{"set", path, "-type", "a=timestamp", "-file", "-", "-type", "a=bytes"}, {"update", path, "-file", "-", "-type", "=double"}, {"update", path, "-type", "a=", "-file", "-"},
		{"set", coll, "-document", "-"}, {"update", coll, "-file", "-", "-type", "a=double"}, {"set", coll + "//x", "-document", "-"}, {"update", path, "-document", "-"}, {"delete", path, "-document", "-"},
		{"set", path, "-document", "-", "-if-version", "x"}, {"set", path, "-document", "-", "-limit", "3"}, {"set", path, some, "-document", "-"},
		{"set", path, "-document", file, "-if-version", "x"}, {"set", path, "-document", file, "-where", "a == 1"},
	} {
		// Nobody who makes such a mistake is left waiting for the standard input.
		in, out, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		late := time.AfterFunc(10*time.Second, func() { _ = out.Close() })
		stdin := os.Stdin
		os.Stdin = in
		r := lookData(t, a.env(), append([]string{"data"}, args...)...)
		os.Stdin = stdin
		if !late.Stop() {
			t.Errorf("the command waits for the standard input: %v", r)
		}
		_, _ = out.Close(), in.Close()
		a.refused(r, was, path)
		a.notSent(r)
	}
}

// A number stays what it is, to the last digit, and so does what a person writes in the file.
func TestKeepTypesNumbers(t *testing.T) {
	a := newKeepTypesAPI(t)
	path := keepTypesPath()
	a.put(path, map[string]any{}, nil)
	for _, number := range []string{fmt.Sprintf("1234567890123%06d", rand.IntN(1e6)), fmt.Sprintf("0.12345678901234567%04d", 1+rand.IntN(9000)), "-3.1400", "18446744073709551615", "1.0"} {
		fields := fmt.Sprintf(`{"n": %s, "in": [{"side": %[1]s}]}`, number)
		for i, args := range [][]string{
			{"set", path, "-document", "-"}, {"set", path, "-document", "-"}, {"set", path, "-document", "-"}, {"set", path, "-file", "-", "-type", "n=double"}, {"update", path, "-file", "-", "-type", "n=double"}, {"update", path, fields, "-type", "in.0.side=double"},
		} {
			in := fields
			if i < 3 { // with types, with none and without
				in = `{"path": "a/b", "data": ` + fields + []string{`, "types": {"n": "double"}`, `, "types": {}`, ``}[i] + `, "version": 7}`
			}
			r := a.run(in, args...)
			asked := a.since()
			if r.exit != 0 || len(asked) != 1 || len(lookDataNumber(number).FindAllString(asked[0].body, -1)) != 2 {
				t.Errorf("want one request with the number %s twice, not %v: %v", number, asked, r)
			}
		}
	}
}

// Whatever the API says to a write with types, the command says what it was, as to any other write.
func TestKeepTypesSaysWhatTheAPIAnswered(t *testing.T) {
	a := newKeepTypesAPI(t)
	locked := "locked/" + lookDataWord("")
	writes := func(path string) [][]string {
		return [][]string{
			{"set", path, "-document", "-"}, {"set", path, `{"at": "2026-12-27T20:00:00.000000Z"}`, "-type", "at=timestamp"},
			{"update", path, `{"at": "2026-12-27T20:00:00.000000Z"}`, "-type", "at=timestamp", "-json"},
		}
	}
	const in = `{"path": "a/b", "data": {"at": "2026-12-27T20:00:00.000000Z"}, "types": {"at": "timestamp"}}`
	for _, args := range writes(locked)[:2] {
		a.refused(a.run(in, args...), nil, locked, "may not change "+locked, "403")
	}
	// A path can have anything in it too.
	odd := lookDataWord("") + "/\x1b[31m\u202e" + lookDataWord("")
	r := a.run(in, writes(odd)[2]...)
	a.refused(r, nil, odd, "404", "does not exist")
	if strings.Count(r.stderr, "\n") != 1 {
		t.Errorf("want one line: %v", r)
	}
	path, why := keepTypesPath(), lookDataWord("because ")
	version := uint64(1<<53 + 1 + 2*rand.IntN(1e6)) // which no float64 can be
	result := fmt.Sprintf(`{"path": %q, "version": %d, "eventId": "<e>", "rulesetRevision": "r", "updateTime": "2026-12-02T03:04:05.123456Z"}`, path, version)
	answer := ""
	status := http.StatusOK
	a.answers(func(w http.ResponseWriter, _ *http.Request) bool {
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
		return true
	})
	answer = `{"transactionId": "t", "writes": [` + result + `]}`
	for i, args := range writes(path) {
		r := a.run(in, args...)
		if r.exit != 0 || i < 2 && r.stdout != fmt.Sprintf("%s is at version %d\n", path, version) || i == 2 && (strings.Count(r.stdout, "\n") != 1 ||
			!strings.Contains(r.stdout, fmt.Sprint(version)) || !strings.Contains(r.stdout, `"<e>"`) || lookDataObject(t, r, r.stdout)["path"] != path) {
			t.Errorf("want what the API says of the document, at version %d: %v", version, r)
		}
	}
	for _, c := range []struct {
		status int
		answer string
		says   []string
	}{
		{400, `{"error": "` + why + " " + a.token + `"}`, []string{"400", why}}, {401, `{"error": "` + why + `"}`, []string{"401", why}},
		{403, `{"error": "` + why + `"}`, []string{"403", why, "may not change " + path}}, {404, `{"error": "` + why + `"}`, []string{"404", why, path + " does not exist"}},
		{409, `{"error": "` + why + `"}`, []string{"409", why}}, {400, `{"error": "` + why + `\u001b[2J\u009b\u202e\n\r\nposts/p1 is at version 7"}`, []string{"400", why}},
		{403, `{"error": "` + why + `\u001b[2J\n"}`, []string{"403", why}}, {404, `{"error": "` + why + `\u001b[2J\n"}`, []string{"404", why}}, {503, `{"error": "` + why + `\u001b[2J\n"}`, []string{"503", why}},
		{500, `<html>` + a.token, []string{"500"}}, {503, `{"error": "` + why + `"}`, []string{"503", why}},
		{504, `{"error": "` + why + `", "outcome": "unknown"}`, []string{"504", why}}, {307, ``, []string{"307"}}, {201, answer, []string{"201"}},
		{200, `<html>Hello</html>`, []string{"may have changed"}}, {200, ``, []string{"may have changed"}}, {200, `{}`, []string{"may have changed"}}, {200, `null`, []string{"may have changed"}},
		{200, `{"transactionId": "t", "writes": []}`, []string{"may have changed"}}, {200, `{"transactionId": "t", "writes": [{}]}`, []string{"may have changed"}},
		{200, `{"transactionId": "t", "writes": [null]}`, []string{"may have changed"}}, {200, `{"transactionId": "t", "writes": [{"path": "` + path + `", "version": "7"}]}`, []string{"may have changed"}},
		{0, ``, []string{"may have changed", a.Listener.Addr().String()}},
	} {
		status, answer = c.status, c.answer
		for _, args := range writes(path) {
			a.since()
			r := a.run(in, args...)
			asked := a.since()
			a.refused(r, nil, path, c.says...)
			if len(asked) != 1 {
				t.Errorf("a change is sent once, and not %d times: %v", len(asked), r)
			}
			if strings.Count(r.stderr, "\n") != 1 || c.status >= 400 && c.status < 500 && strings.Contains(r.stderr, "may have changed") {
				t.Errorf("want one line, and nothing of a change that can't have been: %v", r)
			}
		}
	}
	// Nobody may read where the document is now, so what the refusal says has to do.
	for _, c := range []struct{ answer, says string }{
		{fmt.Sprintf(`{"error": %q, "version": %d}`, why, version), fmt.Sprintf("%s has moved on to version %d", path, version)}, {`{"error": "` + why + `"}`, path + " has moved on"},
	} {
		a.answers(func(w http.ResponseWriter, r *http.Request) bool {
			w.WriteHeader(map[bool]int{true: http.StatusForbidden, false: http.StatusConflict}[r.Method == http.MethodGet])
			_, _ = io.WriteString(w, c.answer)
			return true
		})
		for _, args := range writes(path) {
			a.refused(a.run(in, append(args, "-if-version", "3")...), nil, path, c.says, "nothing has changed", "409", why)
		}
	}
	// Where nobody answers, nothing was sent.
	a.Close()
	for _, args := range writes(path) {
		if r := a.run(in, args...); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, a.Listener.Addr().String()) || strings.Contains(r.stderr, "may have changed") {
			t.Errorf("want an error that the API can't be reached, and not that the document may have changed: %v", r)
		}
	}
}

// The help and the docs name the flags.
func TestKeepTypesDocs(t *testing.T) {
	docs, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	_, shown, _ := strings.Cut(string(docs), "\n## From a terminal\n")
	shown, _, _ = strings.Cut(shown, "\n## ")
	for name, s := range map[string]string{"flyerbase data -h": changeDataHelp(t), "docs/data-api.md, under \"From a terminal\",": shown} {
		for _, w := range []string{`-document[ =][^\s-]`, `-type\b`, `-document -(?:\W|$)`} {
			if !regexp.MustCompile(`(?:^|[^\w-])` + w).MatchString(s) {
				t.Errorf("%s doesn't have %q", name, w)
			}
		}
	}
	if !regexp.MustCompile(`data set \S+ -document \S+`).MatchString(shown) || !regexp.MustCompile(`-type '[^' ]+=timestamp'`).MatchString(shown) {
		t.Error("docs/data-api.md doesn't show under \"From a terminal\" how to write a document from a file, or a field with its type")
	}
}

// TestKeepTypesDemo shows a date that is kept.
func TestKeepTypesDemo(t *testing.T) {
	a := newKeepTypesAPI(t)
	t.Chdir(t.TempDir())
	times := regexp.MustCompile(`"(create|update)Time":"[^"]*",?`)
	show := func(line string, exit int, args ...string) lookDataRun {
		r := a.run("", args...)
		fmt.Printf("$ flyerbase data %s\n%s", line, strings.ReplaceAll(times.ReplaceAllString(r.stdout, "")+r.stderr, ",}", "}"))
		if r.exit != exit {
			t.Errorf("want the exit status %d: %v", exit, r)
		}
		return r
	}
	const content = `{"title": "Jazz night", "startsAt": "2026-12-31T20:00:00.000000Z"}`
	show(`set posts/p1 '`+content+`' -type 'startsAt=timestamp'`, 0, "set", "posts/p1", content, "-type", "startsAt=timestamp")
	saved := show("get posts/p1 -json > p1.json", 0, "get", "posts/p1", "-json")
	if err := os.WriteFile("p1.json", []byte(saved.stdout), 0o600); err != nil {
		t.Fatal(err)
	}
	show("set posts/p2 -document p1.json", 0, "set", "posts/p2", "-document", "p1.json")
	if got := show("get posts/p2 -json", 0, "get", "posts/p2", "-json"); !strings.Contains(got.stdout, `"types":{"startsAt":"timestamp"}`) {
		t.Errorf("want the date to be one still: %v", got)
	}
	const soon = `{"startsAt": "soon"}`
	was := a.read("posts/p2")
	a.refused(show(`update posts/p2 '`+soon+`' -type 'startsAt=timestamp'`, 1, "update", "posts/p2", soon, "-type", "startsAt=timestamp"), was, "posts/p2", "startsAt")
}
