package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// loadLine is how long a line of a file can be.
	loadLine = 16 << 20
	// loadDocs and loadBody are how many documents, and how much in all, the
	// API takes in one request.
	loadDocs, loadBody = 500, 10 << 20
	// loadPause is how long documents that were read wait for more of them to
	// come along: on the standard input the next one can be a long way off.
	loadPause = time.Second
	// loadTimeout is for a request that has 10 MiB in it.
	loadTimeout = 5 * time.Minute
)

// dataLoad is what flyerbase data load is asked for.
type dataLoad struct {
	file    string // - is the standard input
	onlyNew bool   // leave a document alone that is there already
	dryRun  bool
	from    int // the line to begin at
}

// loadDoc is a document of the file.
type loadDoc struct {
	line  int
	path  string
	write []byte // as a batch has it
}

// loaded is the next thing that came out of the file: a document, or why a
// line isn't one, or why there is no further line. That is io.EOF at the end.
type loaded struct {
	loadDoc
	err  error
	last bool
}

// errLineTooLong is why nobody has read a line to its end.
var errLineTooLong = fmt.Errorf("it is longer than %d MiB", loadLine>>20)

// open opens the file.
func (l dataLoad) open() (io.ReadCloser, error) {
	if l.file == "-" {
		return io.NopCloser(os.Stdin), nil
	}
	f, err := os.Open(l.file)
	if err != nil {
		return nil, dataOneLine(fmt.Errorf("no documents: %w", err))
	}
	return f, nil
}

// read passes on what is in the file, line by line, until yield returns false.
// Of a line that is too long it reads the rest only when the next one is
// wanted.
func (l dataLoad) read(in io.Reader, yield func(loaded) bool) {
	r := bufio.NewReaderSize(in, 1<<16)
	var line []byte
	for n := 1; ; n++ {
		line = line[:0]
		tooLong := false
		for {
			part, err := r.ReadSlice('\n')
			ended := err == nil
			part = bytes.TrimSuffix(part, []byte("\n"))
			if n >= l.from && !tooLong {
				line = append(line, part...)
				if len(line) > loadLine {
					tooLong, line = true, nil
					if !yield(loaded{loadDoc: loadDoc{line: n}, err: errLineTooLong}) {
						return
					}
				}
			}
			if ended {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			end := loaded{loadDoc: loadDoc{line: n}, err: err, last: true}
			if errors.Is(err, io.EOF) && !tooLong && n >= l.from && !l.yield(n, line, yield) {
				return
			}
			yield(end)
			return
		}
		if n >= l.from && !tooLong && !l.yield(n, line, yield) {
			return
		}
	}
}

// yield passes on the document in a line, unless the line is empty.
func (l dataLoad) yield(n int, line []byte, yield func(loaded) bool) bool {
	if len(bytes.Trim(line, " \t\r")) == 0 {
		return true
	}
	d := loadDoc{line: n}
	doc, err := readDataDocument(line)
	if err == nil {
		d.path, err = doc.at()
	}
	if err == nil && !l.dryRun {
		op := "set"
		if l.onlyNew {
			op = "create"
		}
		d.write, err = doc.write(op, d.path)
	}
	return yield(loaded{loadDoc: d, err: err})
}

// at is where the document belongs.
func (d dataDocument) at() (string, error) {
	path, segs, ok := documentPath(d.path)
	if !ok || len(segs)%2 != 0 {
		return "", fmt.Errorf("its path %q isn't one of a document", d.path)
	}
	return path, nil
}

// write is this document as a write in the body of POST /v1/batch. Its numbers
// are those of the file, digit for digit.
func (d dataDocument) write(op, path string) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // that would make it longer
	if err := enc.Encode(struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Data  json.RawMessage `json:"data"`
		Types valueTypes      `json:"types,omitempty"`
	}{op, path, d.fields, d.types}); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// check looks at every line without asking anybody. It prints what is wrong on
