package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// holdWorkloads gives the fixture the same rules as an import with
// -no-workloads makes them.
func (f *groupedRTFixture) holdWorkloads(ruleLines ...string) {
	f.t.Helper()
	opts := firestore.DefaultOptions()
	opts.Workloads = false
	res, err := firestore.Translate("rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"+
		strings.Join(ruleLines, "\n")+"\n  }\n}\n", opts)
	if err != nil {
		f.t.Fatal(err)
	}
	dir := f.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		f.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	f.api.Rules, f.api.Firestore = rules.New(rs), m
}

// groupedView is a listener on one group, over SSE or a WebSocket.
type groupedView struct {
	what  string
	first []string
	// change is the path of the next change, behind "gone " if it is a removal.
	change func() string
}

func groupedChange(ch Change) string {
	if ch.Type == Removed {
		return "gone " + ch.Path
	}
	return ch.Path
}

// listenBoth listens to a group over SSE and over a WebSocket, with more of a
// query in JSON if there is any.
func (f *groupedRTFixture) listenBoth(claims map[string]any, group string, more ...string) []groupedView {
	f.t.Helper()
	t := f.t
	q := fmt.Sprintf(`{"collectionGroup":%q,"limit":50%s}`, group, strings.Join(more, ""))
	s, status := f.openSSE(whereverToken(claims), q)
	if status != http.StatusOK {
		t.Fatalf("%v listens to %s: HTTP %d, want 200", claims, group, status)
	}
	sse := groupedView{what: fmt.Sprintf("%v over SSE", claims), first: s.firstPaths(), change: func() string {
		t.Helper()
		ev := s.next()
		var ch Change
		if err := json.Unmarshal([]byte(ev.data), &ch); err != nil || ev.name != "change" {
			t.Fatalf("event %+v (%v), want a change", ev, err)
		}
		return groupedChange(ch)
	}}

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
	read := func(kind string, into any) {
		t.Helper()
		var m ServerMessage
		if err := wsjson.Read(ctx, conn, &m); err != nil || m.Type != kind {
			t.Fatalf("%v over a WebSocket: %+v %v, want %s", claims, m, err, kind)
		}
		raw, _ := json.Marshal(m.Data)
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []ClientMessage{{Type: "auth", Token: whereverToken(claims)}, {Type: "listen", ID: "g", Query: json.RawMessage(q)}} {
		if err := wsjson.Write(ctx, conn, m); err != nil {
			t.Fatal(err)
		}
		if m.Type == "auth" {
			read("authenticated", new(any))
		}
	}
	var snap Snapshot
	read("snapshot", &snap)
	ws := groupedView{what: fmt.Sprintf("%v over a WebSocket", claims), change: func() string {
		t.Helper()
		var ch Change
		read("change", &ch)
		return groupedChange(ch)
	}}
	for _, d := range snap.Documents {
		ws.first = append(ws.first, d.Path)
	}
	return []groupedView{sse, ws}
}

// groupedHear checks what each view shows at first, and that of the writes that
// put makes it hears of heard only, in their order.
func groupedHear(t *testing.T, views []groupedView, first []string, put func(), heard ...string) {
	t.Helper()
	for _, v := range views {
		if got := slices.Sorted(slices.Values(v.first)); !slices.Equal(got, slices.Sorted(slices.Values(first))) {
			t.Errorf("%s: at first %v, want %v", v.what, got, first)
		}
	}
	put()
	for _, v := range views {
		for _, want := range heard {
			if got := v.change(); got != want {
				t.Fatalf("%s: hears of %s, want %s next", v.what, got, want)
			}
		}
	}
}

// Rules that were imported with -no-workloads hold for a workload that listens.
func TestWhereverQueryListenNoWorkloads(t *testing.T) {
	group, closed := groupedRTName("cards"), groupedRTName("closed")
	lines := []string{
		`match /{path=**}/` + group + `/{id} { allow list: if resource.data.userId == 'all'; allow write: if true; }`,
		`match /{path=**}/` + closed + `/{id} { allow list: if false; allow write: if true; }`,
		`match /sessions/{s}/` + group + `/{id} { allow list: if true; }`,
	}
	f := newGroupedRTFixture(t, lines...)
	f.holdWorkloads(lines...)
	work := map[string]any{"sub": "worker", "kind": "workload"}
	f.put("sessions/s1/"+group+"/a1", "ann", 1)
	f.put("sessions/s1/"+group+"/a2", "all", 1)
	groupedHear(t, f.listenBoth(work, group), []string{"sessions/s1/" + group + "/a2"}, func() {
		f.put("sessions/s1/"+group+"/b1", "ann", 1)
		f.put(group+"/b2", "ben", 1)
		f.put("x/y/"+group+"/b3", "all", 1)
		f.put("sessions/s1/"+group+"/a1", "ben", 2)
		f.put("sessions/s2/"+group+"/b4", "all", 1)
	}, "x/y/"+group+"/b3", "sessions/s2/"+group+"/b4")
	if _, status := f.openSSE(whereverToken(work), fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, closed)); status != http.StatusForbidden {
		t.Errorf("a group that nobody may list: HTTP %d, want 403", status)
	}
}

