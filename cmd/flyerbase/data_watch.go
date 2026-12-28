package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
)

const (
	// How long data watch waits before it connects again: longer each time, until
	// there was something to print, or a connection that held for a while.
	watchFirstWait = 250 * time.Millisecond
	watchLongWait  = 10 * time.Second
	watchHeld      = 10 * time.Second
	// The gateway sends something every 15 seconds. When nothing has come for this
	// long, the connection is gone and nobody has said so.
	watchSilence = time.Minute
)

// dataWatch follows a collection or a document over the realtime gateway's
// server-sent events (docs/realtime.md#protocol).
type dataWatch struct {
	dataClient        // its token is the one in use
	tokenFile  string // read again for each connection, if there is one
	tokens     []string
	session    *dataSession // where the tokens come from instead
	asked      bool         // for this token, since the one before was refused, and it wasn't taken yet
	what       string       // the target, as the errors name it
	params     url.Values
	most       bool // it follows as many documents as a listener can, since nobody gave a limit
	whole      bool
	out        io.Writer
	errOut     io.Writer

	known   map[string]string // the version of each document that is there; nil before the first snapshot
	at      string            // the last event's id
	printed bool              // something, since it connected
	told    bool              // that there are more documents
	set     dataWatchSet
}

// dataWatchSet is what has come so far of the changes that belong together.
type dataWatchSet struct {
	open, full, in, out bool
}

// watch prints the documents of target, and then what changes, until ctx or the
// process is interrupted.
func (c dataClient) watch(stdout, stderr io.Writer, target string, q dataQuery, tokenFile string, whole bool) error {
	target = strings.Trim(target, "/")
	segs := strings.Split(target, "/")
	if slices.ContainsFunc(segs, func(s string) bool { return s == "" || s == "." || s == ".." }) {
		return fmt.Errorf("%q is the path of neither a collection nor a document", target)
	}
	w := &dataWatch{dataClient: c, tokenFile: tokenFile, tokens: []string{c.token}, what: target, whole: whole, out: stdout, errOut: stderr}
	if len(segs)%2 == 0 {
		if len(q.Where) > 0 || len(q.OrderBy) > 0 || q.Limit > 0 {
			return fmt.Errorf("%s is one document, and -where, -order-by and -limit are for a collection", target)
		}
		w.params = url.Values{"doc": {target}}
	} else {
		if q.Limit > query.MaxLimit {
			return fmt.Errorf("-limit %d is too many: a listener follows at most %d documents", q.Limit, query.MaxLimit)
		}
		w.most = q.Limit == 0
		q.Collection, q.Limit = target, cmp.Or(q.Limit, query.MaxLimit)
		if err := q.check(); err != nil {
			return err
		}
		b, err := json.Marshal(q)
		if err != nil {
			return err
		}
		w.params = url.Values{"query": {string(b)}}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Pressed once more, Ctrl-C ends the process, whatever it is doing.
	defer context.AfterFunc(ctx, stop)()
	if c.signIn == nil {
		return w.redact(w.run(ctx))
	}
	first, err := c.signIn.token(ctx)
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return c.signIn.clean(err)
	}
	w.session = newDataSession(c.signIn, first)
	renewing, end := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		w.session.run(renewing)
		close(ended)
	}()
	err = w.run(ctx)
	end()
	<-ended // it may have a refresh token to write
	return c.signIn.clean(err)
}

