package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// These tests go on from those of flyerbase data set, in data_types_test.go, and use its Data API, which has a log of its
// own in this process.

// loadDataDoc is a document in a file, and what is there once it is loaded.
type loadDataDoc struct {
	path  string
	data  map[string]any
	types map[string]string
}

// newLoadDataDocs makes up so many, in some collections, one of them inside a document.
func newLoadDataDocs(n int) (docs []loadDataDoc) {
	collections := []string{lookDataWord("a"), lookDataWord("B"), lookDataWord("c") + "/" + lookDataWord("d 1") + "/" + lookDataWord("e")}
	for i := range n {
		d := loadDataDoc{path: collections[rand.IntN(3)] + "/" + lookDataWord(fmt.Sprint(i, "-")), data: map[string]any{"n": float64(i)}}
		if i%50 == 0 {
			d.data, d.types = keepTypesDocument()
		}
		docs = append(docs, d)
	}
	return docs
}

// line is the document as list -json prints one: also with what isn't written.
func (d loadDataDoc) line(t *testing.T) string {
	t.Helper()
	doc := map[string]any{"path": d.path, "data": d.data, "version": rand.IntN(1e6), "createTime": keepTypesTime(), "updateTime": keepTypesTime()}
	if len(d.types) > 0 {
		doc["types"] = d.types
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func loadDataLines(t *testing.T, docs []loadDataDoc) string {
	t.Helper()
	var b strings.Builder
	for _, d := range docs {
		b.WriteString(d.line(t) + "\n")
	}
	return b.String()
}

// load runs flyerbase data load, with these lines in a file or on the standard input.
func (a *keepTypesAPI) load(content string, flags ...[]string) lookDataRun {
	a.t.Helper()
	if rand.IntN(2) == 0 {
		return a.run(content, lookDataFlags("load", "-", flags...)[1:]...)
	}
	return a.run("{}", lookDataFlags("load", keepTypesFile(a.t, content), flags...)[1:]...)
}

// loaded wants that this many were written and skipped, and that the command says just that.
func (a *keepTypesAPI) loaded(r lookDataRun, written, skipped int) {
	a.t.Helper()
	if want := fmt.Sprintf("%d written, %d skipped\n", written, skipped); r.exit != 0 || r.stdout != want {
		a.t.Fatalf("want %q: %.3000v", want, r)
	}
}

// batches are the requests since the last time: batches only, with no more writes and bytes than the API takes, and no
// document twice.
func (a *keepTypesAPI) batches() (sizes []int) {
	a.t.Helper()
	for _, q := range a.since() {
		var b struct {
			Writes []struct{ Path string }
		}
		if q.method != http.MethodPost || !strings.HasSuffix(q.path, "/v1/batch") || json.Unmarshal([]byte(q.body), &b) != nil {
			a.t.Errorf("the command asks the API %s %s %.300s, want only batches", q.method, q.path, q.body)
			continue
		}
		if len(b.Writes) > 500 || len(q.body) > 10<<20 {
			a.t.Errorf("a batch has %d writes in %d bytes, and the API takes 500 in 10 MiB", len(b.Writes), len(q.body))
		}
		sizes = append(sizes, len(b.Writes))
	}
	return sizes
}

// all wants these documents to be there, the later one if there are two at a path.
func (a *keepTypesAPI) all(r lookDataRun, docs []loadDataDoc) {
	a.t.Helper()
	last := map[string]loadDataDoc{}
	for _, d := range docs {
		last[d.path] = d
	}
	for _, d := range last {
		a.is(r, d.path, d.data, d.types)
	}
}

// What list -json prints of one database, load writes to another, with all types, many documents at a time.
func TestLoadDataThereAndBack(t *testing.T) {
	docs := newLoadDataDocs(1003)
	a := newKeepTypesAPI(t)
	r := a.load(loadDataLines(t, docs))
	a.loaded(r, len(docs), 0)
	if sizes := a.batches(); len(sizes) > 6 {
		t.Errorf("%d documents came in batches of %v, want about 500 in each", len(docs), sizes)
	}
	a.all(r, docs)

	// Through list itself, and as a program.
	from := newLookDataAPI(t, "")
	coll := lookDataWord("posts")
	var few []loadDataDoc
	for range 40 {
		d := loadDataDoc{path: coll + "/" + lookDataWord("x"), data: map[string]any{"title": lookDataText()}}
		few = append(few, d)
		from.docs = append(from.docs, lookDataDoc(d.path, d.data))
	}
	saved := lookData(t, from.env(), "data", "list", coll, "-json")
	if saved.exit != 0 || strings.Count(saved.stdout, "\n") != len(few) {
		t.Fatalf("list: %v", saved)
	}
	r = lookDataProgram(t, a.env(), "data", "load", keepTypesFile(t, saved.stdout))
	a.loaded(r, len(few), 0)
	a.all(r, few)
	a.batches()

	// Nothing is something too.
	for _, empty := range []string{"", "\n", " \n\r\n\t"} {
		a.loaded(a.load(empty), 0, 0)
	}
	if n := len(a.since()); n > 0 {
		t.Errorf("the API was asked %d times to write nothing", n)
	}
}

// Whatever stands around the documents, and however their lines are written.
func TestLoadDataLines(t *testing.T) {
	a := newKeepTypesAPI(t)
	for range 20 {
		var text strings.Builder
		docs := newLoadDataDocs(1 + rand.IntN(8))
		for i, d := range docs {
			for range max(0, rand.IntN(4)-1) {
				text.WriteString([]string{"\n", "  \n", "\t\r\n"}[rand.IntN(3)])
			}
			line := d.line(t)
			if rand.IntN(3) == 0 {
				line = "  " + strings.Replace(line, `{"createTime"`, `{ "extra" : [ {"path": "no/no"} ],	"createTime"`, 1) + " "
			}
			text.WriteString(line)
			if end := []string{"\n", "\r\n"}[rand.IntN(2)]; i < len(docs)-1 || rand.IntN(2) == 0 {
				text.WriteString(end)
			}
		}
		r := a.load(text.String())
		a.loaded(r, len(docs), 0)
		a.all(r, docs)
		a.batches()
	}
	// Numbers go there digit by digit, and a document without fields is one.
	r := a.load(`{"path":"num/a","data":{"big":9007199254740993,"x":1.10}}` + "\n" + `{"data":{},"path":"/num/b/"}`)
	a.loaded(r, 2, 0)
	if q := a.since(); len(q) != 1 || !regexp.MustCompile(`"big": ?9007199254740993\b`).MatchString(q[0].body) || !regexp.MustCompile(`"x": ?1\.10\b`).MatchString(q[0].body) {
		t.Errorf("the numbers aren't as in the file: %v", q)
	}
	a.is(r, "num/b", map[string]any{}, nil)
}

// A document that is there is replaced, or with -only-new left alone.
func TestLoadDataOverOthers(t *testing.T) {
	for _, onlyNew := range []bool{false, true} {
		a := newKeepTypesAPI(t)
		docs := newLoadDataDocs(540)
		was, gone, meanwhile := map[string]*dataapi.Doc{}, docs[530], docs[520]
		for _, i := range append(rand.Perm(498)[:6], 499, 500, 539) {
			data, types := keepTypesDocument()
			a.put(docs[i].path, data, types)
			was[docs[i].path] = a.read(docs[i].path)
		}
		a.put(gone.path, map[string]any{"old": true}, nil)
		a.do(http.MethodDelete, "/v1/documents/"+strings.ReplaceAll(gone.path, " ", "%20"), nil)
		// One comes to be there while the command runs.
		once := false
		a.answers(func(http.ResponseWriter, *http.Request) bool {
			if !once {
				once = true
				a.answers(nil)
				a.put(meanwhile.path, map[string]any{"by": "somebody else"}, nil)
				was[meanwhile.path] = a.read(meanwhile.path)
			}
			return false
		})
		var flags [][]string
		if onlyNew {
			flags = append(flags, []string{"-only-new"})
		}
		r := a.load(loadDataLines(t, docs), flags...)
		if !onlyNew {
			a.loaded(r, len(docs), 0)
			a.all(r, docs)
			continue
		}
		a.loaded(r, len(docs)-len(was), len(was))
		if n := len(a.batches()); n > 5*len(was)+5 {
			t.Errorf("the API was asked %d times for %d documents, %d of which are there", n, len(docs), len(was))
		}
		for _, d := range docs {
			if old := was[d.path]; old == nil {
				a.is(r, d.path, d.data, d.types)
			} else if now := a.read(d.path); !reflect.DeepEqual(now, old) {
				t.Errorf("%s was there and has changed from %v to %v", d.path, old, now)
			}
		}
		// Once more, and all are there.
		a.loaded(a.load(loadDataLines(t, docs[:60]), flags...), 0, 60)
	}
}

// Of several lines for one document the last counts, and with -only-new the first.
func TestLoadDataTwice(t *testing.T) {
	a := newKeepTypesAPI(t)
	for round := range 8 {
		docs := newLoadDataDocs(12)
		one := lookDataWord("d") + "/" + lookDataWord("")
		first := map[string]loadDataDoc{}
		for _, i := range rand.Perm(12)[:2+rand.IntN(4)] {
			docs[i].path = one
			docs[i].path = []string{"", "", "/"}[rand.IntN(3)] + one + []string{"", "", "/"}[rand.IntN(3)]
		}
		for i := range docs {
			path := strings.Trim(docs[i].path, "/")
			if _, ok := first[path]; !ok {
				first[path] = loadDataDoc{path, docs[i].data, docs[i].types}
			}
		}
		text := loadDataLines(t, docs)
		if round%2 == 0 {
			r := a.load(text)
			a.loaded(r, len(docs), 0)
			for i := range docs {
				docs[i].path = strings.Trim(docs[i].path, "/")
			}
			a.all(r, docs)
		} else {
			r := a.load(text, []string{"-only-new"})
			a.loaded(r, len(first), len(docs)-len(first))
			a.all(r, slices.Collect(maps.Values(first)))
		}
	}
	// It parts them there, and not from then on.
	a.since()
	docs := newLoadDataDocs(600)
	r := a.load(loadDataLines(t, docs) + loadDataLines(t, docs))
	a.loaded(r, 1200, 0)
	if sizes := a.batches(); len(sizes) > 6 {
		t.Errorf("600 documents, twice, came in batches of %v", sizes)
	}
}

// loadDataFeed runs load on a pipe, into which feed writes: the standard input, or a file that is a pipe.
func (a *keepTypesAPI) loadDataFeed(asFile bool, feed func(w io.Writer), flags ...[]string) lookDataRun {
	a.t.Helper()
	in, out, err := os.Pipe()
	if err != nil {
		a.t.Fatal(err)
	}
	if asFile {
		name := a.t.TempDir() + "/pipe"
		if err := syscall.Mkfifo(name, 0o600); err != nil {
			a.t.Fatal(err)
		}
		_, _ = out.Close(), in.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			w, err := os.OpenFile(name, os.O_WRONLY, 0) // waits for the command
			if err != nil {
				a.t.Error(err)
				return
			}
			defer func() { _ = w.Close() }()
			feed(w)
		}()
		r := a.run("{}", lookDataFlags("load", name, flags...)[1:]...)
		if r, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil { // if it never opened it
			_ = r.Close()
		}
		<-done
		return r
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = out.Close() }()
		feed(out)
	}()
	was := os.Stdin
	os.Stdin = in
	r := lookData(a.t, a.env(), append([]string{"data"}, lookDataFlags("load", "-", flags...)[1:]...)...)
	os.Stdin = was
	_ = in.Close()
	<-done
	return r
}