// A leading wildcard for some documents of the collection only, or for one below
// it, shows no write to somebody whom the match for the group doesn't show it.
func TestWhereverQueryListenNarrowWildcards(t *testing.T) {
	group, ann := groupedRTName("notes"), groupedRTName("ann")
	for _, narrow := range []string{
		"/{path=**}/rooms/{r}/" + group + "/{id}",
		"/{path=**}/rooms/r1/" + group + "/{id}",
		"/{path=**}/{room}/" + group + "/{id}",
		"/{path=**}/" + group + "/one",
		"/{path=**}/" + group + "/{id}/parts/{part}",
		"/rooms/{rest=**}",
	} {
		t.Run(strings.ReplaceAll(strings.Trim(narrow, "/"), "/", "_"), func(t *testing.T) {
			f := newGroupedRTFixture(t,
				`match /{path=**}/`+group+`/{id} { allow list: if resource.data.userId == request.auth.uid; allow write: if true; }`,
				`match `+narrow+` { allow read: if true; }`,
			)
			f.put("rooms/r1/"+group+"/a1", "ben", 1)
			f.put("rooms/r1/"+group+"/a2", ann, 1)
			var views []groupedView
			for _, who := range []map[string]any{{"sub": ann}, {"sub": "helper", "kind": "agent", "obo": ann}} {
				views = append(views, f.listenBoth(who, group)...)
			}
			groupedHear(t, views, []string{"rooms/r1/" + group + "/a2"}, func() {
				f.put("rooms/r1/"+group+"/one", "ben", 1)
				f.put("a/b/rooms/r1/"+group+"/b1", "ben", 1)
				f.put("a/b/rooms/r1/"+group+"/b2", ann, 1)
				f.put("rooms/r2/"+group+"/b3", "ben", 1)
				f.put(group+"/b4", ann, 1)
			}, "a/b/rooms/r1/"+group+"/b2", group+"/b4")
		})
	}
}

// A listener's rule can ask for the collection's name, and for a text that is
// worked out of the caller's claims.
func TestWhereverQueryListenWorksOut(t *testing.T) {
	named, other, trimmed := groupedRTName("named"), groupedRTName("other"), groupedRTName("trimmed")
	f := newGroupedRTFixture(t,
		`match /{path=**}/{coll}/{id} { allow list: if coll in ['`+named+`', 'x'] && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /{path=**}/`+trimmed+`/{id} { allow list: if resource.data.userId == request.auth.token.team.trim(); }`,
	)
	ann := map[string]any{"sub": "ann", "claims": map[string]any{"team": " red "}}
	for _, c := range []struct{ group, mine string }{{named, "ann"}, {trimmed, "red"}} {
		f.put("a/b/"+c.group+"/a1", c.mine, 1)
		f.put("a/b/"+c.group+"/a2", "ben", 1)
		groupedHear(t, f.listenBoth(ann, c.group), []string{"a/b/" + c.group + "/a1"}, func() {
			f.put("a/b/"+c.group+"/b1", "ben", 1)
			f.put("a/b/"+c.group+"/b2", c.mine, 1)
			f.put(c.group+"/b3", " red ", 1)
			f.put(c.group+"/b4", c.mine, 1)
		}, "a/b/"+c.group+"/b2", c.group+"/b4")
	}
	if _, status := f.openSSE(whereverToken(ann), fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, other)); status != http.StatusForbidden {
		t.Errorf("a group whose name isn't on the list: HTTP %d, want 403", status)
	}
}

