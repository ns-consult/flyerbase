package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// historyEnv makes this test binary the flyerbase program.
const historyEnv = "FLYERBASE_TEST_DATA_HISTORY"

func init() {
	if os.Getenv(historyEnv) != "" {
		main()
		os.Exit(0)
	}
}

// historyWord makes up a word, another one at each call.
func historyWord(begin string) string {
	b := []byte(begin)
	for range 6 + rand.IntN(6) {
		b = append(b, byte('a'+rand.IntN(26)))
	}
	return string(b)
}

// historyLog is a database's log, and the flags that lead to it.
type historyLog struct {
	t      *testing.T
	js     jetstream.JetStream
	url    string
	scope  subject.Scope
	shards int
	logs   *commitlog.Sharded
}

func newHistoryLog(t *testing.T, shards int) *historyLog {
	t.Helper()
	nc, js := testenv.NATS(t)
	h := &historyLog{t: t, js: js, url: nc.ConnectedUrl(), shards: shards,
		scope: subject.Scope{Project: historyWord("p-"), Env: historyWord("e-"), Database: historyWord("d-")}}
	h.open()
	return h
}

// open makes the log of h.scope.
func (h *historyLog) open() {
	h.t.Helper()
	logs, err := commitlog.NewSharded(h.js, h.scope, h.shards, 20*time.Second, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	h.logs = logs
	if err := logs.Ensure(h.t.Context(), 1); err != nil {
		h.t.Fatal(err)
	}
}

func (h *historyLog) flags() []string {
	f := []string{"-nats", h.url, "-project", h.scope.Project, "-env", h.scope.Env, "-database", h.scope.Database}
	if h.shards != 1 {
		f = append(f, "-shards", strconv.Itoa(h.shards))
	}
	return f
}

// historyWrite is one write to a document, and what a list has to say of it.
type historyWrite struct {
	// typ is the event's type. The rest of the event is in by, at and data.
	typ  string
	by   event.Origin
	at   time.Time
	data string

	what   string // created, changed, deleted or erased
	who    string // in a list for people
	fields []string
	shown  string // the fields in a list for people, if they aren't only joined

	version uint64 // set by write
}

// write puts it into the log, as the Data API does.
func (h *historyLog) write(path string, w historyWrite) historyWrite {
	h.t.Helper()
	v, err := h.logs.Append(h.t.Context(), path, commitlog.Any, h.event(path, &w))
	if err != nil {
		h.t.Fatal(err)
	}
	w.version = v.Encode(h.shards)
	return w
}

// event is w's event. It fills in who made it and when, if w doesn't say.
func (h *historyLog) event(path string, w *historyWrite) *event.Event {
	h.t.Helper()
	if w.by.AuthType == "" {
		id := historyWord("")
		w.by, w.who = event.Origin{AuthType: event.AuthUser, AuthID: id}, "user "+id
	}
	if w.at.IsZero() {
		w.at = historyTime()
	}
	w.by.Source = "//flyerbase/projects/" + h.scope.Project
	var data any
	if w.data != "" {
		data = json.RawMessage(w.data)
	}
	e, err := event.New(w.typ, "documents/"+path, w.by, data)
	if err != nil {
		h.t.Fatal(err)
	}
	e.Time, e.PartitionKey = w.at, path
	return e
}

// historyTime makes up a time of this year, to the microsecond.
func historyTime() time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(rand.Int64N(3e13)) * time.Microsecond)
}

func (h *historyLog) stream(path string) jetstream.Stream {
	h.t.Helper()
	sh, err := h.scope.ShardFor(path, h.shards)
	if err != nil {
		h.t.Fatal(err)
	}
	s, err := h.js.Stream(h.t.Context(), sh.Stream())
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (h *historyLog) subject(path string) string {
	h.t.Helper()
	sh, err := h.scope.ShardFor(path, h.shards)
	if err != nil {
		h.t.Fatal(err)
	}
	s, err := sh.Document(path)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// forget takes a document's changes before w out of the log, as compaction does.
func (h *historyLog) forget(path string, w historyWrite) {
	h.t.Helper()
	seq := commitlog.DecodeVersion(w.version, h.shards).Seq
	if err := h.stream(path).Purge(h.t.Context(), jetstream.WithPurgeSubject(h.subject(path)), jetstream.WithPurgeSequence(seq)); err != nil {
		h.t.Fatal(err)
	}
}

type historyRun struct {
	args           []string
	stdout, stderr string
	err            error
}

func (r historyRun) String() string {
	return fmt.Sprintf("flyerbase %q\nerror: %v\nstandard output: %.3000q\nerror output: %.3000q", r.args, r.err, r.stdout, r.stderr)
}

// historyDo calls the command. It has to be done long before a minute is over.
func historyDo(t *testing.T, args ...string) historyRun {
	t.Helper()
	r := historyRun{args: append([]string{"data"}, args...)}
	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- dataCmd(slices.Clone(args), &stdout, &stderr) }()
	select {
	case r.err = <-done:
	case <-time.After(time.Minute):
		t.Fatalf("flyerbase %q still runs after a minute", r.args)
	}
	r.stdout, r.stderr = stdout.String(), stderr.String()
	if r.err != nil && r.stdout != "" {
		t.Errorf("an error, and something is on the standard output all the same: %v", r)
	}
	return r
}

func (h *historyLog) do(args ...string) historyRun {
	h.t.Helper()
	return historyDo(h.t, append(append([]string{"history"}, h.flags()...), args...)...)
}

// lines is the list for people.
func historyLines(writes []historyWrite) string {
	var b strings.Builder
	for _, w := range writes {
		shown := w.shown
		if shown == "" {
			shown = strings.Join(w.fields, ", ")
		}
		fmt.Fprintf(&b, "%d\t%s\t%s\t%s\t%s\n", w.version, w.at.Format(time.RFC3339Nano), w.what, w.who, shown)
	}
	return b.String()
}

// historyJSON reads JSON that has to be one object on one line, and leaves its numbers as they are.
func historyJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	line, ok := strings.CutSuffix(text, "\n")
	if !ok || strings.Contains(line, "\n") || !json.Valid([]byte(line)) {
		t.Fatalf("want one JSON object on one line, got %.3000q", text)
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%v: %.3000q", err, text)
	}
	return v
}

