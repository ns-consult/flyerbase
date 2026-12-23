package realtime

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// A gateway that ends tells its clients to connect again, and they can
// resume where they were.
func TestEnd(t *testing.T) {
	f := setup(t)
	f.write(t, "alice", "POST", "posts/a1", doc("alice", true))
	s := f.listen(t, "alice", "doc=posts/a1&consistency=strong", "")
	if ev := s.next(t); ev.kind != "snapshot" {
		t.Fatalf("%+v", ev)
	}
	c := f.dialWith(t, http.Header{dataapi.PayloadHeader: {token("alice")}})
	c.send(ClientMessage{Type: "listen", ID: "a", Doc: "posts/a1"})
	if m := c.next(); m.Type != "snapshot" {
		t.Fatalf("%+v", m)
	}

	f.gw.End()
	ev := s.next(t)
	if ev.kind != "expired" || ev.id == "" || ev.data["resumeAfter"] != ev.id {
		t.Errorf("the stream ended with %+v, want expired", ev)
	}
	if _, more := <-s.events; more {
		t.Error("the stream goes on")
	}
	var ce websocket.CloseError
	select {
	case err := <-c.err:
		if !errors.As(err, &ce) || ce.Code != websocket.StatusGoingAway {
			t.Errorf("the WebSocket ended with %v, want 1001", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the WebSocket goes on")
	}
	if m, more := <-c.msgs; more {
		t.Errorf("the WebSocket got %+v before it closed", m)
	}
	for _, path := range []string{"/v1/listen?doc=posts/a1", "/v1/connect"} {
		res, err := http.Get(f.rt.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusServiceUnavailable || res.Header.Get("Retry-After") == "" {
			t.Errorf("%s after the end: %s", path, res.Status)
		}
	}
	// Close waits for the connections, and these have ended.
	start := time.Now()
	f.gw.Close()
	if d := time.Since(start); d > closeWait/2 {
		t.Errorf("Close took %s", d)
	}

	// Another gateway takes the client on from there.
	other := &Gateway{API: f.gw.API, JS: f.gw.JS, Scope: f.gw.Scope, Heartbeat: time.Hour}
	srv := httptest.NewServer(other.Handler())
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); other.Close() })
	f2 := f
	f2.rt = srv
	r := f2.listen(t, "alice", "doc=posts/a1", ev.id)
	synced(t, r.next(t))
	f.write(t, "alice", "PATCH", "posts/a1?updateMask=title", map[string]any{"title": "new"})
	change(t, r.next(t), Modified, "posts/a1")
}
