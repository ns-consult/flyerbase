package realtime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// Close codes the gateway uses, in the range applications may define.
const (
	// CloseTokenExpired: the token expired and no refresh arrived.
	CloseTokenExpired websocket.StatusCode = 4001
	// CloseBadMessage: the client sent something that is not the protocol.
	CloseBadMessage websocket.StatusCode = 4002
	// CloseUserDisabled: the user was disabled or deleted while connected.
	CloseUserDisabled websocket.StatusCode = 4003
)

// ClientMessage is what a client sends on /v1/connect.
type ClientMessage struct {
	// Type is auth, listen or unlisten.
	Type string `json:"type"`
	// Token is the bearer token, for auth. Send it again before it expires
	// to refresh it; open listeners are re-authorized, not closed.
	Token string `json:"token,omitempty"`
	// ID names a listener (a target) on this connection.
	ID          string          `json:"id,omitempty"`
	Doc         string          `json:"doc,omitempty"`
	Query       json.RawMessage `json:"query,omitempty"`
	ResumeAfter uint64          `json:"resumeAfter,omitempty"`
	// Resume is a resume token as a string: a query listener on a sharded
	// database resumes from the Token of its last message, one sequence
	// per shard joined by dots. It wins over ResumeAfter.
	Resume string `json:"resume,omitempty"`
}