// historyList is what -json prints, read back.
func historyList(path string, begins bool, writes []historyWrite) map[string]any {
	changes := []any{}
	for _, w := range writes {
		by := map[string]any{"type": string(w.by.AuthType)}
		if w.by.AuthID != "" {
			by["id"] = w.by.AuthID
		}
		if w.by.OnBehalfOf != "" {
			by["onBehalfOf"] = w.by.OnBehalfOf
		}
		fields := []any{}
		for _, f := range w.fields {
			fields = append(fields, f)
		}
		changes = append(changes, map[string]any{"version": json.Number(strconv.FormatUint(w.version, 10)),
			"time": w.at.Format(time.RFC3339Nano), "change": w.what, "by": by, "fields": fields})
	}
	return map[string]any{"path": path, "beginsLater": begins, "changes": changes}
}

// lists wants exactly these changes, in both forms.
func (h *historyLog) lists(path string, beginsLater bool, writes ...historyWrite) {
	h.t.Helper()
	r := h.do(path)
	if want := historyLines(writes); r.err != nil || r.stdout != want {
		h.t.Errorf("%v\nwant the lines %.3000q", r, want)
	}
	if beginsLater {
		if strings.Count(r.stderr, "\n") != 1 || !strings.Contains(r.stderr, "begins later") || !strings.Contains(r.stderr, path) {
			h.t.Errorf("%v\nwant one line on the error output that names %s and says that its list begins later", r, path)
		}
	} else if r.stderr != "" {
		h.t.Errorf("%v\nwant nothing on the error output", r)
	}
	r = h.do("-json", path)
	if r.err != nil || r.stderr != "" {
		h.t.Fatalf("%v\nwant the list as JSON, and nothing on the error output", r)
	}
	if got, want := historyJSON(h.t, r.stdout), historyList(path, beginsLater, writes); !reflect.DeepEqual(got, want) {
		h.t.Errorf("%v\ngot  %v\nwant %v", r, got, want)
	}
}

// shows wants the document as it was at w: text is what is printed for people.
func (h *historyLog) shows(path string, w historyWrite, text, types string) {
	h.t.Helper()
	version := strconv.FormatUint(w.version, 10)
	if r := h.do("-version", version, path); r.err != nil || r.stderr != "" || r.stdout != text {
		h.t.Errorf("%v\nwant %.3000q", r, text)
	}
	r := h.do(path, "-json", "-version="+version)
	if r.err != nil || r.stderr != "" {
		h.t.Fatalf("%v\nwant the document as JSON", r)
	}
	whole := `{"path":` + historyQuote(path) + `,"version":` + version + `,"updateTime":"` + w.at.Format(time.RFC3339Nano) + `","data":` + strings.ReplaceAll(text, "\n", " ")
	if types != "" {
		whole += `,"types":` + types
	}
	if got, want := historyJSON(h.t, r.stdout), historyJSON(h.t, whole+"}\n"); !reflect.DeepEqual(got, want) {
		h.t.Errorf("%v\ngot  %v\nwant %v", r, got, want)
	}
}

func historyQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// refused wants an error with each of these words, and nothing printed.
func (r historyRun) refused(t *testing.T, words ...string) {
	t.Helper()
	if r.err == nil {
		t.Errorf("%v\nwant an error", r)
		return
	}
	for _, w := range words {
		if !strings.Contains(r.err.Error(), w) {
			t.Errorf("%v\nwant %q in the error", r, w)
		}
	}
}

// A document's whole life, with other documents' changes between its own.
func TestDataHistoryLists(t *testing.T) {
	h := newHistoryLog(t, 1)
	t.Setenv("FLYERBASE_NATS_URL", "nats://127.0.0.1:1") // the flag says where the log is
	coll, id := historyWord("posts"), historyWord("")
	path := coll + "/" + id
	others := []string{coll + "/" + id + "x", coll + "/" + historyWord(""), path + "/comments/" + historyWord(""), historyWord("a") + "/" + id, coll + "/" + strings.ToUpper(id)}
	other := func() {
		for _, p := range others {
			h.write(p, historyWrite{typ: event.DocumentCreated, data: `{"new":{"other":1}}`})
		}
	}
	title, body := historyWord("title"), historyWord("Body")
	var all []historyWrite
	add := func(w historyWrite) {
		other()
		all = append(all, h.write(path, w))
	}
	add(historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{body, "a1", title},
		data: `{"new":{"a1":[],"` + title + `":"one","` + body + `":null}}`})
	// The mask names a field that stays as it is, and one that never was there.
	add(historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{body, title},
		data: `{"old":{"a1":[],"` + title + `":"one","` + body + `":null},"new":{"a1":[],"` + title + `":"two"},"updateMask":["` + title + `","a1","` + body + `","none"]}`})
	// This one has no mask, and its time is before the last one's.
	add(historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"new"}, at: all[1].at.Add(-time.Hour),
		data: `{"old":{"a1":[],"` + title + `":"two"},"new":{"a1":[],"` + title + `":"two","new":0}}`})
	add(historyWrite{typ: event.DocumentDeleted, what: "deleted", fields: []string{"a1", "new", title},
		data: `{"old":{"a1":[],"` + title + `":"two","new":0}}`})
	h.lists(path, false, all...) // one that isn't there any more
	add(historyWrite{typ: event.DocumentCreated, what: "created", fields: nil, data: `{}`})
	add(historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{title}, data: `{"new":{"` + title + `":{"in":1}}}`})
	add(historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{title}, data: `{"old":{"` + title + `":{"in":1}}}`})
	other()
	h.lists(path, false, all...)

	// Slashes around a path don't matter, and neither does where the flags are.
	want := historyLines(all)
	f := h.flags()
	for _, args := range [][]string{
		append([]string{"history", "/" + path + "/"}, f...),
		append(append(slices.Clone(f), "history"), path),
		append(append(slices.Clone(f[:4]), "history", path), f[4:]...),
	} {
		if r := historyDo(t, args...); r.err != nil || r.stdout != want || r.stderr != "" {
			t.Errorf("%v\nwant %q", r, want)
		}
	}
	// One of the others, by itself, has as many changes as there were rounds.
	r := h.do(others[2])
	if r.err != nil || strings.Count(r.stdout, "\tcreated\tuser ") != len(all)+1 || strings.Count(r.stdout, "\n") != len(all)+1 {
		t.Errorf("%v\nwant %d changes", r, len(all)+1)
	}
}