// run listens again and again, until that makes no sense any more.
func (w *dataWatch) run(ctx context.Context) error {
	for wait := watchFirstWait; ; wait = min(2*wait, watchLongWait) {
		w.printed = false
		if w.session != nil {
			token, err := w.session.good(ctx)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
			w.token = token
		} else {
			w.token = cmp.Or(w.fileToken(), w.token)
		}
		began := time.Now()
		renewed, err := w.listenWhile(ctx)
		refused, noOutput := (*dataRefused)(nil), (*watchOutputError)(nil)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.As(err, &noOutput):
			return noOutput.err
		case errors.As(err, &refused) && refused.status == http.StatusUnauthorized && w.session != nil:
			if w.asked {
				return err
			}
			var none error
			if w.asked, none = w.session.another(ctx, w.token); none != nil && ctx.Err() == nil {
				return none
			}
		case renewed && refused == nil:
			wait = watchFirstWait / 2 // the next one is to begin with watchFirstWait
			continue
		case w.known == nil:
			return err
		case errors.As(err, &refused) && refused.status == http.StatusUnauthorized && w.token != "":
			// Somebody can have written a newer one since this one was read.
			if fresh := w.fileToken(); fresh == "" || fresh == w.token {
				return fmt.Errorf("your token has run out, and there is no newer one: %w", err)
			}
		case refused != nil && refused.status >= 400 && refused.status < 500:
			return err
		}
		if w.printed || time.Since(began) >= watchHeld {
			wait = watchFirstWait
		}
		// Not at the same moment as everybody else whose connection broke.
		pause := time.NewTimer(wait - rand.N(wait/4))
		select {
		case <-pause.C:
		case <-ctx.Done():
			pause.Stop()
			return nil
		}
	}
}

// listenWhile listens as long as its token is the newest one. renewed says that it
// isn't any more.
func (w *dataWatch) listenWhile(ctx context.Context) (renewed bool, err error) {
	if w.session == nil {
		return false, w.listen(ctx)
	}
	listening, stop := context.WithCancel(ctx)
	defer stop()
	changed := make(chan bool, 1)
	go func(token string) {
		w.session.while(listening, token, func() {
			changed <- true
			stop()
		})
		close(changed)
	}(w.token)
	err = w.listen(listening)
	stop()
	return <-changed, err
}

// fileToken is what the token file has now, or nothing if that isn't a token: the
// file may be gone for a moment, or half written.
func (w *dataWatch) fileToken() string {
	if w.tokenFile == "" {
		return ""
	}
	b, err := os.ReadFile(w.tokenFile)
	token := strings.TrimSpace(string(b))
	if err != nil || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return ""
	}
	if token != "" && !slices.Contains(w.tokens, token) {
		w.tokens = append(w.tokens, token)
	}
	return token
}

// redact takes every token out of an error: the API's words, or a proxy's, can have
// one in them.
func (w *dataWatch) redact(err error) error {
	if err == nil {
		return nil
	}
	s := withoutTokens(err.Error(), w.tokens)
	if s == err.Error() {
		return err
	}
	return errors.New(s)
}

// listen connects once and prints what comes, until the connection ends. The
// error says why it did.
func (w *dataWatch) listen(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	u := w.base.JoinPath("v1", "listen")
	u.RawQuery = w.params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if w.token != "" {
		req.Header.Set("Authorization", "Bearer "+w.token)
	}
	if w.at != "" {
		req.Header.Set("Last-Event-ID", w.at)
	}
	// Each time a new connection: one that is kept can be as dead as the one before.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = watchSilence
	transport.DisableCompression = true // which could hold an event back
	defer transport.CloseIdleConnections()
	res, err := (&http.Client{Transport: transport, CheckRedirect: w.http.CheckRedirect}).Do(req)
	if err != nil {
		return w.unreachable(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return notRead(refusal(res), w.what)
	}
	if kind, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); kind != "text/event-stream" {
		return fmt.Errorf("the answer from %s isn't a stream of events. Is that the Data API's address?", w.base.Redacted())
	}
	silence := time.AfterFunc(watchSilence, func() { cancel(fmt.Errorf("nothing has come for %s", watchSilence)) })
	defer silence.Stop()
	events := eventStream{r: bufio.NewReaderSize(&watchedReader{res.Body, silence}, 1<<16), id: w.at}
	w.set = dataWatchSet{}
	for {
		e, err := events.next()
		if err != nil {
			return fmt.Errorf("the Data API at %s ended the connection: %w", w.base.Redacted(), err)
		}
		if err := w.event(e); err != nil {
			return err
		}
		w.at = e.id
	}
}

