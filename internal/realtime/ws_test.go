package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

type wsClient struct {
	t    *testing.T
	conn *websocket.Conn
	msgs chan ServerMessage
	err  chan error
}

func (f fixture) dial(t *testing.T) *wsClient {
	t.Helper()
	return f.dialWith(t, nil)
}

// dialWith dials with these request headers.
func (f fixture) dialWith(t *testing.T, h http.Header) *wsClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.rt.URL, "http")+"/v1/connect", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	c := &wsClient{t: t, conn: conn, msgs: make(chan ServerMessage, 100), err: make(chan error, 1)}
	go func() {
		for {
			var m ServerMessage
			if err := wsjson.Read(ctx, conn, &m); err != nil {
				c.err <- err
				close(c.msgs)
				return
			}
			c.msgs <- m
		}
	}()
	t.Cleanup(func() { _ = conn.CloseNow() })
	return c
}

func (c *wsClient) send(m ClientMessage) {
	c.t.Helper()
	if err := wsjson.Write(context.Background(), c.conn, m); err != nil {
		c.t.Fatal(err)
	}
}

func (c *wsClient) next() ServerMessage {
	c.t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			c.t.Fatalf("connection closed: %v", <-c.err)
		}
		return m
	case <-time.After(5 * time.Second):
		c.t.Fatal("no message")
	}
	return ServerMessage{}
}

func (c *wsClient) quiet() {
	c.t.Helper()
	select {
	case m := <-c.msgs:
		c.t.Fatalf("unexpected message %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
}

// wsChange checks a change message for a target.
func wsChange(t *testing.T, m ServerMessage, target, typ, path string) {
	t.Helper()
	d, _ := m.Data.(map[string]any)
	if m.Type != "change" || m.Target != target || d["type"] != typ || d["path"] != path {
		t.Fatalf("want %s %s %s, got %+v", target, typ, path, m)
	}
}

func tokenWithExp(who string, exp time.Time) string {
	b, _ := json.Marshal(map[string]any{"sub": who, "exp": exp.Unix()})
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestWebSocket(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", false)) // alice's draft
	f.write(t, "bob", "POST", "posts/b1", doc("bob", true))
	f.caughtUp(t)

	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: token("alice")})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("%+v", m)
	}
	// Two listeners on one connection.
	c.send(ClientMessage{Type: "listen", ID: "all", Query: json.RawMessage(`{"collection":"posts","limit":10}`)})
	c.send(ClientMessage{Type: "listen", ID: "b2", Doc: "posts/b2"})
	snaps := map[string]int{}
	for range 2 {
		m := c.next()
		if m.Type != "snapshot" {
			t.Fatalf("%+v", m)
		}
		snaps[m.Target] = len(m.Data.(map[string]any)["documents"].([]any))
	}
	if snaps["all"] != 2 || snaps["b2"] != 0 {
		t.Fatalf("%v", snaps)
	}
	f.write(t, "bob", "POST", "posts/b2", doc("bob", true))
	got := map[string]bool{}
	for range 2 {
		m := c.next()
		wsChange(t, m, m.Target, Added, "posts/b2")
		got[m.Target] = true
	}
	if !got["all"] || !got["b2"] {
		t.Fatalf("%v", got)
	}

	// A duplicate target and a bad query fail alone; the connection stays.
	c.send(ClientMessage{Type: "listen", ID: "all", Doc: "posts/x"})
	if m := c.next(); m.Type != "error" || m.Status != 400 || m.Target != "all" {
		t.Fatalf("%+v", m)
	}
	c.send(ClientMessage{Type: "listen", ID: "bad", Query: json.RawMessage(`{"collection":"posts","limit":5000}`)})
	if m := c.next(); m.Type != "error" || m.Status != 400 || m.Target != "bad" {
		t.Fatalf("%+v", m)
	}

	// Unlisten: no more changes for that target.
	c.send(ClientMessage{Type: "unlisten", ID: "b2"})
	time.Sleep(100 * time.Millisecond)

	// Refresh the token as another user: the open listener is
	// re-authorized. Alice's draft leaves the view; nothing closes.
	c.send(ClientMessage{Type: "auth", Token: token("carol")})
	seen := map[string]string{}
	for range 2 {
		m := c.next()
		switch m.Type {
		case "authenticated":
			seen["auth"] = "ok"
		case "change":
			d := m.Data.(map[string]any)
			seen[d["path"].(string)] = d["type"].(string)
		default:
			t.Fatalf("%+v", m)
		}
	}
	if seen["posts/a1"] != Removed || seen["auth"] != "ok" {
		t.Fatalf("%v", seen)
	}
	f.write(t, "bob", "PATCH", "posts/b2?updateMask=title", map[string]any{"title": "x"})
	wsChange(t, c.next(), "all", Modified, "posts/b2")
	c.quiet()

	// A bad token is refused; the connection keeps the last good one.
	c.send(ClientMessage{Type: "auth", Token: "%%%"})
	if m := c.next(); m.Type != "error" || m.Status != 400 {
		t.Fatalf("%+v", m)
	}
}