func TestDataHistorySaysWho(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	id, person, sha := historyWord(""), historyWord("u|"), historyWord("r")
	var all []historyWrite
	for i, w := range []historyWrite{
		{by: event.Origin{AuthType: event.AuthUser, AuthID: person}, who: "user " + person},
		{by: event.Origin{AuthType: event.AuthAnonymous, AuthID: id}, who: "anonymous " + id},
		{by: event.Origin{AuthType: event.AuthUnauthenticated}, who: "unauthenticated"},
		{by: event.Origin{AuthType: event.AuthWorkload, AuthID: id, FunctionRevision: sha}, who: "workload " + id},
		{by: event.Origin{AuthType: event.AuthAgent, AuthID: id, AgentRevision: sha}, who: "agent " + id},
		{by: event.Origin{AuthType: event.AuthAgent, AuthID: id, AgentRevision: sha, OnBehalfOf: person}, who: "agent " + id + " for " + person},
		{by: event.Origin{AuthType: event.AuthOperator, AuthID: id}, who: "operator " + id},
		{by: event.Origin{AuthType: event.AuthSystem}, who: "system"},
		{by: event.Origin{AuthType: event.AuthSystem, AuthID: id}, who: "system " + id},
	} {
		w.typ, w.what, w.fields = event.DocumentUpdated, "changed", []string{"n"}
		w.data = fmt.Sprintf(`{"old":{"n":%d},"new":{"n":%d}}`, i, i+1)
		if i == 0 {
			w.typ, w.what, w.data = event.DocumentCreated, "created", `{"new":{"n":1}}`
		}
		all = append(all, h.write(path, w))
	}
	h.lists(path, false, all...)
}

// Times come as the log has them, in UTC, however fine they are.
func TestDataHistorySaysWhen(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	at := historyTime().Truncate(time.Second)
	var all []historyWrite
	for i, d := range []time.Duration{0, 120 * time.Millisecond, 7 * time.Microsecond, 123456789} {
		w := historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"n"}, at: at.Add(d),
			data: fmt.Sprintf(`{"old":{"n":%d},"new":{"n":%d}}`, i, i+1)}
		if i == 0 {
			w.typ, w.what = event.DocumentCreated, "created"
		}
		if i == 2 { // another program's clock can be in another zone
			w.at = w.at.In(time.FixedZone("", 5*3600+1800))
		}
		w = h.write(path, w)
		w.at = w.at.UTC()
		all = append(all, w)
	}
	h.lists(path, false, all...)
	h.shows(path, all[2], "{\n  \"n\": 3\n}\n", "")
}

// Which fields are different is a matter of their values and types, not of how they are written.
func TestDataHistoryComparesFields(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	big := 9007199254740993 + rand.Uint64N(1e12)*2 // an odd number that no float64 holds
	docs := []struct {
		doc    string
		fields []string
	}{
		{fmt.Sprintf(`{"big":%d,"map":{"x":1,"y":[1,2]},"list":[1,2],"text":"1","flag":true,"no":null}`, big), []string{"big", "flag", "list", "map", "no", "text"}},
		{fmt.Sprintf(`{"map":{"y":[1,2],"x":1},"big":%d,"list":[1,2],"text":"1","flag":true,"no":null}`, big+1), []string{"big"}},
		{fmt.Sprintf(`{"big":%d,"map":{"x":1,"y":[2,1]},"list":[1,2],"text":"1","flag":true,"no":null}`, big+1), []string{"map"}},
		{fmt.Sprintf(`{"big":%d,"map":{"x":1,"y":[2,1]},"list":[1,2,3],"text":1,"flag":false}`, big+1), []string{"flag", "list", "no", "text"}},
		{fmt.Sprintf(`{"big":%d,"map":{"x":1,"y":[2,1],"z":null},"list":[],"text":1,"flag":0,"no":0}`, big+1), []string{"flag", "list", "map", "no"}},
		{fmt.Sprintf(`{"big":%d,"map":{"x":1,"y":[2,1],"z":null},"list":null,"text":1,"flag":"","no":0}`, big+1), []string{"flag", "list"}},
	}
	var all []historyWrite
	for i, d := range docs {
		w := historyWrite{typ: event.DocumentCreated, what: "created", fields: d.fields, data: `{"new":` + d.doc + `}`}
		if i > 0 {
			w.typ, w.what = event.DocumentUpdated, "changed"
			w.data = `{"old":` + docs[i-1].doc + `,"new":` + d.doc + `,"updateMask":["big","flag","list","map","no","text"]}`
		}
		all = append(all, h.write(path, w))
	}
	h.lists(path, false, all...)

	// Numbers of any size are the same or not to the last digit, on their own and in a value.
	digits := strconv.FormatUint(1e17+rand.Uint64N(1e17), 10)
	for _, pair := range [][2]string{{"0." + digits + "1", "0." + digits + "2"}, {digits + digits + "1", digits + digits + "2"}, {"-1." + digits + "3e-7", "-1." + digits + "4e-7"}, {"1e400", "2e400"}, {"1e-400", "2e-400"}} {
		path = historyWord("c") + "/" + historyWord("")
		doc := func(a, b, c string) string {
			return `{"alone":` + a + `,"in":{"list":[0,` + b + `]},"stays":` + c + `}`
		}
		a, b := pair[0], pair[1]
		h.lists(path, false,
			h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"alone", "in", "stays"}, data: `{"new":` + doc(a, a, a) + `}`}),
			h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"alone"}, data: `{"old":` + doc(a, a, a) + `,"new":` + doc(b, a, a) + `}`}),
			h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"in"}, data: `{"old":` + doc(b, a, a) + `,"new":` + doc(b, b, a) + `}`}),
			h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{}, data: `{"old":` + doc(b, b, a) + `,"new":` + doc(b, b, a) + `}`}))
	}

	// The key of a type can have any name in it.
	path = historyWord("c") + "/" + historyWord("")
	const odd = `{"a` + "`" + `b":{"c":1},"d\\e":1,"1":1}`
	const oddType = `"types":{"` + "`a\\\\`b`.c" + `":"double","` + "`d\\\\\\\\e`" + `":"double","1":"double"}`
	h.lists(path, false,
		h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"1", "a`b", "d\\e"}, shown: `"1", "a` + "`" + `b", "d\\e"`, data: `{"new":` + odd + `}`}),
		h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"1", "a`b", "d\\e"}, shown: `"1", "a` + "`" + `b", "d\\e"`, data: `{"old":` + odd + `,"new":` + odd + `,` + oddType + `}`}))

	// A value can stay and its type not: a text that was a time is a text now.
	path = historyWord("c") + "/" + historyWord("")
	const doc = `{"at":"2026-05-01T10:00:00Z","in":{"ref":"a/b","n":1},"n":2,"x.y":{"z":["YQ=="]}}`
	all = nil
	for i, w := range []historyWrite{
		{data: `{"new":` + doc + `,"types":{"at":"timestamp","in.ref":"reference"}}`, fields: []string{"at", "in", "n", "x.y"}, shown: `at, in, n, "x.y"`},
		{data: `{"old":` + doc + `,"new":` + doc + `,"types":{"in.ref":"reference"},"updateMask":["at"]}`, fields: []string{"at"}},
		{data: `{"old":` + doc + `,"new":` + doc + `,"updateMask":["in"]}`, fields: []string{"in"}},
		{data: `{"old":` + doc + `,"new":` + doc + `,"types":{"n":"double","in.n":"double"},"updateMask":["n","in"]}`, fields: []string{"in", "n"}},
		{data: `{"old":` + doc + `,"new":` + doc + `,"types":{"n":"double","in.n":"double","at":"bytes"},"updateMask":["at","n"]}`, fields: []string{"at"}},
		{data: `{"old":` + doc + `,"new":` + doc + `,"types":{"n":"double","in.n":"double","at":"timestamp"},"updateMask":["at","n"]}`, fields: []string{"at"}},
		{data: `{"old":` + doc + `,"new":` + doc + `,"types":{"n":"double","in.n":"double","at":"timestamp","` + "`x.y`" + `.z.0":"bytes"}}`, fields: []string{"x.y"}, shown: `"x.y"`},
	} {
		w.typ, w.what = event.DocumentUpdated, "changed"
		if i == 0 {
			w.typ, w.what = event.DocumentCreated, "created"
		}
		all = append(all, h.write(path, w))
	}
	h.lists(path, false, all...)
}