// watchedReader has a timer run only while it waits for something to read, and not
// while somebody takes their time to read what is printed.
type watchedReader struct {
	r       io.Reader
	silence *time.Timer
}

func (r *watchedReader) Read(p []byte) (int, error) {
	r.silence.Reset(watchSilence)
	n, err := r.r.Read(p)
	r.silence.Stop()
	return n, err
}

// event prints what an event says. An error ends the connection.
func (w *dataWatch) event(e serverEvent) error {
	if w.signIn != nil {
		e.kind = w.signIn.hide(e.kind) // before an error has only the beginning of a token
	}
	if e.kind != "error" {
		w.asked = false // the token was taken
	}
	unclear := fmt.Errorf("the Data API at %s sent an event %.40q that makes no sense", w.base.Redacted(), e.kind)
	switch e.kind {
	case "snapshot":
		var s struct {
			Documents  []dataDoc `json:"documents"`
			NextCursor string    `json:"nextCursor"`
		}
		if dataDecode(e.data, &s) != nil || slices.ContainsFunc(s.Documents, func(d dataDoc) bool { return !d.valid() }) {
			return unclear
		}
		if err := w.snapshot(s.Documents); err != nil {
			return err
		}
		if s.NextCursor != "" {
			w.tellMore()
		}
	case "change":
		var c dataDoc
		if dataDecode(e.data, &c) != nil {
			return unclear
		}
		path, _ := c["path"].(string)
		if path == "" || c["type"] != "removed" && !c.valid() {
			return unclear
		}
		if w.known == nil {
			return fmt.Errorf("the Data API at %s sent a change before the first documents", w.base.Redacted())
		}
		return w.change(path, c)
	case "error":
		var said struct {
			Error  string `json:"error"`
			Status int    `json:"status"`
		}
		_ = json.Unmarshal(e.data, &said)
		if said.Status == 0 {
			return fmt.Errorf("the Data API at %s ended the connection: %s", w.base.Redacted(), said.Error)
		}
		return notRead(&dataRefused{status: said.Status, words: said.Error}, w.what)
	case "reset":
		// What it can go on from is gone, so the next snapshot is a whole one.
		w.at = ""
		return fmt.Errorf("the Data API at %s has to start over", w.base.Redacted())
	case "expired":
		w.at = e.id
		return fmt.Errorf("the Data API at %s ended the connection", w.base.Redacted())
	}
	return nil
}

// snapshot prints how these documents differ from the ones that were there.
func (w *dataWatch) snapshot(docs []dataDoc) error {
	var lines bytes.Buffer
	now := make(map[string]string, len(docs))
	for _, d := range docs {
		now[d["path"].(string)] = ""
	}
	for _, path := range slices.Sorted(maps.Keys(w.known)) {
		if _, there := now[path]; !there {
			if err := w.line(&lines, "removed", path, nil); err != nil {
				return err
			}
		}
	}
	for _, d := range docs {
		path := d["path"].(string)
		now[path] = fmt.Sprint(d["version"])
		if err := w.upsert(&lines, path, d); err != nil {
			return err
		}
	}
	w.known = now
	return w.print(lines.Bytes())
}

// change prints one change, unless it is known already.
func (w *dataWatch) change(path string, c dataDoc) error {
	if !w.set.open {
		w.set = dataWatchSet{open: true, full: len(w.known) >= query.MaxLimit}
	}
	var line bytes.Buffer
	_, there := w.known[path]
	if c["type"] == "removed" {
		if there {
			if err := w.line(&line, "removed", path, nil); err != nil {
				return err
			}
			delete(w.known, path)
			w.set.out = true
		}
	} else {
		if err := w.upsert(&line, path, c); err != nil {
			return err
		}
		w.known[path] = fmt.Sprint(c["version"])
		w.set.in = w.set.in || !there
	}
	if err := w.print(line.Bytes()); err != nil {
		return err
	}
	if w.set.open = c["more"] == true; !w.set.open && w.set.full && w.set.in && w.set.out {
		w.tellMore() // one took the place of another, which is no longer followed or was not before
	}
	return nil
}

