package firestoreapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// webChannel serves the browser SDK's Listen and Write streams over
// WebChannel (Closure's goog.net.WebChannel, wire version 8): a session per
// stream, client messages as form-encoded POSTs (the forward channel), and
// server messages as length-prefixed JSON chunks on a hanging GET (the back
// channel), which is cut after each chunk when the client long-polls.
type webChannel struct {
	s *server
	// idle is how long a session stays without a back channel.
	idle time.Duration
	// self is this replica's address for the other replicas (peers.go);
	// empty with one replica.
	self     string
	peers    Peers
	mu       sync.Mutex
	sessions map[string]*wcSession
}

// sessionIdle is far longer than the client waits before it opens a lost back
// channel again.
const sessionIdle = time.Minute

func newWebChannel(s *server, self string, peers Peers) *webChannel {
	return &webChannel{s: s, idle: sessionIdle, self: self, peers: peers, sessions: map[string]*wcSession{}}
}

type wcArray struct {
	id   int
	body string // the array's payload, JSON
}

type wcSession struct {
	ctx    context.Context
	cancel context.CancelFunc
	in     chan []byte

	mu     sync.Mutex
	out    []wcArray
	nextID int
	notify chan struct{}
	done   bool

	// A browser that is closed or loses its network doesn't say so. gone ends
	// its session, some time after the last request that holds it.
	held int
	gone *time.Timer
}

func (w *wcSession) push(body string) {
	w.mu.Lock()
	w.nextID++
	w.out = append(w.out, wcArray{id: w.nextID, body: body})
	close(w.notify)
	w.notify = make(chan struct{})
	w.mu.Unlock()
}