// The documents are written while the file is read, and it can be larger than the memory.
func TestLoadDataAsItComes(t *testing.T) {
	a := newKeepTypesAPI(t)
	for _, asFile := range []bool{false, true} {
		docs := newLoadDataDocs(1700)
		r := a.loadDataFeed(asFile, func(w io.Writer) {
			for i, d := range docs {
				if i == 1100 || i == 1690 { // the ones before are there, without the end of the file
					for begin := time.Now(); a.read(docs[i-1100].path) == nil; time.Sleep(5 * time.Millisecond) {
						if time.Since(begin) > 15*time.Second {
							t.Errorf("after %d documents, the first of them isn't written (from a file: %v)", i, asFile)
							return
						}
					}
				}
				if _, err := io.WriteString(w, d.line(t)+"\n"); err != nil {
					t.Error(err)
					return
				}
			}
		})
		a.loaded(r, len(docs), 0)
		a.batches()

		// A line without an end is refused, and what came before it is written.
		first := newLoadDataDocs(3)
		fed := 0
		r = a.loadDataFeed(asFile, func(w io.Writer) {
			_, _ = io.WriteString(w, loadDataLines(t, first)+`{"path": "a/b", "data": {"a": "`)
			for part := bytes.Repeat([]byte("x"), 1<<20); fed < 200; fed++ {
				if _, err := w.Write(part); err != nil {
					return
				}
			}
		})
		if a.stopped(r, 4, "line 4"); fed > 40 {
			t.Errorf("the command read more than %d MiB of one line", fed)
		}
		a.all(r, first)
		a.batches()
	}
}

