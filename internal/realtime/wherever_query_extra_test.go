package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// A resume token on a collection-group listener still uses the leading-wildcard
// rules, not a fixed-place match that would show another person's documents.
func TestWhereverQueryExtraListenResume(t *testing.T) {
	group, ann, ben := groupedRTName("resume"), groupedRTName("ann"), groupedRTName("ben")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
		`match /`+group+`/{id} { allow list: if true; }`,
	)
	ann1 := "sessions/s1/" + group + "/ann1"
	f.put(ann1, ann, 1)
	f.put("sessions/s1/"+group+"/ben1", ben, 1)
	q := fmt.Sprintf(`{"collectionGroup":%q,"limit":50}`, group)
	tok := whereverToken(map[string]any{"sub": ann})

	sse, status := f.openSSE(tok, q)
	if status != http.StatusOK {
		t.Fatalf("SSE: HTTP %d", status)
	}
	ev := sse.next()
	if ev.name != "snapshot" || ev.id == "" {
		t.Fatalf("SSE first event %+v, want snapshot with id", ev)
	}
	resume := ev.id
	sse.cancel()
	_ = sse.resp.Body.Close()

	f.put("sessions/s2/"+group+"/ben2", ben, 2)
	f.put(group+"/ben3", ben, 3)
	ann2 := "sessions/s2/" + group + "/ann2"
	f.put(ann2, ann, 4)

	sse2, status := f.openSSEResume(tok, q, resume)
	if status != http.StatusOK {
		t.Fatalf("resumed SSE: HTTP %d", status)
	}
	got := sse2.next()
	if got.name == "sync" {
		got = sse2.next()
	}
	switch got.name {
	case "snapshot":
		var s Snapshot
		if err := json.Unmarshal([]byte(got.data), &s); err != nil {
			t.Fatal(err)
		}
		for _, d := range s.Documents {
			if d.Path != ann1 && d.Path != ann2 {
				t.Errorf("resumed SSE snapshot has %s, which the group rules hide", d.Path)
			}
		}
	case "change":
		var ch Change
		if err := json.Unmarshal([]byte(got.data), &ch); err != nil || ch.Path != ann2 {
			t.Errorf("resumed SSE catch-up %+v (%v), want %s", got, err, ann2)
		}
	default:
		t.Fatalf("resumed SSE unexpected %+v", got)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	conn, resp, err := websocket.Dial(ctx, "ws://fixture/v1/connect", &websocket.DialOptions{HTTPClient: f.client})
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "auth", Token: tok}); err != nil {
		t.Fatal(err)
	}
	var auth ServerMessage
	if err := wsjson.Read(ctx, conn, &auth); err != nil || auth.Type != "authenticated" {
		t.Fatalf("ws auth: %+v %v", auth, err)
	}
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "listen", ID: "g", Query: json.RawMessage(q)}); err != nil {
		t.Fatal(err)
	}
	var snapMsg ServerMessage
	if err := wsjson.Read(ctx, conn, &snapMsg); err != nil || snapMsg.Type != "snapshot" {
		t.Fatalf("ws snapshot: %+v %v", snapMsg, err)
	}
	wsTok, wsSeq := snapMsg.Token, snapMsg.Seq
	_ = conn.CloseNow()

	f.put("sessions/s3/"+group+"/ben4", ben, 5)
	ann3 := "a/b/" + group + "/ann3"
	f.put(ann3, ann, 6)

	conn2, resp2, err := websocket.Dial(ctx, "ws://fixture/v1/connect", &websocket.DialOptions{HTTPClient: f.client})
	if err != nil {
		t.Fatal(err)
	}
	if resp2 != nil && resp2.Body != nil {
		_ = resp2.Body.Close()
	}
	t.Cleanup(func() { _ = conn2.CloseNow() })
	if err := wsjson.Write(ctx, conn2, ClientMessage{Type: "auth", Token: tok}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, conn2, &auth); err != nil {
		t.Fatal(err)
	}
	resumeMsg := ClientMessage{Type: "listen", ID: "g2", Query: json.RawMessage(q), Resume: wsTok, ResumeAfter: wsSeq}
	if err := wsjson.Write(ctx, conn2, resumeMsg); err != nil {
		t.Fatal(err)
	}
	var catch ServerMessage
	if err := wsjson.Read(ctx, conn2, &catch); err != nil {
		t.Fatal(err)
	}
	if catch.Type == "sync" {
		if err := wsjson.Read(ctx, conn2, &catch); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(catch.Data)
	switch catch.Type {
	case "snapshot":
		var s Snapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		for _, d := range s.Documents {
			if d.Path != ann1 && d.Path != ann2 && d.Path != ann3 {
				t.Errorf("resumed WS snapshot has %s, which the group rules hide", d.Path)
			}
		}
	case "change":
		var ch Change
		if err := json.Unmarshal(raw, &ch); err != nil {
			t.Fatal(err)
		}
		if ch.Path != ann2 && ch.Path != ann3 {
			t.Errorf("resumed WS catch-up %s, want a permitted document", ch.Path)
		}
	default:
		t.Fatalf("resumed WS unexpected %+v", catch)
	}
}
