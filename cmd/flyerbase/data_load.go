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

	"github.com/ns-consult/flyerbase/internal/subject"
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
	// loadWait is how much of a file with several shards may wait to be sent.
	// When more is waiting, some of it goes out before its request is full.
	loadWait = 32 << 20
)

// dataLoad is what flyerbase data load is asked for.
type dataLoad struct {
	file    string // - is the standard input
	onlyNew bool   // leave a document alone that is there already
	dryRun  bool
	from    int // the line to begin at
	shards  int // how many shards the database has
}

// dataLoadShards refuses a shard count that no database can have.
func dataLoadShards(n int) error {
	if n < 1 || n > subject.MaxShards || n&(n-1) != 0 {
		return fmt.Errorf("-shards: want a power of two from 1 to %d", subject.MaxShards)
	}
	return nil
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
	if l.shards > 1 {
		return c.loadMany(stdout, l)
	}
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
			return loadFrom(q.from(), errLoadStopped, false)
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
			return loadFrom(next.line, err, false)
		}
		n := min(most, len(q.docs))
		there, err := c.loadBatch(ctx, token, l.onlyNew, q, n)
		switch {
		case err != nil:
			return loadFrom(q.from(), err, false)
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
// through. later is whether a document of a later line is already written.
func loadFrom(line int, err error, later bool) error {
	end := "."
	if strings.HasSuffix(err.Error(), "?") || strings.HasSuffix(err.Error(), ".") {
		end = ""
	}
	if errors.As(err, &loadUnknown{}) {
		return dataOneLine(fmt.Errorf("%w%s Some documents from line %d on may be written: go on with -from-line %d", err, end, line, line))
	}
	if later {
		return dataOneLine(fmt.Errorf("%w%s Some documents from line %d on may already be written: go on with -from-line %d", err, end, line, line))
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
		// Not in the middle of the words: a path that somebody chose can be there.
		if refused.status == http.StatusBadRequest && strings.HasPrefix(strings.TrimPrefix(refused.words, "bad request: "), "batch spans shards") {
			return -1, fmt.Errorf("%w: -shards must be the database's shard count", err)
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

// loadMany writes the documents of a file into a database with several shards.
// Each request has documents of one shard only, as many as fit.
func (c dataClient) loadMany(stdout io.Writer, l dataLoad) error {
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

	s := newLoadShards(l)
	var next *loaded
	for {
		s.held = next
		if next, err = s.take(next); err != nil {
			return s.fail(err)
		}
		s.held = next
		if next != nil && next.err == nil && !next.last {
			sh, serr := subject.ShardOf(next.path, l.shards)
			if serr != nil {
				return s.fail(fmt.Errorf("line %d isn't a document: %w", next.line, serr))
			}
			if len(s.queues[sh].docs) > 0 {
				if err := c.sendShard(ctx, token, l.onlyNew, s, sh); err != nil {
					return err
				}
				continue
			}
			if err := c.flushShards(ctx, token, l.onlyNew, s); err != nil {
				return err
			}
			return s.fail(fmt.Errorf("the document in line %d is too large: the API takes %d MiB in one request", next.line, loadBody>>20))
		}
		if sh := s.ready(); sh >= 0 {
			if err := c.sendShard(ctx, token, l.onlyNew, s, sh); err != nil {
				return err
			}
			continue
		}
		if next != nil && (next.err != nil || next.last) {
			if ctx.Err() != nil {
				return s.fail(errLoadStopped)
			}
			if err := c.flushShards(ctx, token, l.onlyNew, s); err != nil {
				return err
			}
			if next.last && errors.Is(next.err, io.EOF) {
				_, err := fmt.Fprintf(stdout, "%d written, %d skipped\n", s.written, s.skipped)
				return err
			}
			if next.last {
				return s.fail(fmt.Errorf("line %d can't be read: %w", next.line, next.err))
			}
			return s.fail(fmt.Errorf("line %d isn't a document: %w", next.line, next.err))
		}

		var pause <-chan time.Time
		if s.waiting() {
			pause = time.After(loadPause)
		}
		select {
		case d := <-lines:
			next = &d
		case <-pause:
			if err := c.flushShards(ctx, token, l.onlyNew, s); err != nil {
				return err
			}
		case <-ctx.Done():
			return s.fail(errLoadStopped)
		}
	}
}

// loadShards has the documents that wait, by shard.
type loadShards struct {
	queues   []*loadQueue
	most     []int
	written  int
	skipped  int
	later    int // the last line that is written
	seen     int // the last line that was read
	fromLine int
	shards   int
	held     *loaded // read, and not in a queue
}

func newLoadShards(l dataLoad) *loadShards {
	s := &loadShards{queues: make([]*loadQueue, l.shards), most: make([]int, l.shards), seen: l.from - 1, fromLine: l.from, shards: l.shards}
	for i := range s.queues {
		s.queues[i] = &loadQueue{at: map[string]bool{}, line: l.from}
		s.most[i] = loadDocs
	}
	return s
}

// take puts next into its shard if it fits. It returns next if it stays out.
func (s *loadShards) take(next *loaded) (*loaded, error) {
	if next == nil || next.err != nil || next.last {
		return next, nil
	}
	s.seen = max(s.seen, next.line)
	sh, err := subject.ShardOf(next.path, s.shards)
	if err != nil {
		return next, fmt.Errorf("line %d isn't a document: %w", next.line, err)
	}
	if s.queues[sh].takes(next.loadDoc) {
		s.queues[sh].add(next.loadDoc)
		return nil, nil
	}
	return next, nil
}

// ready is a shard that should be sent now: one whose request is full, or the
// one with the most waiting when too much of the file is in memory. A document
// that doesn't fit its shard is sent first if that shard has any.
func (s *loadShards) ready() int {
	held := 0
	largest, size := -1, -1
	for i, q := range s.queues {
		held += q.size
		if len(q.docs) == 0 {
			continue
		}
		if len(q.docs) >= loadDocs || len(loadHead)+q.size+len(q.docs)+len(loadTail) >= loadBody {
			return i
		}
		if q.size > size {
			largest, size = i, q.size
		}
	}
	if held > loadWait {
		return largest
	}
	return -1
}

func (s *loadShards) waiting() bool {
	for _, q := range s.queues {
		if len(q.docs) > 0 {
			return true
		}
	}
	return false
}

// from is the first line that isn't through.
func (s *loadShards) from() int {
	line := 0
	consider := func(n int) {
		if n > 0 && (line == 0 || n < line) {
			line = n
		}
	}
	for _, q := range s.queues {
		if len(q.docs) > 0 {
			consider(q.docs[0].line)
		}
	}
	if s.held != nil && s.held.line > 0 && (!s.held.last || !errors.Is(s.held.err, io.EOF)) {
		consider(s.held.line)
	}
	if line == 0 {
		return max(s.seen+1, s.fromLine)
	}
	return line
}

func (s *loadShards) fail(err error) error {
	n := s.from()
	return loadFrom(n, err, s.later >= n)
}

// sendShard writes what fits of one shard, all or none of that request.
func (c dataClient) sendShard(ctx context.Context, token func() (string, error), onlyNew bool, s *loadShards, sh int) error {
	q := s.queues[sh]
	n := min(s.most[sh], len(q.docs))
	there, err := c.loadBatch(ctx, token, onlyNew, q, n)
	switch {
	case err != nil:
		return s.fail(err)
	case there >= 0:
		q.drop(there, 1)
		s.skipped++
		s.most[sh] = max(1, s.most[sh]/2)
	default:
		for _, d := range q.docs[:n] {
			s.later = max(s.later, d.line)
		}
		q.drop(0, n)
		s.written += n
		s.most[sh] = min(loadDocs, s.most[sh]*2)
	}
	return nil
}

// flushShards writes every document that still waits.
func (c dataClient) flushShards(ctx context.Context, token func() (string, error), onlyNew bool, s *loadShards) error {
	for sh := range s.queues {
		for len(s.queues[sh].docs) > 0 {
			if ctx.Err() != nil {
				return s.fail(errLoadStopped)
			}
			if err := c.sendShard(ctx, token, onlyNew, s, sh); err != nil {
				return err
			}
		}
	}
	return nil
}