// loadDataPad makes a line longer, up to so many bytes, with something that nobody writes.
func loadDataPad(line string, size int) string {
	const more = `{"extra":"",`
	return more[:10] + strings.Repeat("x", size-len(line)-len(more)+1) + more[10:] + line[1:]
}

// Large documents make smaller batches.
func TestLoadDataLarge(t *testing.T) {
	a := newKeepTypesAPI(t)
	var docs []loadDataDoc
	for i := range 21 {
		docs = append(docs, loadDataDoc{path: fmt.Sprintf("large/%d", i), data: map[string]any{"text": strings.Repeat(lookDataWord("<"), 700_000/12)}})
	}
	r := a.load(loadDataLines(t, docs))
	a.loaded(r, len(docs), 0)
	if sizes := a.batches(); len(sizes) > 4 {
		t.Errorf("%d documents of 700 kB came in batches of %v", len(docs), sizes)
	}
	a.all(r, docs)

	// A line has up to 16 MiB, and what isn't written of it counts too.
	docs = newLoadDataDocs(3)
	long := loadDataPad(docs[1].line(t), 16<<20-1)
	text := docs[0].line(t) + "\n" + long + "\n" + docs[2].line(t)
	r = a.load(text)
	a.loaded(r, 3, 0)
	a.all(r, docs)
	docs = newLoadDataDocs(3)
	text = docs[0].line(t) + "\n" + loadDataPad(docs[1].line(t), 16<<20+1) + "\n" + docs[2].line(t)
	r = a.load(text)
	a.stopped(r, 2, "line 2")
	if a.read(docs[0].path) == nil || a.read(docs[1].path) != nil || a.read(docs[2].path) != nil {
		t.Errorf("want only the document before the line that is too long: %.3000v", r)
	}
	// Nobody looks at it before -from-line.
	r = a.load(text, []string{"-from-line", "3"})
	a.loaded(r, 1, 0)
	a.all(r, docs[2:])
	// One that is too large for a request by itself.
	docs = newLoadDataDocs(2)
	r = a.load(docs[0].line(t) + "\n" + `{"path": "large/one", "data": {"text": "` + strings.Repeat("y", 11<<20) + `"}}` + "\n" + docs[1].line(t))
	a.stopped(r, 2)
	if a.read(docs[0].path) == nil || a.read(docs[1].path) != nil {
		t.Errorf("want only the document before the one that is too large: %.3000v", r)
	}
	a.since()
}