// Whoever may write a document chooses the names in it. None of them can pass for something else,
// or reach the terminal.
func TestDataHistoryOddNames(t *testing.T) {
	h := newHistoryLog(t, 1)
	coll := historyWord("c")
	const names = `"zip code":1,"a,b":1,"a, b":1,"":1,"x\ty":1,"new\nline":1,"q\"":1,"back\\":1,"<b>&":1,"größe":1,"9a":1,"a9_":1,"_":1,"a-b":1,"a.b":1,"\u001b[2J":1,"\u009b2J":1,"\u202eabc":1`
	fields := []string{"", "\u001b[2J", "9a", "<b>&", "_", "a, b", "a,b", "a-b", "a.b", "a9_", "back\\", "größe", "new\nline", "q\"", "x\ty", "zip code", "\u009b2J", "\u202eabc"}
	shown := `"", "\u001b[2J", "9a", "<b>&", _, "a, b", "a,b", "a-b", "a.b", a9_, "back\\", "größe", "new\nline", "q\"", "x\ty", "zip code", "\u009b2J", "\u202eabc"`
	word := historyWord("")
	odd := word + "\n\t\u009b\u202e\u001b[2J\\ é"
	w := historyWrite{typ: event.DocumentCreated, what: "created", fields: fields, shown: shown, data: `{"new":{` + names + `}}`,
		by:  event.Origin{AuthType: event.AuthAgent, AuthID: odd, AgentRevision: "r", OnBehalfOf: odd + "2"},
		who: "agent " + word + `\u000a\u0009\u009b\u202e\u001b[2J\ é for ` + word + `\u000a\u0009\u009b\u202e\u001b[2J\ é2`}
	for _, id := range []string{historyWord("é ~7E*>"), historyWord("a.b%2Fc?#"), historyWord("{") + "=**}", "~"} {
		path := coll + "/" + id
		h.write(coll+"/"+historyWord("x"), historyWrite{typ: event.DocumentCreated, data: `{"new":{}}`})
		h.lists(path, false, h.write(path, w))
		for _, args := range [][]string{{path}, {path, "-json"}} {
			if r := h.do(args...); r.err != nil || strings.ContainsAny(r.stdout, "\u009b\u202e\u001b") {
				t.Errorf("%v\nhas a character in it that a terminal acts on", r)
			}
		}
	}

	// The same for what the document has in it, the path and the types.
	id := historyWord("l\u009b\u202e")
	path := coll + "/" + id
	w = h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"\u0085", "t"},
		data: `{"new":{"t":"<a>&\u009b\u202e\u2028\n","\u0085":[]},"types":{"` + "`\u0085`" + `":"double"}}`})
	version := strconv.FormatUint(w.version, 10)
	const want = "{\n  \"t\": \"<a>&\\u009b\\u202e\\u2028\\n\",\n  \"\\u0085\": []\n}\n"
	if r := h.do("-version", version, path); r.err != nil || r.stdout != want {
		t.Errorf("%v\nwant %q", r, want)
	}
	next := h.write(path, historyWrite{typ: event.DocumentUpdated, data: `{"new":{"\u009b":1}}`})
	for _, version := range []string{version, strconv.FormatUint(next.version, 10)} {
		for _, args := range [][]string{{path}, {path, "-json"}, {path, "-version", version}, {path, "-json", "-version", version}, {path + "x"}, {path, "-version", "0"}} {
			r := h.do(args...)
			if (r.err != nil) != (len(args) == 1 && args[0] != path || slices.Contains(args, "0")) {
				t.Error(r)
			}
			if strings.ContainsAny(r.stdout+r.stderr, "\u009b\u202e\u0085\u2028") {
				t.Errorf("%v\nhas a character in it that a terminal acts on", r)
			}
		}
		h.forget(path, next) // the second time, the list begins later
	}
}