func (wc *webChannel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || parts[2] != "channel" || (parts[1] != "Listen" && parts[1] != "Write") {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	sid := q.Get("SID")
	if sid != "" && sid != "null" && wc.get(sid) == nil && wc.forward(w, r, sid) {
		return
	}
	if q.Get("TYPE") == "terminate" {
		wc.drop(sid)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch {
	case r.Method == http.MethodPost && (sid == "" || sid == "null"):
		wc.open(w, r, parts[1])
	case r.Method == http.MethodPost:
		sess := wc.get(sid)
		if sess == nil {
			http.Error(w, "Unknown SID", http.StatusBadRequest)
			return
		}
		defer sess.hold(wc.idle)()
		messages, _, err := readMessages(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, m := range messages {
			select {
			case sess.in <- m:
			case <-sess.ctx.Done():
			}
		}
		sess.mu.Lock()
		last := sess.nextID
		sess.mu.Unlock()
		writeChunk(w, fmt.Sprintf("[1,%d,0]", last))
	case r.Method == http.MethodGet && q.Get("RID") == "rpc":
		sess := wc.get(sid)
		if sess == nil {
			http.Error(w, "Unknown SID", http.StatusBadRequest)
			return
		}
		defer sess.hold(wc.idle)()
		aid, _ := strconv.Atoi(q.Get("AID"))
		wc.backChannel(w, r, sess, aid, q.Get("CI") == "1")
	default:
		http.Error(w, "bad WebChannel request", http.StatusBadRequest)
	}
}

// hold keeps the session until the func it returns is called, and for idle
// after that.
func (w *wcSession) hold(idle time.Duration) func() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.held++
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.held--
		w.gone.Reset(idle)
	}
}

func (wc *webChannel) get(sid string) *wcSession {
	wc.mu.Lock()
	defer wc.mu.Unlock()
	return wc.sessions[sid]
}

func (wc *webChannel) drop(sid string) {
	wc.mu.Lock()
	s := wc.sessions[sid]
	delete(wc.sessions, sid)
	wc.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

func (wc *webChannel) open(w http.ResponseWriter, r *http.Request, rpc string) {
	messages, form, err := readMessages(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	sid := wc.sessionID(hex.EncodeToString(b))
	ctx, cancel := context.WithCancel(metadata.NewIncomingContext(context.Background(), callerMD(r, form.Get("headers"))))
	sess := &wcSession{ctx: ctx, cancel: cancel, in: make(chan []byte, 64), notify: make(chan struct{})}
	sess.gone = time.AfterFunc(wc.idle, func() {
		sess.mu.Lock()
		held := sess.held
		sess.mu.Unlock()
		if held == 0 {
			wc.drop(sid)
		}
	})
	wc.mu.Lock()
	wc.sessions[sid] = sess
	wc.mu.Unlock()
	go func() {
		var err error
		switch rpc {
		case "Listen":
			err = wc.s.Listen(&wcBidi[pb.ListenRequest, pb.ListenResponse]{sess: sess})
		case "Write":
			err = wc.s.Write(&wcBidi[pb.WriteRequest, pb.WriteResponse]{sess: sess})
		}
		if err != nil && !errors.Is(err, io.EOF) && sess.ctx.Err() == nil {
			st := status.Convert(err)
			sess.push(fmt.Sprintf(`[{"error":{"code":%d,"message":%s,"status":%q}}]`, st.Code(), jsonString(st.Message()), upperSnake(st.Code().String())))
		}
		sess.push(`["close"]`)
		sess.mu.Lock()
		sess.done = true
		sess.mu.Unlock()
	}()
	for _, m := range messages {
		select {
		case sess.in <- m:
		case <-ctx.Done():
		}
	}
	// The handshake: session id, host prefix, wire version 8, server
	// version 14, keep-alive interval. Firebase's emulator also names the
	// session in X-HTTP-Session-Id, which @firebase/rules-unit-testing reads.
	w.Header().Set("X-HTTP-Session-Id", sid)
	writeChunk(w, fmt.Sprintf(`[[0,["c",%q,"",8,14,30000]]]`, sid))
}

// backChannel sends the session's arrays after aid as they come, until the
// client goes, or after the first chunk when it long-polls.
func (wc *webChannel) backChannel(w http.ResponseWriter, r *http.Request, sess *wcSession, aid int, poll bool) {
	fl, _ := w.(http.Flusher)
	keepAlive := time.NewTicker(25 * time.Second)
	defer keepAlive.Stop()
	for {
		sess.mu.Lock()
		// Drop what the client has acknowledged.
		i := 0
		for i < len(sess.out) && sess.out[i].id <= aid {
			i++
		}
		sess.out = sess.out[i:]
		pending := append([]wcArray(nil), sess.out...)
		notify, done := sess.notify, sess.done
		sess.mu.Unlock()
		if len(pending) > 0 {
			var sb strings.Builder
			sb.WriteString("[")
			for i, a := range pending {
				if i > 0 {
					sb.WriteString(",")
				}
				fmt.Fprintf(&sb, "[%d,%s]", a.id, a.body)
			}
			sb.WriteString("]")
			writeChunk(w, sb.String())
			if fl != nil {
				fl.Flush()
			}
			aid = pending[len(pending)-1].id
			if poll {
				return
			}
		}
		if done && len(pending) == 0 {
			return
		}
		select {
		case <-notify:
		case <-keepAlive.C:
			sess.push(`["noop"]`)
		case <-r.Context().Done():
			return
		case <-sess.ctx.Done():
			return
		}
	}
}

// writeChunk writes one length-prefixed chunk. The length counts UTF-16
// code units, as the client measures a JavaScript string, so non-ASCII
// characters go out escaped.
func writeChunk(w io.Writer, s string) {
	s = asciiOnly(s)
	_, _ = fmt.Fprintf(w, "%d\n%s", len(s), s)
}

func asciiOnly(s string) string {
	var sb strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf {
			sb.WriteRune(r)
			continue
		}
		if r > 0xFFFF {
			r -= 0x10000
			fmt.Fprintf(&sb, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
			continue
		}
		fmt.Fprintf(&sb, `\u%04x`, r)
	}
	return sb.String()
}

// readMessages reads a forward channel request. One that is too large is
// tooLarge instead of its messages, so that its stream ends with the error.
func readMessages(w http.ResponseWriter, r *http.Request) ([][]byte, url.Values, error) {
	// A form spells most characters of JSON with three.
	b, err := readBody(w, r, 3*MaxRequest+1<<20)
	if errors.Is(err, errTooLarge) {
		return [][]byte{tooLarge}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		return nil, nil, err
	}
	messages := formMessages(form)
	for i, m := range messages {
		if len(m) > MaxRequest {
			messages[i] = tooLarge
		}
	}
	return messages, form, nil
}

// tooLarge stands for a message above MaxRequest. No message is empty.
var tooLarge = []byte{}

// formMessages returns the messages of a forward channel request in order: each
// is reqN___data__, a JSON string, since the SDK sends raw JSON.
func formMessages(form url.Values) [][]byte {
	n, _ := strconv.Atoi(form.Get("count"))
	ofs, _ := strconv.Atoi(form.Get("ofs"))
	var out [][]byte
	for i := range min(n, len(form)) {
		if v := form.Get(fmt.Sprintf("req%d___data__", i)); v != "" {
			out = append(out, []byte(v))
		}
	}
	_ = ofs
	return out
}

func headerFrom(encoded, name string) string {
	for _, line := range strings.Split(encoded, "\r\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(k), name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// wcBidi is a WebChannel session as a gRPC bidirectional stream.
type wcBidi[Req, Res any] struct {
	grpc.ServerStream
	sess *wcSession
}

func (b *wcBidi[Req, Res]) Context() context.Context { return b.sess.ctx }

func (b *wcBidi[Req, Res]) Recv() (*Req, error) {
	select {
	case m := <-b.sess.in:
		if len(m) == 0 {
			return nil, errTooLarge
		}
		req := new(Req)
		if err := fromJSON(m, any(req).(proto.Message)); err != nil {
			return nil, err
		}
		return req, nil
	case <-b.sess.ctx.Done():
		return nil, io.EOF
	}
}

func (b *wcBidi[Req, Res]) Send(m *Res) error {
	j, err := marshal.Marshal(any(m).(proto.Message))
	if err != nil {
		return err
	}
	b.sess.push("[" + string(j) + "]")
	return nil
}

func (b *wcBidi[Req, Res]) SetHeader(metadata.MD) error  { return nil }
func (b *wcBidi[Req, Res]) SendHeader(metadata.MD) error { return nil }
func (b *wcBidi[Req, Res]) SetTrailer(metadata.MD)       {}