// stopped wants an error that says these things, and to go on with a line.
func (a *keepTypesAPI) stopped(r lookDataRun, line int, says ...string) {
	a.t.Helper()
	if r.exit != 1 || r.stdout != "" || strings.Contains(r.stderr, a.token) {
		a.t.Errorf("want an error that exits with 1, nothing on the standard output, and never the token: %.3000v", r)
	}
	if got := loadDataNext(a.t, r); got != line {
		a.t.Errorf("want an error that says to go on with -from-line %d: %.3000v", line, r)
	}
	for _, s := range says {
		if !strings.Contains(r.stderr, s) {
			a.t.Errorf("want an error with %q: %.3000v", s, r)
		}
	}
	keepTypesPlain(a.t, r)
	if strings.Count(r.stderr, "\n") != 1 || !strings.HasSuffix(r.stderr, "\n") {
		a.t.Errorf("want the error on one line: %.3000v", r)
	}
}

var loadDataFrom = regexp.MustCompile(`go on with -from-line (\d+)\b`)

// loadDataNext is the line with which an error says to go on.
func loadDataNext(t *testing.T, r lookDataRun) int {
	t.Helper()
	m := loadDataFrom.FindAllStringSubmatch(r.stderr, -1)
	if len(m) != 1 {
		t.Fatalf("want an error that says once to go on with -from-line N: %.3000v", r)
	}
	n, _ := strconv.Atoi(m[0][1])
	return n
}