// ServerMessage is what the gateway sends on /v1/connect. Type is one of
// the SSE event names (snapshot, change, sync, reset), or authenticated,
// error and closed. Seq is the log sequence, the target's resume token.
// For a query listener on a sharded database Seq is min(positions) * shards
// and Token, one sequence per shard joined by dots, is the resume token.
type ServerMessage struct {
	Type   string `json:"type"`
	Target string `json:"target,omitempty"`
	Seq    uint64 `json:"seq,omitempty"`
	Token  string `json:"token,omitempty"`
	Data   any    `json:"data,omitempty"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

type wsConn struct {
	conn   *websocket.Conn
	cancel context.CancelFunc
	mu     sync.Mutex
}

func (c *wsConn) write(ctx context.Context, m ServerMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := wsjson.Write(wctx, c.conn, m); err != nil {
		c.cancel() // a client that cannot keep up loses the connection
	}
}

// wsTarget is one listener on a connection; it is the listener's sink.
type wsTarget struct {
	ctx    context.Context
	c      *wsConn
	id     string
	cancel context.CancelFunc
	reauth chan reauth
}

func (t *wsTarget) send(kind string, pos position, v any) {
	m := ServerMessage{Type: kind, Target: t.id, Seq: pos.num(), Data: v}
	if pos.vec != nil {
		m.Token = pos.token()
	}
	if t.ctx.Err() != nil {
		return // unlistened: drop it, the client no longer wants it
	}
	// Not t.ctx: an unlisten that cancels it mid-write would fail the write,
	// and a failed write closes the whole connection.
	t.c.write(context.WithoutCancel(t.ctx), m)
}

// connect serves a WebSocket connection: JSON text messages, any number
// of listeners (up to MaxTargets), and tokens sent in-band, since browsers
// cannot set headers on a WebSocket. A token in the Authorization header,
// checked as on any request, also works.
func (g *Gateway) connect(w http.ResponseWriter, r *http.Request) {
	over, leave, ok := g.enter(w)
	if !ok {
		return
	}
	defer leave()
	p, exp, err := g.API.AuthenticateExpires(r)
	if err != nil {
		dataapi.WriteError(w, err)
		return
	}
	origins := g.OriginPatterns
	if len(origins) == 0 {
		// Credentials travel in messages, never in cookies, so a page on
		// another origin gains nothing it could not do with its own token.
		origins = []string{"*"}
	}
	conn, err := websocket.Accept(wsHijacker{w}, r, &websocket.AcceptOptions{OriginPatterns: origins})
	if err != nil {
		return // Accept has answered
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &wsConn{conn: conn, cancel: cancel}
	defer func() { _ = conn.CloseNow() }()
	go func() {
		select {
		case <-over:
			_ = conn.Close(websocket.StatusGoingAway, "this gateway is stopping; connect again")
		case <-ctx.Done():
		}
	}()

	attrs := metric.WithAttributes(attribute.String("stream", g.Scope.Stream()), attribute.String("transport", "websocket"))
	maxTargets := g.MaxTargets
	if maxTargets == 0 {
		maxTargets = 100
	}
	var (
		mu      sync.Mutex
		targets = map[string]*wsTarget{}
		expiry  *time.Timer
	)
	// A token in the Authorization header ends the connection when it
	// expires, as one sent in an auth message does, unless a later auth
	// message replaces it.
	if !exp.IsZero() {
		expiry = time.AfterFunc(time.Until(exp), func() {
			_ = conn.Close(CloseTokenExpired, "token expired")
		})
	}
	defer func() {
		mu.Lock()
		if expiry != nil {
			expiry.Stop()
		}
		mu.Unlock()
	}()
	// reauthAll makes np, with its live roles as of now, the connection's
	// principal and gives it to every open listener. mu is held, so a role
	// change is either in those roles or its callback, which waits for mu,
	// comes after and sees np.
	reauthAll := func(np dataapi.Principal) error {
		np, err := caller.ApplyLive(g.API.Live, np)
		if err != nil {
			return err
		}
		p = np
		for _, t := range targets {
			push(t.reauth, reauth{p: np})
		}
		return nil
	}
	refresh := func() {
		if err := reauthAll(p); err != nil {
			why := "user disabled"
			if errors.Is(err, caller.ErrSignedOut) {
				why = "signed out everywhere"
			}
			go func() { _ = conn.Close(CloseUserDisabled, why) }()
		}
	}
	defer g.watchUsers(func(uid string) {
		mu.Lock()
		defer mu.Unlock()
		if p.Concerns(uid) {
			refresh()
		}
	})()
	mu.Lock()
	refresh() // for a change since the request was authenticated
	mu.Unlock()
	fail := func(target string, err error) {
		msg := err.Error()
		if dataapi.Status(err) == http.StatusInternalServerError {
			g.logger().ErrorContext(ctx, "realtime: listener failed", "target", target, "err", err)
			msg = "internal error"
		}
		c.write(ctx, ServerMessage{Type: "error", Target: target, Status: dataapi.Status(err), Error: msg})
	}

	for {
		typ, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m ClientMessage
		if err := json.Unmarshal(raw, &m); typ != websocket.MessageText || err != nil {
			_ = conn.Close(CloseBadMessage, "messages are JSON text")
			return
		}
		switch m.Type {
		case "auth":
			np, exp, err := g.API.AuthenticateToken(ctx, m.Token)
			if err != nil {
				fail("", err)
				continue
			}
			mu.Lock()
			if err := reauthAll(np); err != nil {
				mu.Unlock()
				fail("", err)
				continue
			}
			if expiry != nil {
				expiry.Stop()
			}
			if !exp.IsZero() {
				expiry = time.AfterFunc(time.Until(exp), func() {
					_ = conn.Close(CloseTokenExpired, "token expired")
				})
			}
			mu.Unlock()
			data := map[string]any{"uid": np.ID}
			if !exp.IsZero() {
				data["expiresAt"] = exp.UTC().Format(time.RFC3339)
			}
			c.write(ctx, ServerMessage{Type: "authenticated", Data: data})
		case "listen":
			mu.Lock()
			_, dup := targets[m.ID]
			n := len(targets)
			cur := p
			mu.Unlock()
			switch {
			case m.ID == "":
				fail("", fmt.Errorf("%w: listen needs an id", dataapi.ErrBadInput))
				continue
			case dup:
				fail(m.ID, fmt.Errorf("%w: target %q is already open", dataapi.ErrBadInput, m.ID))
				continue
			case n >= maxTargets:
				fail(m.ID, fmt.Errorf("%w: at most %d listeners per connection", dataapi.ErrBadInput, maxTargets))
				continue
			}
			l, err := newListener(g, cur, m.Doc, string(m.Query), "")
			if err != nil {
				fail(m.ID, err)
				continue
			}
			g.watchRules(l)
			tctx, tcancel := context.WithCancel(ctx)
			t := &wsTarget{ctx: tctx, c: c, id: m.ID, cancel: tcancel, reauth: make(chan reauth, 1)}
			mu.Lock()
			l.p = p // it may have changed since cur; from here on reauthAll reaches t
			targets[m.ID] = t
			mu.Unlock()
			tok := m.Resume
			if tok == "" && m.ResumeAfter > 0 {
				tok = strconv.FormatUint(m.ResumeAfter, 10)
			}
			go func(tok string) {
				defer func() {
					g.unwatchRules(l)
					tcancel()
					mu.Lock()
					if targets[t.id] == t {
						delete(targets, t.id)
					}
					mu.Unlock()
				}()
				s, start, fresh, err := g.open(tctx, l, tok)
				if err != nil {
					if tctx.Err() == nil {
						fail(t.id, err)
					}
					return
				}
				if fresh {
					t.send("snapshot", start, s)
				} else {
					t.send("sync", start, start.sync())
				}
				listeners.Add(tctx, 1, attrs)
				defer listeners.Add(context.WithoutCancel(tctx), -1, attrs)
				g.follow(tctx, t, l, start, 0, t.reauth, nil)
				if ctx.Err() == nil && tctx.Err() == nil {
					c.write(ctx, ServerMessage{Type: "closed", Target: t.id})
				}
			}(tok)
		case "unlisten":
			mu.Lock()
			if t, ok := targets[m.ID]; ok {
				t.cancel()
				delete(targets, m.ID)
			}
			mu.Unlock()
		default:
			fail("", fmt.Errorf("%w: unknown message type %q", dataapi.ErrBadInput, m.Type))
		}
	}
}

// wsHijacker makes Accept hijack through clearReadTimeoutConn. The HTTP
// server starts a background read on the connection, and hijacking stops
// that read by setting a deadline in the past and then clearing it. Some
// connections, including the in-memory ones tests use, can keep the read
// marked as timed out after that clear. The next WebSocket read then fails
// with i/o timeout, the gateway closes the connection, and the client sees
// EOF before the snapshot.
type wsHijacker struct {
	http.ResponseWriter
}

func (w wsHijacker) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w wsHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("http.ResponseWriter does not implement http.Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return &clearReadTimeoutConn{Conn: conn}, rw, nil
}

// clearReadTimeoutConn retries a read that failed with a timeout after
// clearing the deadline, so a leftover hijack timeout does not end the
// WebSocket.
type clearReadTimeoutConn struct {
	net.Conn
}

func (c *clearReadTimeoutConn) Read(p []byte) (int, error) {
	for range 3 {
		n, err := c.Conn.Read(p)
		if err == nil || !isTimeout(err) {
			return n, err
		}
		_ = c.Conn.SetReadDeadline(time.Time{})
	}
	return c.Conn.Read(p)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