func TestDataHistoryVersion(t *testing.T) {
	h := newHistoryLog(t, 1)
	path, other := historyWord("c")+"/"+historyWord(""), historyWord("c")+"/"+historyWord("")
	big := fmt.Sprint(9007199254740993 + rand.Uint64N(1e12)*2)
	created := h.write(path, historyWrite{typ: event.DocumentCreated, data: `{"new":{"z":` + big + `,"a":{"y":1.50,"b":[{"c":null}]},"t":"é <&>\n"},"types":{"z":"double","t":"bytes"}}`})
	elsewhere := h.write(other, historyWrite{typ: event.DocumentCreated, data: `{"new":{"not":"yours"}}`})
	changed := h.write(path, historyWrite{typ: event.DocumentUpdated, data: `{"old":{"z":` + big + `},"new":{"now":true},"updateMask":["now"]}`})
	empty := h.write(path, historyWrite{typ: event.DocumentUpdated, data: `{"old":{"now":true},"updateMask":["now"]}`})
	deleted := h.write(path, historyWrite{typ: event.DocumentDeleted, data: `{"old":{"was":"here"}}`})
	again := h.write(path, historyWrite{typ: event.DocumentCreated, data: `{"new":{"n":-0.1e-7}}`})

	first := "{\n  \"a\": {\n    \"b\": [\n      {\n        \"c\": null\n      }\n    ],\n    \"y\": 1.50\n  },\n  \"t\": \"é <&>\\n\",\n  \"z\": " + big + "\n}\n"
	h.shows(path, created, first, `{"t":"bytes","z":"double"}`)
	h.shows(path, changed, "{\n  \"now\": true\n}\n", "")
	h.shows(path, empty, "{}\n", "")
	h.shows(path, again, "{\n  \"n\": -0.1e-7\n}\n", "")
	h.shows(other, elsewhere, "{\n  \"not\": \"yours\"\n}\n", "")

	for _, more := range [][]string{nil, {"-json"}} {
		do := func(v uint64) historyRun {
			return h.do(append([]string{"-version", strconv.FormatUint(v, 10), path}, more...)...)
		}
		do(deleted.version).refused(t, path, "deleted", strconv.FormatUint(deleted.version, 10))
		for _, v := range []uint64{0, elsewhere.version, again.version + 1, again.version + 1000, 1<<64 - 1} {
			r := do(v)
			r.refused(t, path, strconv.FormatUint(v, 10))
			if r.err != nil && strings.Contains(r.err.Error(), "was never there") {
				t.Errorf("%v\nthe document was there, only without this version", r)
			}
		}
	}
	h.forget(path, changed)
	h.do("-version", strconv.FormatUint(created.version, 10), path).refused(t, path, strconv.FormatUint(created.version, 10))
	h.shows(path, changed, "{\n  \"now\": true\n}\n", "")
	for _, args := range [][]string{{historyWord("c") + "/x", "-version", "1"}, {historyWord("c") + "/x", "-version", "1", "-json"}} {
		h.do(args...).refused(t, args[0], "was never there")
	}
}

// What is saved to a file is the document again, as it was.
func TestDataHistoryAsAProgram(t *testing.T) {
	h := newHistoryLog(t, 1)
	h.scope = subject.Scope{Project: "demo", Env: "dev", Database: "default"} // so no flag is needed
	h.open()
	path := historyWord("c") + "/" + historyWord("")
	first := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"n"}, data: `{"new":{"n":1}}`})
	second := h.write(path, historyWrite{typ: event.DocumentDeleted, what: "deleted", fields: []string{"n"}, data: `{"old":{"n":1}}`})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	at := "FLYERBASE_NATS_URL=" + h.url
	run := func(args ...string) (stdout, stderr string, exit int) {
		t.Helper()
		cmd := exec.Command(exe, append([]string{"data", "history"}, args...)...)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "FLYERBASE_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		// The rules have no say, so whose token this is and what is in it doesn't matter.
		cmd.Env = append(cmd.Env, historyEnv+"=1", "GORACE=atexit_sleep_ms=0", "TZ=Asia/Tokyo", at,
			"FLYERBASE_TOKEN=not a token", "FLYERBASE_DATA_URL=nowhere")
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return out.String(), errs.String(), cmd.ProcessState.ExitCode()
	}
	if out, errs, exit := run(path); exit != 0 || out != historyLines([]historyWrite{first, second}) || errs != "" {
		t.Errorf("exit status %d, %q, %q", exit, out, errs)
	}
	if out, errs, exit := run(path, "-version", strconv.FormatUint(first.version, 10)); exit != 0 || out != "{\n  \"n\": 1\n}\n" || errs != "" {
		t.Errorf("exit status %d, %q, %q", exit, out, errs)
	}
	// Without any address it is NATS's own. If something is there on this machine, that is left alone.
	if in, err := net.Listen("tcp", "127.0.0.1:4222"); err == nil {
		t.Cleanup(func() { _ = in.Close() })
		go func() {
			for {
				from, err := in.Accept()
				if err != nil {
					return
				}
				to, err := net.Dial("tcp", strings.TrimPrefix(h.url, "nats://"))
				if err != nil {
					_ = from.Close()
					return
				}
				go func() { _, _ = io.Copy(to, from); _ = to.Close() }()
				go func() { _, _ = io.Copy(from, to); _ = from.Close() }()
			}
		}()
		for _, empty := range []string{"NOTHING=1", "FLYERBASE_NATS_URL="} {
			at = empty
			if out, errs, exit := run(path); exit != 0 || out != historyLines([]historyWrite{first, second}) || errs != "" {
				t.Errorf("without an address: exit status %d, %q, %q, want the log at 127.0.0.1:4222", exit, out, errs)
			}
		}
		at = "FLYERBASE_NATS_URL=" + h.url
	}
	if out, errs, exit := run(path + "x"); exit != 1 || out != "" || !strings.HasPrefix(errs, "flyerbase data: ") || !strings.Contains(errs, path+"x was never there") {
		t.Errorf("exit status %d, %q, %q", exit, out, errs)
	}
}