// If the API refuses one, everything before the line that the error names is written, and nothing after it. From there
// it goes on, once the file is right.
func TestLoadDataRefusedInTheMiddle(t *testing.T) {
	type wrongDoc struct {
		doc  loadDataDoc
		says string
	}
	for i, wrong := range []wrongDoc{
		{loadDataDoc{path: "locked/" + lookDataWord(""), data: map[string]any{}}, "permission denied"},
		{loadDataDoc{path: "d/" + lookDataWord(""), data: map[string]any{"a": "x"}, types: map[string]string{"a": "date"}}, "date"},
		{loadDataDoc{path: "d/" + lookDataWord(""), data: map[string]any{"a": "x"}, types: map[string]string{"a": "red\x1b[31m\u202e"}}, "red"},
		{loadDataDoc{path: "locked/" + lookDataWord(""), data: map[string]any{}}, "permission denied"},
	} {
		a := newKeepTypesAPI(t)
		var onlyNew [][]string // each comes with it and without
		if i%2 == 1 {
			onlyNew = [][]string{{"-only-new"}}
		}
		docs := newLoadDataDocs(620)
		at := []int{0, rand.IntN(620), 499, 500, 501, 619}[rand.IntN(6)]
		right := docs[at]
		docs[at] = wrong.doc
		blank := strings.Repeat("\n", rand.IntN(4)) // they count as lines
		r := a.load(blank+loadDataLines(t, docs), onlyNew...)
		next := loadDataNext(t, r)
		a.stopped(r, next, wrong.says, wrong.doc.path)
		if strings.Contains(r.stderr, "may be written") {
			t.Errorf("the API has refused it, so it is known that nothing more is written: %.3000v", r)
		}
		for i, d := range docs {
			if there, line := a.read(d.path) != nil, i+1+len(blank); there != (line < next) {
				t.Fatalf("line %d is written: %v, and the wrong one is %d: %.3000v", line, there, at+1+len(blank), r)
			}
		}
		docs[at] = right
		r = a.load(blank+loadDataLines(t, docs), append(onlyNew, []string{"-from-line", strconv.Itoa(next)})...)
		a.loaded(r, len(docs)-max(0, next-1-len(blank)), 0)
		a.all(r, docs)
	}
	// Whatever the API has against a batch, nothing in it is written, and nothing counts as skipped.
	a := newKeepTypesAPI(t)
	for i, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity, http.StatusBadRequest, http.StatusForbidden} {
		docs, word, n := newLoadDataDocs(510), lookDataWord("because "), 0
		a.answers(func(w http.ResponseWriter, _ *http.Request) bool {
			if n++; n < 2 {
				return false
			}
			changeDataReply(w, status, map[string]any{"error": word + " Bearer " + a.token})
			return true
		})
		var flags [][]string
		if i%2 == 0 {
			flags = append(flags, []string{"-only-new"})
		}
		r := a.load(loadDataLines(t, docs), flags...)
		a.answers(nil)
		next := loadDataNext(t, r)
		if a.stopped(r, next, word); strings.Contains(r.stderr, "may be written") || len(a.batches()) != 2 {
			t.Errorf("status %d is an answer, so it is known that nothing in this batch is written: %.3000v", status, r)
		}
		if next < 2 || a.read(docs[next-2].path) == nil || a.read(docs[next-1].path) != nil {
			t.Errorf("status %d: line %d isn't the first that isn't written: %.3000v", status, next, r)
		}
	}
}

// If it isn't known what became of some, the error says so, and nothing is sent again.
func TestLoadDataBreaksOff(t *testing.T) {
	broken := map[string]func(w http.ResponseWriter, r *http.Request){
		"the connection": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"a 504": func(w http.ResponseWriter, _ *http.Request) {
			changeDataReply(w, http.StatusGatewayTimeout, map[string]any{"error": "the write may have committed", "outcome": "unknown"})
		},
		"a page": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") },
		"another answer": func(w http.ResponseWriter, _ *http.Request) {
			changeDataReply(w, http.StatusOK, map[string]any{"writes": []any{}})
		},
		"as many answers that say nothing": func(w http.ResponseWriter, _ *http.Request) {
			changeDataReply(w, http.StatusOK, map[string]any{"writes": slices.Repeat([]any{map[string]any{}}, 20)})
		},
		"a 500": func(w http.ResponseWriter, _ *http.Request) {
			changeDataReply(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
		},
		"a 503": func(w http.ResponseWriter, _ *http.Request) {
			changeDataReply(w, http.StatusServiceUnavailable, map[string]any{"error": "shutting down"})
		},
		"half an answer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, `{"writes": [`)
		},
		"a gateway's 502": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
	}
	a := newKeepTypesAPI(t)
	for name, answer := range broken {
		docs := newLoadDataDocs(520)
		n := 0
		a.answers(func(w http.ResponseWriter, r *http.Request) bool {
			if n++; n < 2 {
				return false
			}
			answer(w, r)
			return true
		})
		var flags [][]string
		if rand.IntN(2) == 0 {
			flags = append(flags, []string{"-only-new"})
		}
		r := a.load(loadDataLines(t, docs), flags...)
		a.answers(nil)
		next := loadDataNext(t, r)
		a.stopped(r, next, "may be written")
		if len(a.batches()) != 2 {
			t.Errorf("%s: want the end after the second batch: %.3000v", name, r)
		}
		if next < 2 || a.read(docs[next-2].path) == nil || a.read(docs[next-1].path) != nil {
			t.Errorf("%s: line %d isn't the first that may not be written: %.3000v", name, next, r)
		}
	}
	// Nobody is there for the second batch: nothing more may be written.
	docs := newLoadDataDocs(520)
	a.answers(func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Connection", "close")
		_ = a.Listener.Close()
		return false
	})
	r := a.load(loadDataLines(t, docs))
	next := loadDataNext(t, r)
	if a.stopped(r, next, "can't reach"); strings.Contains(r.stderr, "may be written") {
		t.Errorf("the second batch wasn't sent, so nothing of it may be written: %.3000v", r)
	}
	if next < 2 || a.read(docs[next-2].path) == nil || a.read(docs[next-1].path) != nil {
		t.Errorf("line %d isn't the first that isn't written: %.3000v", next, r)
	}
	// Nor for the first.
	a.Close()
	r = a.load(loadDataLines(t, newLoadDataDocs(3)))
	a.stopped(r, 1, "can't reach")
	if strings.Contains(r.stderr, "may be written") {
		t.Errorf("nothing was sent, so nothing may be written: %v", r)
	}
}