// upsert adds the line for a document that is there, if it is news.
func (w *dataWatch) upsert(lines *bytes.Buffer, path string, d dataDoc) error {
	switch was, there := w.known[path]; {
	case !there:
		return w.line(lines, "added", path, d)
	case was != fmt.Sprint(d["version"]):
		return w.line(lines, "changed", path, d)
	}
	return nil
}

func (w *dataWatch) line(lines *bytes.Buffer, kind, path string, d dataDoc) error {
	if w.whole {
		o := dataDoc{}
		for k, v := range d {
			switch k {
			case "eventId", "transactionId", "newIndex", "more": // these are about the event
			default:
				o[k] = v
			}
		}
		o["type"], o["path"] = kind, path
		return dataPrint(lines, o, "")
	}
	_, _ = lines.WriteString(kind + "\t" + onOneLine(path))
	if d == nil {
		return lines.WriteByte('\n')
	}
	_ = lines.WriteByte('\t')
	return dataPrint(lines, d["data"], "")
}

// watchOutputError is one of the output, after which there is nobody to print for.
type watchOutputError struct{ err error }

func (e *watchOutputError) Error() string { return e.err.Error() }

func (w *dataWatch) print(lines []byte) error {
	if len(lines) == 0 {
		return nil
	}
	w.printed = true
	if _, err := w.out.Write(lines); err != nil {
		return &watchOutputError{err}
	}
	return nil
}

// tellMore says, once, that there can be documents that aren't followed, unless
// somebody wanted it so.
func (w *dataWatch) tellMore() {
	if w.most && !w.told {
		w.told = true
		_, _ = fmt.Fprintf(w.errOut, "flyerbase data: there are %d documents or more, and only the first %[1]d can be followed. One that others push out of these is shown as removed. To follow fewer: -where\n", query.MaxLimit)
	}
}

// serverEvent is one server-sent event.
type serverEvent struct {
	kind, id string
	data     []byte
}

// eventStream reads server-sent events of any length.
type eventStream struct {
	r  *bufio.Reader
	cr bool   // the line before ended with \r, and a \n may belong to it
	id string // which holds until an event brings another
}

// next waits for an event that has data. One that the stream ends in the middle of
// is none.
func (s *eventStream) next() (serverEvent, error) {
	var e serverEvent
	var data []byte
	id := s.id
	for {
		line, err := s.line()
		if err != nil {
			return e, err
		}
		if len(line) == 0 {
			s.id = id
			if data == nil {
				e = serverEvent{}
				continue
			}
			e.id, e.data = id, data[:len(data)-1]
			return e, nil
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			e.kind = string(value)
		case "id":
			id = string(value)
		case "data":
			data = append(append(data, value...), '\n')
		}
	}
}

// line reads up to \n, \r\n or \r. It never waits for what comes after the line.
func (s *eventStream) line() ([]byte, error) {
	var line []byte
	for {
		if _, err := s.r.Peek(1); err != nil {
			return nil, err
		}
		b, _ := s.r.Peek(s.r.Buffered())
		if s.cr && b[0] == '\n' {
			s.cr = false
			_, _ = s.r.Discard(1)
			continue
		}
		s.cr = false
		end := bytes.IndexAny(b, "\r\n")
		if end < 0 {
			line = append(line, b...)
			_, _ = s.r.Discard(len(b))
			continue
		}
		line = append(line, b[:end]...)
		s.cr = b[end] == '\r'
		_, _ = s.r.Discard(end + 1)
		return line, nil
	}
}