func TestDataHistoryBeginsLater(t *testing.T) {
	h := newHistoryLog(t, 1)
	create := historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a", "b"}, data: `{"new":{"a":1,"b":2}}`}
	change := historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"b"}, data: `{"old":{"a":1,"b":2},"new":{"a":1,"b":3},"updateMask":["b","a"]}`}
	remove := historyWrite{typ: event.DocumentDeleted, what: "deleted", fields: []string{"a", "b"}, data: `{"old":{"a":1,"b":3}}`}
	erase := historyWrite{typ: event.DocumentErased, what: "erased", by: event.Origin{AuthType: event.AuthSystem, AuthID: "flyerbase-erasure"}, who: "system flyerbase-erasure"}
	begin := func(writes ...historyWrite) (string, []historyWrite) {
		path := historyWord("c") + "/" + historyWord("")
		for i, w := range writes {
			writes[i] = h.write(path, w)
		}
		return path, writes
	}

	path, all := begin(create, change, remove, create, change)
	h.lists(path, false, all...)
	h.forget(path, all[1])
	h.lists(path, true, all[1:]...)
	h.forget(path, all[2])
	h.lists(path, true, all[2:]...)
	h.forget(path, all[4])
	h.lists(path, true, all[4])

	path, all = begin(create, remove)
	h.forget(path, all[1])
	h.lists(path, true, all[1])
	h.do(path, "-version", strconv.FormatUint(all[1].version, 10)).refused(t, path, "deleted")

	// Which types the document had before the list begins isn't known, so only values tell.
	const types = `,"types":{"a":"double"}`
	path, all = begin(historyWrite{typ: create.typ, data: `{"new":{"a":1,"b":2}` + types + `}`},
		historyWrite{typ: change.typ, what: "changed", fields: []string{"b"}, data: `{"old":{"a":1,"b":2},"new":{"a":1,"b":3}` + types + `}`},
		historyWrite{typ: change.typ, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1,"b":3},"new":{"a":1,"b":3}}`})
	h.forget(path, all[1])
	h.lists(path, true, all[1:]...)

	// Erasing takes all that was before out of the log for good.
	path, all = begin(create, change, erase)
	h.lists(path, false, all...) // not yet
	for _, w := range all[:2] {
		if err := h.stream(path).SecureDeleteMsg(t.Context(), w.version); err != nil {
			t.Fatal(err)
		}
	}
	h.lists(path, true, all[2])
	h.do(path, "-version", strconv.FormatUint(all[2].version, 10)).refused(t, path, "erased", strconv.FormatUint(all[2].version, 10))
	h.do(path, "-version", strconv.FormatUint(all[0].version, 10)).refused(t, path)
	later := create
	later.at = historyTime()
	all = append(all[2:], h.write(path, later), h.write(path, change))
	h.lists(path, true, all...)
}

// Some collections have events of their own for a new document.
func TestDataHistoryOtherEvents(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := "approvals/" + historyWord("")
	for _, typ := range []string{event.ApprovalGranted, event.ApprovalDenied, event.ApprovalRequested, "dev.flyerbase." + historyWord("") + ".v1." + historyWord(""), "dev.flyerbase.document.v2.updated"} {
		path := historyWord("c") + "/" + historyWord("")
		h.lists(path, false,
			h.write(path, historyWrite{typ: typ, what: "created", fields: []string{"a", "b"}, data: `{"new":{"a":1,"b":null}}`}),
			h.write(path, historyWrite{typ: event.DocumentDeleted, what: "deleted", fields: []string{"a", "b"}, data: `{"old":{"a":1,"b":null}}`}))
	}
	first := h.write(path, historyWrite{typ: event.ApprovalGranted, what: "created", fields: []string{"decision", "n"}, data: `{"new":{"decision":"granted","n":1}}`})
	second := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"n"}, data: `{"old":{"decision":"granted","n":1},"new":{"decision":"granted","n":2}}`})
	h.lists(path, false, first, second)
	h.shows(path, first, "{\n  \"decision\": \"granted\",\n  \"n\": 1\n}\n", "")

	// A transaction that wrote another document wrote down here that it read this one.
	other := "approvals/" + historyWord("")
	w := historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"x"}, data: `{"new":{"x":1}}`}
	vs, err := h.logs.AppendBatch(t.Context(), historyWord(""), []commitlog.Write{
		{Path: other, Expect: commitlog.Any, Event: h.event(other, &w)},
	}, []commitlog.Read{{Path: path, Version: second.version}})
	if err != nil {
		t.Fatal(err)
	}
	w.version = vs[0].Seq
	h.lists(path, false, first, second)
	h.lists(other, false, w)
}

// A database that is split into shards has versions that say in which one a change is.
func TestDataHistoryShards(t *testing.T) {
	h := newHistoryLog(t, 4)
	coll := historyWord("c")
	paths := map[int]string{}
	for len(paths) < h.shards {
		p := coll + "/" + historyWord("")
		k, err := subject.ShardOf(p, h.shards)
		if err != nil {
			t.Fatal(err)
		}
		paths[k] = p
	}
	for _, p := range paths {
		for range rand.IntN(3) {
			h.write(p+"/more/"+historyWord(""), historyWrite{typ: event.DocumentCreated, data: `{"new":{}}`})
		}
	}
	for len(paths) < 2*h.shards { // and as many documents of documents
		p := paths[rand.IntN(h.shards)] + "/sub/" + historyWord("")
		k, err := subject.ShardOf(p, h.shards)
		if err != nil {
			t.Fatal(err)
		}
		paths[h.shards+k] = p
	}
	for k, p := range paths {
		k %= h.shards
		first := h.write(p, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
		second := h.write(p, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1},"new":{"a":2}}`})
		h.lists(p, false, first, second)
		h.shows(p, first, "{\n  \"a\": 1\n}\n", "")
		// The same place in another shard's log isn't a version of this document.
		wrong := second.version - uint64(k) + uint64((k+1+rand.IntN(3))%4)
		h.do(p, "-version", strconv.FormatUint(wrong, 10)).refused(t, p, strconv.FormatUint(wrong, 10))
		h.do(p, "-version", strconv.FormatUint(second.version/4, 10)).refused(t, p)
		h.forget(p, second)
		h.lists(p, true, second)
	}
	for _, n := range []string{"0", "3", "-1", "2048", "many"} {
		historyDo(t, "history", "-nats", h.url, "-shards", n, paths[0]).refused(t)
		if r := historyDo(t, "history", "-nats", "nats://127.0.0.1:1", "-shards", n, paths[0]); r.err == nil || errors.Is(r.err, nats.ErrNoServers) || strings.Contains(r.err.Error(), nats.ErrNoServers.Error()) {
			t.Errorf("%v\nwant the number of shards refused without asking anybody", r)
		}
	}
}