// loadDataWrong are lines that aren't documents.
func loadDataWrong() []string {
	path := lookDataWord("a") + "/" + lookDataWord("")
	return []string{
		`{`, `{"path": "` + path + `", "data": {"a": 1}`, `[]`, `null`, `7`, `"x"`, `{}`, `{"a": 1}`, path + "\t" + `{"a": 1}`,
		`{"path": "` + path + `"}`, `{"data": {}}`, `{"path": "` + path + `", "data": null}`, `{"path": "` + path + `", "data": []}`, `{"path": 7, "data": {}}`,
		`{"path": "", "data": {}}`, `{"path": "a", "data": {}}`, `{"path": "a/b/c", "data": {}}`, `{"path": "a//b", "data": {}}`, `{"path": "a/..", "data": {}}`,
		`{"path": "` + path + `", "data": {}} {"path": "` + path + `", "data": {}}`, `{"path": "` + path + `", "data": {}},`,
		`{"path": "` + path + `", "data": {}, "types": []}`, `{"path": "` + path + `", "data": {}, "types": null}`, `{"path": "` + path + `", "data": {"a": 1}, "types": {"a": 1}}`,
		`{"path": "` + path + `", "data": {"a": 1}, "types": {"a..b": "double"}}`, "{\"path\": \"" + path + "\", \"data\": {\"a\": \"\xff\"}}", `{"Path": "` + path + `", "Data": {}}`,
		`{"path": "a/b/\u001b[31m", "data": {}}`, `{"path": "a/b", "data": {}, "types": {"x\u001b[31m\u202e": 7}}`, `{"path": "a/b", "data": {}, "types": {"\u001b..\u202e": "double"}}`,
	}
}

// A line that isn't a document ends the command with its number. All before it is written, and nothing after it.
func TestLoadDataWrongLine(t *testing.T) {
	a := newKeepTypesAPI(t)
	for i, wrong := range loadDataWrong() {
		n := rand.IntN(4)
		if i == 0 {
			n = 510
		}
		before, after := newLoadDataDocs(n), newLoadDataDocs(2)
		r := a.load(loadDataLines(t, before) + "\n" + wrong + "\n" + loadDataLines(t, after))
		if a.stopped(r, n+2, fmt.Sprintf("line %d", n+2)); strings.Contains(r.stderr, "may be written") {
			t.Errorf("it is known what is written: %.2000v", r)
		}
		a.all(r, before)
		for _, d := range after {
			if a.read(d.path) != nil {
				t.Errorf("the documents after line %d are written too: %.2000v", n+2, r)
			}
		}
		// Nobody looks at the lines before -from-line, but they count.
		r = a.load(loadDataLines(t, before)+"\n"+wrong+"\n"+loadDataLines(t, after), []string{"-from-line", strconv.Itoa(n + 3)})
		a.loaded(r, len(after), 0)
		a.all(r, after)
	}
	a.batches()
	a.loaded(a.load(loadDataLines(t, newLoadDataDocs(3)), []string{"-from-line", "9"}), 0, 0)
}