// A document that comes to be the caller's shows up when it changes, and one
// that is no more goes, and so with one that comes to pass the query's filter.
func TestWhereverQueryListenComesAndGoes(t *testing.T) {
	group, ann, ben := groupedRTName("tasks"), groupedRTName("ann"), groupedRTName("ben")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`)
	top, deep, next := group+"/t1", "a/b/"+group+"/t2", "sessions/s1/"+group+"/t3"
	var all, high []groupedView
	who := []map[string]any{{"sub": ann}, {"sub": "helper", "kind": "agent", "obo": ann}}
	for _, claims := range who {
		high = append(high, f.listenBoth(claims, group, `,"where":[{"field":"score","op":">=","value":10}]`)...)
	}
	f.put(top, ben, 20)
	f.put(deep, ann, 5)
	for _, claims := range who {
		all = append(all, f.listenBoth(claims, group)...)
	}
	groupedHear(t, all, []string{deep}, func() {
		f.put(top, ben, 21) // still Ben's
		f.put(top, ann, 22) // given to Ann
		f.put(deep, ann, 12)
		f.put(deep, ben, 13) // and one taken from her
		f.put(next, ben, 14)
		f.put(next, ann, 3)
		f.put(next, ann, 15)
		f.put(deep, ann, 16) // given back
		f.put(top, ann, 4)
	}, top, deep, "gone "+deep, next, next, deep, top)
	groupedHear(t, high, nil, func() {}, top, deep, "gone "+deep, next, deep, "gone "+top)
}

// Reconnecting a collection-group listener with a resume token (over SSE or
// WebSocket) still applies the leading-wildcard group rules, never the rules of
// each document's fixed place, both during catch-up and for later live writes.
func TestWhereverQueryListenResume(t *testing.T) {
	group, ann, ben := groupedRTName("notes"), groupedRTName("ann"), groupedRTName("ben")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
		`match /`+group+`/{id} { allow list: if true; }`,
	)
	ann1 := "sessions/s1/" + group + "/ann1"
	ben1 := "sessions/s1/" + group + "/ben1"
	f.put(ann1, ann, 1)
	f.put(ben1, ben, 1)
	q := fmt.Sprintf(`{"collectionGroup":%q,"limit":50}`, group)
	tok := whereverToken(map[string]any{"sub": ann})

	// 1. Open an initial SSE listener, read its snapshot and resume id, then disconnect.
	sse1, status := f.openSSE(tok, q)
	if status != http.StatusOK {
		t.Fatalf("initial SSE: HTTP %d, want 200", status)
	}
	ev1 := sse1.next()
	var snap1 Snapshot
	if err := json.Unmarshal([]byte(ev1.data), &snap1); err != nil || ev1.name != "snapshot" {
		t.Fatalf("initial SSE event: %+v (%v), want snapshot", ev1, err)
	}
	if len(snap1.Documents) != 1 || snap1.Documents[0].Path != ann1 || ev1.id == "" {
		t.Fatalf("initial SSE snapshot: id=%q docs=%+v, want [%s]", ev1.id, snap1.Documents, ann1)
	}
	sse1.cancel()
	_ = sse1.resp.Body.Close()

	// 2. Open an initial WebSocket listener, read its snapshot and resume token/seq, then disconnect.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	dialWS := func() *websocket.Conn {
		t.Helper()
		conn, resp, err := websocket.Dial(ctx, "ws://fixture/v1/connect", &websocket.DialOptions{HTTPClient: f.client})
		if err != nil {
			t.Fatal(err)
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err := wsjson.Write(ctx, conn, ClientMessage{Type: "auth", Token: tok}); err != nil {
			t.Fatal(err)
		}
		var m ServerMessage
		if err := wsjson.Read(ctx, conn, &m); err != nil || m.Type != "authenticated" {
			t.Fatalf("ws auth: %+v %v", m, err)
		}
		return conn
	}
	ws1 := dialWS()
	if err := wsjson.Write(ctx, ws1, ClientMessage{Type: "listen", ID: "g", Query: json.RawMessage(q)}); err != nil {
		t.Fatal(err)
	}
	var wsSnapMsg ServerMessage
	if err := wsjson.Read(ctx, ws1, &wsSnapMsg); err != nil || wsSnapMsg.Type != "snapshot" {
		t.Fatalf("initial WS: %+v %v, want snapshot", wsSnapMsg, err)
	}
	raw, _ := json.Marshal(wsSnapMsg.Data)
	var wsSnap Snapshot
	if err := json.Unmarshal(raw, &wsSnap); err != nil || len(wsSnap.Documents) != 1 || wsSnap.Documents[0].Path != ann1 {
		t.Fatalf("initial WS snapshot: %s, want [%s]", raw, ann1)
	}
	wsResumeTok, wsResumeSeq := wsSnapMsg.Token, wsSnapMsg.Seq
	if wsResumeTok == "" && wsResumeSeq == 0 {
		t.Fatalf("initial WS snapshot has no resume token or seq: %+v", wsSnapMsg)
	}
	_ = ws1.CloseNow()

	// 3. While both listeners are disconnected, write hidden docs in fixed places
	// that allow everyone, plus one permitted doc.
	ben2 := "sessions/s2/" + group + "/ben2"
	ben3 := group + "/ben3"
	ann2 := "sessions/s2/" + group + "/ann2"
	f.put(ben2, ben, 2)
	f.put(ben3, ben, 3)
	f.put(ann2, ann, 4)

	// 4. Reconnect both listeners with their resume tokens.
	sse2, status := f.openSSEResume(tok, q, ev1.id)
	if status != http.StatusOK {
		t.Fatalf("resumed SSE: HTTP %d, want 200", status)
	}
	ws2 := dialWS()
	t.Cleanup(func() { _ = ws2.CloseNow() })
	resumeReq := ClientMessage{Type: "listen", ID: "g", Query: json.RawMessage(q), Resume: wsResumeTok}
	if resumeReq.Resume == "" {
		resumeReq.ResumeAfter = wsResumeSeq
	}
	if err := wsjson.Write(ctx, ws2, resumeReq); err != nil {
		t.Fatal(err)
	}

	// Read whatever catch-up arrives (either a fresh snapshot containing ann1+ann2,
	// or a sync followed by a change for ann2). Neither ben2 nor ben3 may appear.
	wantSnap := slices.Sorted(slices.Values([]string{ann1, ann2}))
	evCatch := sse2.next()
	if evCatch.name == "sync" {
		evCatch = sse2.next()
	}
	switch evCatch.name {
	case "snapshot":
		var s Snapshot
		if err := json.Unmarshal([]byte(evCatch.data), &s); err != nil {
			t.Fatalf("resumed SSE snapshot: %v", err)
		}
		got := make([]string, len(s.Documents))
		for i, d := range s.Documents {
			got[i] = d.Path
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), wantSnap) {
			t.Fatalf("resumed SSE snapshot has %v, want %v", got, wantSnap)
		}
	case "change":
		var ch Change
		if err := json.Unmarshal([]byte(evCatch.data), &ch); err != nil {
			t.Fatalf("resumed SSE change: %v", err)
		}
		if ch.Path != ann2 {
			t.Fatalf("resumed SSE catch-up change %s, want %s", ch.Path, ann2)
		}
	default:
		t.Fatalf("resumed SSE unexpected event %+v", evCatch)
	}

	var wsCatch ServerMessage
	if err := wsjson.Read(ctx, ws2, &wsCatch); err != nil {
		t.Fatalf("resumed WS read: %v", err)
	}
	if wsCatch.Type == "sync" {
		wsCatch = ServerMessage{}
		if err := wsjson.Read(ctx, ws2, &wsCatch); err != nil {
			t.Fatalf("resumed WS read after sync: %v", err)
		}
	}
	raw, _ = json.Marshal(wsCatch.Data)
	switch wsCatch.Type {
	case "snapshot":
		var s Snapshot
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("resumed WS snapshot: %v", err)
		}
		got := make([]string, len(s.Documents))
		for i, d := range s.Documents {
			got[i] = d.Path
		}
		if !slices.Equal(slices.Sorted(slices.Values(got)), wantSnap) {
			t.Fatalf("resumed WS snapshot has %v, want %v", got, wantSnap)
		}
	case "change":
		var ch Change
		if err := json.Unmarshal(raw, &ch); err != nil {
			t.Fatalf("resumed WS change: %v", err)
		}
		if ch.Path != ann2 {
			t.Fatalf("resumed WS catch-up change %s, want %s", ch.Path, ann2)
		}
	default:
		t.Fatalf("resumed WS unexpected message %+v", wsCatch)
	}

	// 5. Write more hidden docs in fixed places and one permitted doc while the
	// resumed listeners are live; only ann3 may arrive on either stream.
	ben4 := "sessions/s3/" + group + "/ben4"
	ben5 := group + "/ben5"
	ann3 := "a/b/" + group + "/ann3"
	f.put(ben4, ben, 5)
	f.put(ben5, ben, 6)
	f.put(ann3, ann, 7)

	evLive := sse2.next()
	var sseCh Change
	if err := json.Unmarshal([]byte(evLive.data), &sseCh); err != nil || evLive.name != "change" || sseCh.Path != ann3 {
		t.Errorf("resumed SSE live event: %+v (%v), want change for %s", evLive, err, ann3)
	}
	var wsLive ServerMessage
	if err := wsjson.Read(ctx, ws2, &wsLive); err != nil {
		t.Fatalf("resumed WS live read: %v", err)
	}
	if d, _ := wsLive.Data.(map[string]any); wsLive.Type != "change" || d["path"] != ann3 {
		t.Errorf("resumed WS live message: %+v, want change for %s", wsLive, ann3)
	}
}