// Versions can be larger than what a float64 holds.
func TestDataHistoryLargeVersions(t *testing.T) {
	h := newHistoryLog(t, 1)
	h.scope.Database = historyWord("x")
	cfg := commitlog.StreamConfig(h.scope, 1)
	cfg.FirstSeq = 9007199254740993 + rand.Uint64N(1e12)*2
	if _, err := h.js.CreateStream(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	logs, err := commitlog.NewSharded(h.js, h.scope, 1, 20*time.Second, 0)
	if err != nil {
		t.Fatal(err)
	}
	h.logs = logs
	path := historyWord("c") + "/" + historyWord("")
	first := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	second := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1},"new":{"a":2}}`})
	if first.version != cfg.FirstSeq {
		t.Fatalf("the first version is %d, want %d", first.version, cfg.FirstSeq)
	}
	h.lists(path, false, first, second)
	h.shows(path, first, "{\n  \"a\": 1\n}\n", "")
}

// However many changes there are, the list has them all.
func TestDataHistoryLongList(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	n := 1100 + rand.IntN(100)
	all := []historyWrite{h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"n"}, data: `{"new":{"n":0}}`})}
	var acks []jetstream.PubAckFuture
	for i := 1; i < n; i++ {
		w := historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"n"}, data: fmt.Sprintf(`{"old":{"n":%d},"new":{"n":%d}}`, i-1, i)}
		body, err := json.Marshal(h.event(path, &w))
		if err != nil {
			t.Fatal(err)
		}
		ack, err := h.js.PublishAsync(h.subject(path), body)
		if err != nil {
			t.Fatal(err)
		}
		acks, all = append(acks, ack), append(all, w)
	}
	for i, ack := range acks {
		select {
		case a := <-ack.Ok():
			all[i+1].version = a.Sequence
		case err := <-ack.Err():
			t.Fatal(err)
		case <-time.After(time.Minute):
			t.Fatal("the log doesn't answer")
		}
	}
	h.lists(path, false, all...)
	h.shows(path, all[n-1], fmt.Sprintf("{\n  \"n\": %d\n}\n", n-1), "")
}

// Nothing in the log is different afterwards, and nothing is left there that reads it.
func TestDataHistoryOnlyReads(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	w := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	all := func() (names []string, state jetstream.StreamState) {
		t.Helper()
		l := h.js.StreamNames(t.Context())
		for n := range l.Name() {
			names = append(names, n)
		}
		if err := l.Err(); err != nil {
			t.Fatal(err)
		}
		info, err := h.stream(path).Info(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		state = info.State
		return names, state
	}
	names, state := all()
	h.lists(path, false, w)
	h.shows(path, w, "{\n  \"a\": 1\n}\n", "")
	h.do(path+"x").refused(t, path+"x was never there")
	nowhere := historyWord("n-")
	for _, c := range []struct{ flags, names []string }{
		{[]string{"-project", nowhere}, []string{nowhere, h.scope.Env, h.scope.Database}}, {[]string{"-env", nowhere}, []string{h.scope.Project, nowhere, h.scope.Database}},
		{[]string{"-database", nowhere}, []string{h.scope.Project, h.scope.Env, nowhere}}, {[]string{"-shards", "2"}, []string{h.scope.Project, h.scope.Env, h.scope.Database}},
		{[]string{"-shards", "4", "-version", strconv.FormatUint(w.version, 10), "-json"}, []string{h.scope.Project, h.scope.Env, h.scope.Database}},
	} {
		r := h.do(append(c.flags, path)...)
		r.refused(t, c.names...)
		if r.err != nil && strings.Contains(r.err.Error(), "was never there") {
			t.Errorf("%v\nthere is no such database, so nobody knows about the document", r)
		}
	}
	if n, s := all(); !slices.Equal(n, names) || !reflect.DeepEqual(s, state) {
		t.Errorf("the log was %v, %+v, and is %v, %+v", names, state, n, s)
	}
}

// What makes no sense is refused before anything is asked.
func TestDataHistoryRefuses(t *testing.T) {
	h := newHistoryLog(t, 1)
	coll := historyWord("c")
	path := coll + "/" + historyWord("")
	w := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	h.lists(path, false, w)
	for _, args := range [][]string{
		{}, {""}, {"/"}, {coll}, {path + "/more"}, {coll + "//x"}, {coll + "/."}, {coll + "/.."}, {coll + "/x/../y"}, {path, path}, {path, coll},
		{path, "-version", ""}, {path, "-version", "-1"}, {path, "-version", "1.0"}, {path, "-version", "x"}, {path, "-version", "+1"}, {path, "-version", "18446744073709551616"}, {path, "-version", "0x1"},
		{path, "-project", "Not This"}, {path, "-env", ""}, {path, "-database", "a.b"}, {path, "-database", "*"},
		{path, "-where", "a == 1"}, {path, "-order-by", "a"}, {path, "-limit", "1"}, {path, "-url", "http://localhost:1"}, {path, "-token-file", os.DevNull}, {path, "-nothing"},
		{path, "-file", os.DevNull}, {path, "-if-version", "1"}, {path, "{}"},
	} {
		// With an address where nothing listens, it would be that which is wrong.
		r := historyDo(t, append(append([]string{"history"}, h.flags()...), args...)...)
		r.refused(t)
		r = historyDo(t, append([]string{"history", "-nats", "nats://127.0.0.1:1"}, args...)...)
		r.refused(t)
		if r.err != nil && (errors.Is(r.err, nats.ErrNoServers) || strings.Contains(r.err.Error(), nats.ErrNoServers.Error())) {
			t.Errorf("%v\nwant it refused without asking anybody", r)
		}
	}
	h.do(coll).refused(t, coll, "collection")
	historyDo(t, "history", "-nats", "nats://127.0.0.1:1", path).refused(t, "nats")
	secret := historyWord("")
	r := historyDo(t, "history", "-nats", "nats://me:"+secret+"@127.0.0.1:1", path)
	r.refused(t, "nats")
	if strings.Contains(fmt.Sprint(r.err, r.stderr), secret) {
		t.Errorf("%v\nhas the password in it", r)
	}
	// The other commands ask the Data API, not the log.
	for _, args := range [][]string{{"get", path}, {"list", coll}, {"watch", coll}, {"set", path, "{}"}, {"update", path, "{}"}, {"delete", path}} {
		for _, flag := range [][]string{{"-nats", h.url}, {"-project", "demo"}, {"-env", "dev"}, {"-database", "default"}, {"-shards", "1"}, {"-version", "1"}} {
			r := historyDo(t, append(append(slices.Clone(args), "-url", "http://127.0.0.1:1"), flag...)...)
			r.refused(t, flag[0])
		}
	}
}

// historyShut is a standard output that nobody reads any more.
type historyShut struct{}

var errHistoryShut = errors.New("nobody reads this")

func (historyShut) Write([]byte) (int, error) { return 0, errHistoryShut }

func TestDataHistoryPrintsOrFails(t *testing.T) {
	h := newHistoryLog(t, 1)
	path := historyWord("c") + "/" + historyWord("")
	w := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	h.lists(path, false, w)
	for _, more := range [][]string{{}, {"-json"}, {"-version", strconv.FormatUint(w.version, 10)}, {"-json", "-version", strconv.FormatUint(w.version, 10)}} {
		args := append(append([]string{"history", path}, h.flags()...), more...)
		if err := dataCmd(args, historyShut{}, &bytes.Buffer{}); !errors.Is(err, errHistoryShut) {
			t.Errorf("%q: %v, want the error of the output", args, err)
		}
	}
	// The error output is one too, when there is something to say on it.
	next := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1},"new":{"a":2}}`})
	h.forget(path, next)
	h.lists(path, true, next)
	if err := dataCmd(append([]string{"history", path}, h.flags()...), &bytes.Buffer{}, historyShut{}); !errors.Is(err, errHistoryShut) {
		t.Errorf("the list begins later, and nobody can be told: %v, want the error of the output", err)
	}
}