// -dry-run asks nobody, finds every wrong line and counts the documents of each collection.
func TestLoadDataDryRun(t *testing.T) {
	a := newKeepTypesAPI(t)
	for round := range 12 {
		docs := newLoadDataDocs(1 + rand.IntN(60))
		if round == 0 {
			docs = newLoadDataDocs(600)
		}
		var text strings.Builder
		in, wrong, line, from := map[string]int{}, []int{}, 0, 1
		if round%4 == 3 {
			from = 1 + rand.IntN(len(docs)+1)
		}
		for i, d := range docs {
			if rand.IntN(5) == 0 && round%3 != 0 || round == 1 && len(wrong) == 0 {
				all := loadDataWrong()
				bad := all[rand.IntN(len(all))]
				if round == 1 && len(wrong) == 0 {
					bad = loadDataPad(d.line(t), 17<<20)
				}
				text.WriteString(bad + "\n")
				if line++; line >= from {
					wrong = append(wrong, line)
				}
			}
			if rand.IntN(9) == 0 {
				text.WriteString("\n")
				line++
			}
			doc := d.line(t)
			if rand.IntN(4) == 0 { // the same document
				doc = strings.Replace(doc, `"path":"`+d.path+`"`, `"path":"/`+d.path+[]string{"", "/"}[rand.IntN(2)]+`"`, 1)
			}
			if round == 2 && i == 0 {
				doc = loadDataPad(doc, 16<<20-1)
			}
			text.WriteString(doc + "\n")
			if line++; line >= from {
				in[d.path[:strings.LastIndex(d.path, "/")]]++
			}
		}
		flags := [][]string{{"-dry-run"}}
		if from > 1 {
			flags = append(flags, []string{"-from-line", strconv.Itoa(from)})
		}
		if rand.IntN(3) == 0 {
			flags = append(flags, []string{"-only-new"})
		}
		env := [][]string{a.env(), nil, {"FLYERBASE_DATA_URL=nowhere", "FLYERBASE_TOKEN=a b"}}[rand.IntN(3)]
		stdin, file := text.String(), "-"
		if round%2 == 0 {
			stdin, file = "{}", keepTypesFile(t, text.String())
		}
		r := changeData(t, stdin, env, append([]string{"data"}, lookDataFlags("load", file, flags...)[1:]...)...)
		want := ""
		for _, c := range slices.Sorted(maps.Keys(in)) {
			want += fmt.Sprintf("%s\t%d\n", c, in[c])
		}
		if r.stdout != want || (r.exit != 0) != (len(wrong) > 0) {
			t.Errorf("want\n%sand the wrong lines %v: %.3000v", want, wrong, r)
		}
		var named []int
		for _, m := range regexp.MustCompile(`(?m)^line (\d+)\b`).FindAllStringSubmatch(r.stderr, -1) {
			n, _ := strconv.Atoi(m[1])
			named = append(named, n)
		}
		if !slices.Equal(named, wrong) && len(named)+len(wrong) > 0 {
			t.Errorf("the lines %v are named, want %v: %.3000v", named, wrong, r)
		}
		if n := strings.Count(r.stderr, "\n"); n > len(wrong)+1 {
			t.Errorf("want one line for each of the %d wrong ones, and the error at the end: %.3000v", len(wrong), r)
		}
		keepTypesPlain(t, r)
		a.notSent(r)
	}
}

// What makes no sense is refused before anything is sent.
func TestLoadDataRefuses(t *testing.T) {
	a := newKeepTypesAPI(t)
	docs := newLoadDataDocs(2)
	file := keepTypesFile(t, loadDataLines(t, docs))
	for _, args := range [][]string{
		{"load"}, {"load", file, file}, {"load", file + ".none"}, {"load", t.TempDir()}, {"load", ""},
		{"load", file, "-from-line", "0"}, {"load", file, "-from-line", "-1"}, {"load", file, "-from-line", "x"}, {"load", file, "-from-line", ""}, {"load", file, "-from-line", "1.5"},
		{"load", file, "-json"}, {"load", file, "-if-version", "1"}, {"load", file, "-type", "a=double"}, {"load", file, "-document", file}, {"load", file, "-file", file},
		{"load", file, "-where", "a == 1"}, {"load", file, "-order-by", "a"}, {"load", file, "-limit", "1"}, {"load", file, "-project", "x"}, {"load", file, "-version", "1"},
		{"load", file, "-nats", "nats://127.0.0.1:1"}, {"load", file, "-env", "x"}, {"load", file, "-database", "x"}, {"load", file, "-shards", "2"},
		{"watch", "posts", "-only-new"}, {"watch", "posts", "-from-line", "1"}, {"watch", "posts", "-dry-run"},
		{"history", "a/b", "-only-new"}, {"history", "a/b", "-from-line", "1"}, {"history", "a/b", "-dry-run"},
		{"load", file, "-dry-run", "-json"}, {"load", file + ".none", "-dry-run"},
		{"list", "posts", "-only-new"}, {"set", "a/b", "{}", "-dry-run"}, {"set", "a/b", "{}", "-only-new"}, {"get", "a/b", "-from-line", "1"}, {"delete", "a/b", "-dry-run"}, {"update", "a/b", "{}", "-only-new"},
	} {
		r := loadDataWaiting(t, a, args...)
		if r.exit != 1 || r.stdout != "" || r.stderr == "" {
			t.Errorf("want an error: %v", r)
		}
		a.notSent(r)
	}
	for _, d := range docs {
		if a.read(d.path) != nil {
			t.Errorf("%s is written", d.path)
		}
	}
	for _, flag := range [][]string{nil, {"-dry-run"}} {
		keepTypesPlain(t, a.run("", append([]string{"load", t.TempDir() + "/\x1b[31m\u202e"}, flag...)...))
	}
	// With the flags that it does take, it works.
	a.loaded(a.run("", "load", file, "-only-new", "-from-line", "2"), 1, 0)
}