// stderr, and on stdout how many documents each collection has in the file.
func (l dataLoad) check(stdout, stderr io.Writer) error {
	in, err := l.open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	docs, wrong := map[string]int{}, 0
	var failed error
	l.read(in, func(d loaded) bool {
		switch {
		case d.last && !errors.Is(d.err, io.EOF):
			failed = fmt.Errorf("line %d can't be read: %w", d.line, d.err)
		case d.last:
		case d.err != nil:
			wrong++
			_, _ = fmt.Fprintf(stderr, "line %d isn't a document: %s\n", d.line, dataOneLine(d.err))
		default:
			docs[d.path[:strings.LastIndex(d.path, "/")]]++
		}
		return true
	})
	if failed != nil {
		return dataOneLine(failed)
	}
	out := bufio.NewWriter(stdout)
	for _, c := range slices.Sorted(maps.Keys(docs)) {
		_, _ = fmt.Fprintf(out, "%s\t%d\n", onOneLine(c), docs[c])
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if wrong > 0 {
		return fmt.Errorf("not documents: %d of the lines", wrong)
	}
	return nil
}

// loadQueue has documents that wait to be written, no two with the same path,
// and no more than fit into one request.
type loadQueue struct {
	docs []loadDoc
	at   map[string]bool // their paths
	size int             // of the documents in all
	line int             // where to go on when there are none
}

const loadHead, loadTail = `{"writes":[`, `]}`

func (q *loadQueue) takes(d loadDoc) bool {
	body := len(loadHead) + q.size + len(q.docs) + len(d.write) + len(loadTail) // with a comma behind each but the last
	return len(q.docs) < loadDocs && !q.at[d.path] && body <= loadBody
}

func (q *loadQueue) add(d loadDoc) {
	q.docs = append(q.docs, d)
	q.at[d.path] = true
	q.size += len(d.write)
}

// fill adds what comes out of the file, beginning with next, until no more
// fits, or until nothing has come for a while. It returns what doesn't fit or is
// no document.
func (q *loadQueue) fill(ctx context.Context, next *loaded, lines <-chan loaded) *loaded {
	for {
		if next != nil {
			if next.err != nil || !q.takes(next.loadDoc) {
				return next
			}
			q.add(next.loadDoc)
			next = nil
		}
		var pause <-chan time.Time
		switch len(q.docs) {
		case 0:
		case loadDocs:
			return nil
		default:
			pause = time.After(loadPause)
		}
		select {
		case d := <-lines:
			next = &d
		case <-pause:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// drop takes away n documents, from the ith on.
func (q *loadQueue) drop(i, n int) {
	for _, d := range q.docs[i : i+n] {
		delete(q.at, d.path)
		q.size -= len(d.write)
		q.line = max(q.line, d.line+1)
	}
	q.docs = slices.Delete(q.docs, i, i+n)
}

// from is the first line that isn't through.
func (q *loadQueue) from() int {
	if len(q.docs) > 0 {
		return q.docs[0].line
	}
	return q.line
}

// body is a request with the first n documents.
func (q *loadQueue) body(n int) []byte {
	var b bytes.Buffer
	b.WriteString(loadHead)
	for i, d := range q.docs[:n] {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(d.write)
	}
	b.WriteString(loadTail)
	return b.Bytes()
}

// load writes the documents of a file, and says how many it wrote and skipped.
func (c dataClient) load(stdout io.Writer, l dataLoad) error {
	in, err := l.open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	patient := *c.http
	patient.Timeout, c.http = loadTimeout, &patient
	token, end := c.loadToken(ctx)
	defer end()

	lines, enough := make(chan loaded), make(chan struct{})
	defer close(enough)
	go l.read(in, func(d loaded) bool {
		select {
		case lines <- d:
			return d.err == nil
		case <-enough:
			return false
		}
	})
	q := &loadQueue{at: map[string]bool{}, line: l.from}
	var next *loaded // it was read, and isn't in the queue
	written, skipped := 0, 0
	for most := loadDocs; ; {
		if next = q.fill(ctx, next, lines); ctx.Err() != nil {
			return loadFrom(q.from(), errLoadStopped)
		}
		if len(q.docs) == 0 {
			switch {
			case next.last && errors.Is(next.err, io.EOF):
				_, err := fmt.Fprintf(stdout, "%d written, %d skipped\n", written, skipped)
				return err
			case next.last:
				err = fmt.Errorf("line %d can't be read: %w", next.line, next.err)
			case next.err != nil:
				err = fmt.Errorf("line %d isn't a document: %w", next.line, next.err)
			default: // not even alone
				err = fmt.Errorf("the document in line %d is too large: the API takes %d MiB in one request", next.line, loadBody>>20)
			}
			return loadFrom(next.line, err)
		}
		n := min(most, len(q.docs))
		there, err := c.loadBatch(ctx, token, l.onlyNew, q, n)
		switch {
		case err != nil:
			return loadFrom(q.from(), err)
		case there >= 0:
			// The API took none of them because of this one. With fewer at a time,
			// a file in which many are there already doesn't go over the network
			// again and again.
			q.drop(there, 1)
			skipped++
			most = max(1, most/2)
		default:
			q.drop(0, n)
			written += n
			most = min(loadDocs, most*2)
		}
	}
}

var errLoadStopped = errors.New("it was stopped")

// loadUnknown is an error after which nobody knows whether the API has written
// what it was sent.
type loadUnknown struct{ error }

func (e loadUnknown) Unwrap() error { return e.error }

// loadFrom is err with where to go on: every document before this line is
// through.
func loadFrom(line int, err error) error {
	end := "."
	if strings.HasSuffix(err.Error(), "?") || strings.HasSuffix(err.Error(), ".") {
		end = ""
	}
	if errors.As(err, &loadUnknown{}) {
		return dataOneLine(fmt.Errorf("%w%s Some documents from line %d on may be written: go on with -from-line %d", err, end, line, line))
	}
	return dataOneLine(fmt.Errorf("%w%s Nothing from line %d on is written: go on with -from-line %d", err, end, line, line))
}

// loadToken returns what gives the token for each request. With a refresh token
// there is always a good one, however long the file is. end is for the end.
func (c dataClient) loadToken(ctx context.Context) (token func() (string, error), end func()) {
	if c.signIn == nil {
		return func() (string, error) { return c.token, nil }, func() {}
	}
	ctx, stop := context.WithCancel(ctx)
	var session *dataSession
	ended := make(chan struct{})
	token = func() (string, error) {
		if session == nil {
			first, err := c.signIn.token(ctx)
			if err != nil {
				return "", err
			}
			session = newDataSession(c.signIn, first)
			go func() {
				session.run(ctx)
				close(ended)
			}()
		}
		return session.good(ctx)
	}
	return token, func() {
		stop()
		if session != nil {
			<-ended // it may be writing the next refresh token to the file
		}
	}
}

// loadBatch writes the first n documents of the queue, all or none, once. If one
// of them is there already, and only new ones are wanted, it returns which, else
// -1.
func (c dataClient) loadBatch(ctx context.Context, token func() (string, error), onlyNew bool, q *loadQueue, n int) (there int, err error) {
	text, err := token()
	if err != nil {
		return -1, err
	}
	c.token, c.signIn = text, nil
	sent := false
	b, err := c.ask(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { sent = true }, // before that nothing can have been
	}), dataAsk{method: http.MethodPost, path: []string{"v1", "batch"}, body: q.body(n)})
	if err == nil {
		var all struct {
			Writes []map[string]any `json:"writes"`
		}
		if dataDecode(b, &all) == nil && len(all.Writes) == n && loadAnswered(q.docs[:n], all.Writes) {
			return -1, nil
		}
		err = fmt.Errorf("the answer from %s isn't one to a batch. Is that the Data API's address?", c.base.Redacted())
	}
	if refused := (*dataRefused)(nil); errors.As(err, &refused) && refused.status >= 300 && refused.status < 500 {
		if i := slices.IndexFunc(q.docs[:n], func(d loadDoc) bool { return d.path == refused.path }); onlyNew && refused.status == http.StatusConflict && i >= 0 {
			return i, nil
		}
		return -1, err
	}
	if ctx.Err() != nil {
		err = errLoadStopped
	}
	if sent {
		err = loadUnknown{err}
	}
	return -1, err
}

// loadAnswered says whether the answer to a batch has the new version of each of
// its documents.
func loadAnswered(docs []loadDoc, writes []map[string]any) bool {
	written := map[string]bool{}
	for _, w := range writes {
		if p, ok := w["path"].(string); ok && dataChanged(w) {
			written[p] = true
		}
	}
	return !slices.ContainsFunc(docs, func(d loadDoc) bool { return !written[d.path] })
}