// On a cluster that projects share, a log is open only to who signs in.
func TestDataHistorySignsIn(t *testing.T) {
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	public, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	h, _ := newHistoryServer(t, &server.Options{Nkeys: []*server.NkeyUser{{Nkey: public}}}, nats.Nkey(public, kp.Sign))
	path := historyWord("c") + "/" + historyWord("")
	w := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	h.do(path).refused(t, "nats")
	file := filepath.Join(t.TempDir(), "seed")
	if err := os.WriteFile(file, append(seed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLYERBASE_NATS_NKEY_FILE", file)
	h.lists(path, false, w)
	if err := os.Unsetenv("FLYERBASE_NATS_NKEY_FILE"); err != nil {
		t.Fatal(err)
	}
	h.do(path).refused(t, "nats")
	t.Setenv("FLYERBASE_NATS_NKEY", string(seed))
	h.lists(path, false, w)
	other, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	stranger, err := other.Seed()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLYERBASE_NATS_NKEY", string(stranger))
	h.do(path).refused(t, "nats")
}

// newHistoryServer is newHistoryLog on a NATS server of its own.
func newHistoryServer(t *testing.T, o *server.Options, as ...nats.Option) (*historyLog, *server.Server) {
	t.Helper()
	o.Host, o.Port, o.JetStream, o.StoreDir, o.NoLog, o.NoSigs = "127.0.0.1", -1, true, t.TempDir(), true, true
	s, err := server.NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	t.Cleanup(s.Shutdown)
	if !s.ReadyForConnections(20 * time.Second) {
		t.Fatal("nats server not ready")
	}
	nc, err := nats.Connect(s.ClientURL(), as...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	h := &historyLog{t: t, js: js, url: s.ClientURL(), shards: 1, scope: subject.Scope{Project: historyWord("p"), Env: historyWord("e"), Database: historyWord("d")}}
	h.open()
	return h, s
}

// A log has the changes of all documents, millions of them. The command fetches those of its own.
func TestDataHistoryAmongMany(t *testing.T) {
	h, s := newHistoryServer(t, &server.Options{})
	path, other := historyWord("c")+"/"+historyWord(""), historyWord("c")+"/"+historyWord("")
	const many = 3000
	crowd := func() {
		t.Helper()
		w := historyWrite{typ: event.DocumentUpdated, data: `{"new":{"text":"` + strings.Repeat("x", 1000) + `"}}`}
		body, err := json.Marshal(h.event(other, &w))
		if err != nil {
			t.Fatal(err)
		}
		var acks []jetstream.PubAckFuture
		for range many {
			ack, err := h.js.PublishAsync(h.subject(other), body)
			if err != nil {
				t.Fatal(err)
			}
			acks = append(acks, ack)
		}
		for _, ack := range acks {
			select {
			case <-ack.Ok():
			case err := <-ack.Err():
				t.Fatal(err)
			case <-time.After(time.Minute):
				t.Fatal("the log doesn't answer")
			}
		}
	}
	first := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", fields: []string{"a"}, data: `{"new":{"a":1}}`})
	crowd()
	second := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", fields: []string{"a"}, data: `{"old":{"a":1},"new":{"a":2}}`})
	crowd()
	traffic := func() (asked, bytes int64) {
		t.Helper()
		v, err := s.Varz(nil)
		if err != nil {
			t.Fatal(err)
		}
		return v.InMsgs, v.OutBytes
	}
	asked, got := traffic()
	h.lists(path, false, first, second)
	h.shows(path, first, "{\n  \"a\": 1\n}\n", "")
	h.do(path+"x").refused(t, "was never there")
	if a, g := traffic(); a-asked > many/2 || g-got > many*1000/2 {
		t.Errorf("for two changes among %d of another document, the command asks NATS %d times and gets %d bytes", 2*many, a-asked, g-got)
	}
}

func TestDataHistoryHelp(t *testing.T) {
	r := historyDo(t, "-h")
	if r.err != nil {
		t.Fatal(r)
	}
	doc, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(doc), "\n## From a terminal\n")
	if !ok {
		t.Fatal(`docs/data-api.md has no section "From a terminal"`)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range maps.All(map[string]string{"flyerbase data -h": r.stdout + r.stderr, "docs/data-api.md, From a terminal,": section}) {
		text = strings.Join(strings.Fields(text), " ")
		for _, w := range []string{"data history", "-version", "-nats", "-project", "-env", "-database", "-shards"} {
			if !strings.Contains(text, w) {
				t.Errorf("%s doesn't name %s", where, w)
			}
		}
	}
	if !strings.Contains(section, "begins later") {
		t.Error("docs/data-api.md, From a terminal, doesn't say when a list begins later")
	}
}

// The demo: a flyer that somebody changed, and what it said before.
func TestDataHistoryDemo(t *testing.T) {
	h := newHistoryLog(t, 1)
	h.scope = subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	h.open()
	t.Setenv("FLYERBASE_NATS_URL", h.url)
	at := time.Now().UTC().Truncate(time.Second)
	who := func(name string) event.Origin { return event.Origin{AuthType: event.AuthUser, AuthID: name} }
	path := "flyers/jazz-night"
	one := h.write(path, historyWrite{typ: event.DocumentCreated, what: "created", by: who("alice"), who: "user alice", at: at.Add(-50 * time.Hour), fields: []string{"price", "title"},
		data: `{"new":{"title":"Jazz night","price":10}}`})
	two := h.write(path, historyWrite{typ: event.DocumentUpdated, what: "changed", by: who("bob"), who: "user bob", at: at.Add(-26 * time.Hour), fields: []string{"price"},
		data: `{"old":{"title":"Jazz night","price":10},"new":{"title":"Jazz night","price":100},"updateMask":["price"]}`})
	three := h.write(path, historyWrite{typ: event.DocumentDeleted, what: "deleted", by: who("alice"), who: "user alice", at: at.Add(-time.Hour), fields: []string{"price", "title"},
		data: `{"old":{"title":"Jazz night","price":100}}`})
	show := func(want string, later bool, args ...string) {
		t.Helper()
		r := historyDo(t, args...)
		t.Logf("$ flyerbase %s\n%s%s", strings.Join(r.args, " "), r.stdout, r.stderr)
		if r.err != nil || r.stdout != want || strings.Contains(r.stderr, "begins later") != later {
			t.Errorf("%v\nwant %q", r, want)
		}
	}
	t.Log("Somebody's flyer is gone. What happened to it?")
	show(historyLines([]historyWrite{one, two, three}), false, "history", path)
	t.Log("What did it say at first?")
	show("{\n  \"price\": 10,\n  \"title\": \"Jazz night\"\n}\n", false, "history", path, "-version", strconv.FormatUint(one.version, 10))
	h.forget(path, two)
	t.Log("Some time later, the log no longer has the first change:")
	show(historyLines([]historyWrite{two, three}), true, "history", path)
	if ctx := context.Cause(t.Context()); ctx != nil {
		t.Fatal(ctx)
	}
}