// loadDataWaiting runs a command whose standard input never ends.
func loadDataWaiting(t *testing.T, a *keepTypesAPI, args ...string) lookDataRun {
	t.Helper()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	late := time.AfterFunc(10*time.Second, func() { _ = out.Close() })
	was := os.Stdin
	os.Stdin = in
	r := lookData(t, a.env(), append([]string{"data"}, args...)...)
	os.Stdin = was
	if !late.Stop() {
		t.Errorf("the command waits for the standard input, which nobody told it to read: %v", r)
	}
	_, _ = out.Close(), in.Close()
	return r
}

// The token can come from where it does for the other commands.
func TestLoadDataToken(t *testing.T) {
	a := newKeepTypesAPI(t)
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/token" || r.FormValue("refresh_token") != "my-refresh-token" {
			t.Errorf("the Auth API is asked %s %v", r.URL, r.Form)
		}
		lookDataReply(w, http.StatusOK, map[string]any{"access_token": a.token, "expires_in": 900, "refresh_token": "my-next-one"})
	}))
	defer auth.Close()
	refresh, token := keepTypesFile(t, "my-refresh-token\n"), keepTypesFile(t, a.token+"\n")
	for _, flags := range [][]string{{"-token-file", token}, {"-refresh-token-file", refresh, "-auth-url", auth.URL}} {
		docs := newLoadDataDocs(501)
		r := lookData(t, []string{"FLYERBASE_DATA_URL=http://127.0.0.1:1"}, append([]string{"data", "load", keepTypesFile(t, loadDataLines(t, docs)), "-url", a.base}, flags...)...)
		a.loaded(r, len(docs), 0)
	}
	if b, err := os.ReadFile(refresh); err != nil || strings.TrimSpace(string(b)) != "my-next-one" {
		t.Errorf("the file has the refresh token %q, %v, want the next one", b, err)
	}
}

// The help and the docs name the command and its flags.
func TestLoadDataDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	_, docs, _ := strings.Cut(string(raw), "\n## From a terminal\n")
	docs, _, _ = strings.Cut(docs, "\n## ")
	for name, text := range map[string]string{"flyerbase data -h": changeDataHelp(t), `docs/data-api.md, "From a terminal"`: docs} {
		for _, want := range []string{"flyerbase data load", "-only-new", "-from-line", "-dry-run"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s doesn't name %s", name, want)
			}
		}
	}
	for _, want := range []string{"list posts -json > posts.jsonl", "load posts.jsonl", "shards"} {
		if !strings.Contains(docs, want) {
			t.Errorf(`docs/data-api.md, "From a terminal" doesn't have %q`, want)
		}
	}
}

// TestLoadDataDemo shows a file being looked at, loaded up to a wrong line, and then from there.
func TestLoadDataDemo(t *testing.T) {
	a := newKeepTypesAPI(t)
	file := t.TempDir() + "/posts.jsonl"
	show := func(args ...string) lookDataRun {
		fmt.Printf("$ flyerbase data load posts.jsonl %s\n", strings.Join(args, " "))
		r := a.run("", append([]string{"load", file}, args...)...)
		fmt.Print(r.stdout, r.stderr)
		return r
	}
	write := func(third string) {
		text := `{"path":"posts/p1","data":{"title":"Jazz night","startsAt":"2026-12-31T20:00:00.000000Z"},"types":{"startsAt":"timestamp"},"version":41}
{"path":"posts/p2","data":{"title":"Book fair"},"version":57}
` + third + "\n"
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("$ cat posts.jsonl\n%s", text)
	}
	write(`{"path":"posts/p3","data":{"title":"Flea market"`)
	if r := show("-dry-run"); r.exit != 1 || r.stdout != "posts\t2\n" {
		t.Errorf("want two documents and an error for line 3: %v", r)
	}
	r := show()
	a.stopped(r, 3, "line 3")
	write(`{"path":"posts/p3","data":{"title":"Flea market"}}`)
	a.loaded(show("-from-line", "3"), 1, 0)
	r = show("-only-new")
	a.loaded(r, 0, 3)
	a.is(r, "posts/p1", map[string]any{"title": "Jazz night", "startsAt": "2026-12-31T20:00:00.000000Z"}, map[string]string{"startsAt": "timestamp"})
	fmt.Printf("$ flyerbase data get posts/p1 -json\n%s", a.run("", "get", "posts/p1", "-json").stdout)
}