func TestWebSocketTokenExpiry(t *testing.T) {
	f := setup(t)
	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: tokenWithExp("alice", time.Now().Add(1500*time.Millisecond))})
	if m := c.next(); m.Type != "authenticated" || m.Data.(map[string]any)["expiresAt"] == nil {
		t.Fatalf("%+v", m)
	}
	select {
	case _, ok := <-c.msgs:
		if ok {
			t.Fatal("unexpected message")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed at expiry")
	}
	var ce websocket.CloseError
	if err := <-c.err; !errors.As(err, &ce) || ce.Code != CloseTokenExpired {
		t.Fatalf("%v", err)
	}
}

// A token sent in the Authorization header (here the gateway's payload
// header) ends the connection when it expires, as an in-band one does.
func TestWebSocketHeaderTokenExpiry(t *testing.T) {
	f := setup(t)
	h := http.Header{}
	h.Set(dataapi.PayloadHeader, tokenWithExp("alice", time.Now().Add(1500*time.Millisecond)))
	c := f.dialWith(t, h)
	c.send(ClientMessage{Type: "listen", ID: "a", Doc: "posts/x"})
	if m := c.next(); m.Type != "snapshot" {
		t.Fatalf("%+v", m)
	}
	select {
	case _, ok := <-c.msgs:
		if ok {
			t.Fatal("unexpected message")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed at expiry")
	}
	var ce websocket.CloseError
	if err := <-c.err; !errors.As(err, &ce) || ce.Code != CloseTokenExpired {
		t.Fatalf("%v", err)
	}
}

// An SSE listener ends with "expired" when its token does, well before
// MaxDuration, so the client reconnects with a fresh token.
func TestListenTokenExpiry(t *testing.T) {
	f := setup(t)
	s := f.listenToken(t, tokenWithExp("alice", time.Now().Add(1500*time.Millisecond)), "doc=posts/x", "")
	if s.status != http.StatusOK {
		t.Fatal(s.status)
	}
	if ev := s.next(t); ev.kind != "snapshot" {
		t.Fatalf("%+v", ev)
	}
	for {
		ev := s.next(t)
		if ev.kind == "expired" {
			return
		}
		if ev.kind != "sync" {
			t.Fatalf("%+v", ev)
		}
	}
}

func TestWebSocketBadMessage(t *testing.T) {
	f := setup(t)
	c := f.dial(t)
	if err := c.conn.Write(context.Background(), websocket.MessageText, []byte("not json")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.msgs:
	case <-time.After(5 * time.Second):
		t.Fatal("not closed")
	}
	var ce websocket.CloseError
	if err := <-c.err; !errors.As(err, &ce) || ce.Code != CloseBadMessage {
		t.Fatalf("%v", err)
	}
}

func TestLiveDisableClosesWebSocket(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", false))
	f.caughtUp(t)
	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: token("alice")})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("%+v", m)
	}
	c.send(ClientMessage{Type: "listen", ID: "t1", Doc: "posts/a1"})
	if m := c.next(); m.Type != "snapshot" {
		t.Fatalf("%+v", m)
	}
	f.users.set("someone-else", caller.LiveUser{Disabled: true})
	c.quiet()
	f.users.set("alice", caller.LiveUser{Disabled: true})
	select {
	case <-c.msgs:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed")
	}
	if err := <-c.err; websocket.CloseStatus(err) != CloseUserDisabled {
		t.Fatalf("close: %v", err)
	}
}

// After signing out everywhere the connection ends, and only a token of a later sign-in
// opens one again.
func TestWebSocketSignedOutEverywhere(t *testing.T) {
	f := setup(t)
	c := f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: token("alice")})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("%+v", m)
	}
	out := time.Now()
	f.users.set("alice", caller.LiveUser{ValidSince: out})
	select {
	case <-c.msgs:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed")
	}
	if err := <-c.err; websocket.CloseStatus(err) != CloseUserDisabled || !strings.Contains(err.Error(), "signed out") {
		t.Fatalf("close: %v", err)
	}
	signedIn := func(at time.Time) string {
		b, _ := json.Marshal(caller.Claims{Sub: "alice", AuthTimeNS: at.UnixNano()})
		return base64.RawURLEncoding.EncodeToString(b)
	}
	c = f.dial(t)
	c.send(ClientMessage{Type: "auth", Token: signedIn(out.Add(-1))})
	if m := c.next(); m.Type != "error" || m.Status != 401 {
		t.Fatalf("a sign-in from before: %+v", m)
	}
	c.send(ClientMessage{Type: "auth", Token: signedIn(out.Add(1))})
	if m := c.next(); m.Type != "authenticated" {
		t.Fatalf("a sign-in after it: %+v", m)
	}
}

// A message for a target the client has unlistened is dropped; it must not
// fail a write and close the connection, which carries other targets.
func TestUnlistenedTargetDoesNotCloseConnection(t *testing.T) {
	closed := false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tg := &wsTarget{ctx: ctx, c: &wsConn{cancel: func() { closed = true }}, id: "gone"}
	tg.send("sync", position{n: 7}, nil)
	if closed {
		t.Fatal("a send to an unlistened target closed the connection")
	}
}
