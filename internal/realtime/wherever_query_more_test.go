package realtime

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/projection"
)

// groupedRTPG is a pretend Postgres as whereverRTPG is, and it also keeps to
// the query's limit, to its order by the field score, and to its cursor.
type groupedRTPG struct {
	mu      sync.Mutex
	docs    map[string]whereverRTDoc
	applied uint64
}

var (
	groupedRTLimit  = regexp.MustCompile(` LIMIT (\d+)$`)
	groupedRTValue  = regexp.MustCompile(`fb_rank\( *'([^']*)' *::jsonb`)
	groupedRTCursor = regexp.MustCompile(`path COLLATE "C" ([<>]=?) *'([^']*)' *::text`)
)

func (s *groupedRTPG) store(t *testing.T) *projection.Store {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, fmt.Sprintf("postgres://test@%s/test?sslmode=disable&default_query_exec_mode=simple_protocol", ln.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_ = ln.Close()
	})
	return &projection.Store{Pool: pool}
}

func (s *groupedRTPG) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	be := pgproto3.NewBackend(c, c)
	if _, err := be.ReceiveStartupMessage(); err != nil {
		return
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	tx := byte('I')
	for {
		if be.Flush() != nil {
			return
		}
		m, err := be.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		tx = s.answer(be, whereverRTPlain(strings.TrimSpace(q.String)), tx)
	}
}

func (s *groupedRTPG) answer(be *pgproto3.Backend, q string, tx byte) byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.Contains(q, "FROM documents") {
		return (&whereverRTPG{applied: s.applied}).handle(be, q, tx)
	}
	docs := make([]whereverRTDoc, 0, len(s.docs))
	for _, d := range s.docs {
		docs = append(docs, d)
	}
	docs = whereverRTFilter(docs, q)
	_, order, _ := strings.Cut(q, " ORDER BY ")
	byScore := strings.Contains(order, "{score}")
	score := func(d whereverRTDoc) int {
		n, _ := d.Data["score"].(int)
		return n
	}
	compare := func(a, b whereverRTDoc) int {
		c := strings.Compare(a.Path, b.Path)
		if byScore {
			c = cmp.Or(cmp.Compare(score(a), score(b)), c)
		}
		if strings.Contains(order, " DESC") {
			return -c
		}
		return c
	}
	slices.SortFunc(docs, compare)
	if all := groupedRTCursor.FindAllStringSubmatch(q, -1); all != nil {
		cursor := all[len(all)-1]
		at := whereverRTDoc{Path: cursor[2]}
		if v := groupedRTValue.FindStringSubmatch(q); v != nil {
			n, _ := strconv.Atoi(v[1])
			at.Data = map[string]any{"score": n}
		}
		docs = slices.DeleteFunc(docs, func(d whereverRTDoc) bool {
			c := compare(d, at)
			return c < 0 || c == 0 && !strings.HasSuffix(cursor[1], "=")
		})
	}
	if m := groupedRTLimit.FindStringSubmatch(q); m != nil {
		n, _ := strconv.Atoi(m[1])
		docs = docs[:min(n, len(docs))]
	}
	fields := []pgproto3.FieldDescription{
		{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1},
		{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1},
		{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8},
		{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8},
		{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8},
		{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1},
	}
	if byScore {
		fields = append(fields, pgproto3.FieldDescription{Name: []byte("ord"), DataTypeOID: 3802, DataTypeSize: -1})
	}
	be.Send(&pgproto3.RowDescription{Fields: fields})
	now := []byte("2026-12-29 12:00:00+00")
	for _, d := range docs {
		raw, _ := json.Marshal(d.Data)
		row := [][]byte{[]byte(d.Path), raw, []byte(strconv.FormatUint(d.Seq, 10)), now, now, nil}
		if byScore {
			row = append(row, []byte(strconv.Itoa(score(d))))
		}
		be.Send(&pgproto3.DataRow{Values: row})
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(docs))})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
	return tx
}

type groupedRTFixture struct {
	*whereverRTFixture
	db *groupedRTPG
}

// newGroupedRTFixture is newWhereverRTFixture with a database that every write
// of put reaches.
func newGroupedRTFixture(t *testing.T, ruleLines ...string) *groupedRTFixture {
	t.Helper()
	f := &groupedRTFixture{newWhereverRTFixture(t, nil, ruleLines...), &groupedRTPG{docs: map[string]whereverRTDoc{}}}
	f.api.Store = f.db.store(t)
	return f
}

// put creates a document, or replaces one that is there.
func (f *groupedRTFixture) put(path, owner string, score int) {
	f.t.Helper()
	data := map[string]any{"userId": owner, "score": score}
	method := http.MethodPost
	f.db.mu.Lock()
	if _, there := f.db.docs[path]; there {
		method = http.MethodPut
	}
	f.db.mu.Unlock()
	f.write(whereverToken(map[string]any{"sub": "seed", "kind": "workload"}), method, path, data)
	f.pg.mu.Lock()
	seq := f.pg.applied
	f.pg.mu.Unlock()
	f.db.mu.Lock()
	defer f.db.mu.Unlock()
	f.db.docs[path] = whereverRTDoc{Path: path, Data: data, Seq: seq}
	f.db.applied = seq
}

func groupedRTName(word string) string { return fmt.Sprintf("%s%d", word, rand.IntN(90000)+10000) }

// firstPaths reads the snapshot that a stream starts with.
func (s *whereverSSE) firstPaths() []string {
	s.t.Helper()
	ev := s.next()
	var snap Snapshot
	if err := json.Unmarshal([]byte(ev.data), &snap); err != nil || ev.name != "snapshot" {
		s.t.Fatalf("the first event is %+v (%v), want a snapshot", ev, err)
	}
	paths := make([]string, len(snap.Documents))
	for i, d := range snap.Documents {
		paths[i] = d.Path
	}
	return paths
}

// follow applies changes to the paths that the stream showed until they are
// want, and fails when a document shows up that isn't one of allowed.
func (s *whereverSSE) follow(paths, want, allowed []string) []string {
	s.t.Helper()
	for !slices.Equal(paths, want) {
		ev := s.next()
		var ch Change
		if err := json.Unmarshal([]byte(ev.data), &ch); err != nil || ev.name != "change" {
			s.t.Fatalf("event %+v (%v), want a change on the way from %v to %v", ev, err, paths, want)
		}
		if !slices.Contains(allowed, ch.Path) {
			s.t.Fatalf("the stream shows %s, which the caller may not list", ch.Path)
		}
		paths = slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return p == ch.Path })
		if ch.Type != Removed {
			paths = slices.Insert(paths, min(ch.NewIndex, len(paths)), ch.Path)
		}
	}
	return paths
}

// An agent that acts for somebody, and that person, listen to the first two of
// a group by score. Matches for fixed places let everybody list everything
// there, and still show them nothing.
func TestWhereverQueryListenInOrder(t *testing.T) {
	group, ann, ben := groupedRTName("tasks"), groupedRTName("ann"), groupedRTName("ben")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /`+group+`/{id} { allow list: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
	)
	low, mid, high := "a/b/"+group+"/z-low", group+"/m-mid", "sessions/s1/"+group+"/a-high"
	f.put(low, ann, 10)
	f.put(mid, ann, 20)
	f.put(high, ann, 30)
	f.put(group+"/ben1", ben, 99)
	f.put("sessions/s1/"+group+"/ben2", ben, 98)
	q := fmt.Sprintf(`{"collectionGroup":%q,"orderBy":[{"field":"score","direction":"desc"}],"limit":2}`, group)
	top := "o/1/p/2/" + group + "/top"
	mine := []string{low, mid, high, top}
	type view struct {
		who    string
		stream *whereverSSE
		paths  []string
	}
	var views []view
	for who, claims := range map[string]map[string]any{
		"ann":              {"sub": ann},
		"an agent for ann": {"sub": "helper", "kind": "agent", "obo": ann},
	} {
		s, status := f.openSSE(whereverToken(claims), q)
		if status != http.StatusOK {
			t.Fatalf("%s: HTTP %d, want 200", who, status)
		}
		got := s.firstPaths()
		if want := []string{high, mid}; !slices.Equal(got, want) {
			t.Fatalf("%s sees %v at first, want %v", who, got, want)
		}
		views = append(views, view{who, s, got})
	}
	see := func(want ...string) {
		t.Helper()
		for i := range views {
			views[i].paths = views[i].stream.follow(views[i].paths, want, mine)
		}
	}
	// What is Ben's comes first by its score, and nobody else hears of it.
	f.put(group+"/ben3", ben, 97)
	f.put("sessions/s2/"+group+"/ben4", ben, 96)
	f.put("c/d/"+group+"/ben5", ben, 95)
	f.put(top, ann, 25)
	see(high, top)
	f.put(high, ann, 5)
	see(top, mid)
	f.put(top, ben, 25)
	see(mid, low)
}

// One match for everything lets listen to any group, with its condition.
func TestWhereverQueryListenCatchAll(t *testing.T) {
	group, ann := groupedRTName("logs"), groupedRTName("ann")
	f := newGroupedRTFixture(t,
		`match /{document=**} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
	)
	first, second := "a/b/"+group+"/d1", "sessions/s1/"+group+"/d2"
	f.put(first, ann, 1)
	f.put(group+"/other", "ben", 1)
	s, status := f.openSSE(whereverToken(map[string]any{"sub": ann}), fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, group))
	if status != http.StatusOK {
		t.Fatalf("HTTP %d, want 200", status)
	}
	got := s.firstPaths()
	if !slices.Equal(got, []string{first}) {
		t.Fatalf("the snapshot has %v, want %v", got, first)
	}
	f.put("sessions/s1/"+group+"/other2", "ben", 1)
	f.put(second, ann, 1)
	s.follow(got, []string{first, second}, []string{second})
}

// A workload is refused a group that no leading wildcard covers, and hears of
// everything in one that is covered.
func TestWhereverQueryListenWorkload(t *testing.T) {
	open, fixed := groupedRTName("open"), groupedRTName("fixed")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+open+`/{id} { allow list: if request.auth.uid == 'nobody'; }`,
		`match /sessions/{s}/`+fixed+`/{id} { allow read: if true; }`,
		`match /`+fixed+`/{id} { allow read: if true; }`,
	)
	work := whereverToken(map[string]any{"sub": "worker", "kind": "workload"})
	f.put("sessions/s1/"+open+"/d1", "ann", 1)
	s, status := f.openSSE(work, fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, open))
	if status != http.StatusOK {
		t.Fatalf("the open group: HTTP %d, want 200", status)
	}
	got := s.firstPaths()
	f.put(open+"/d2", "ben", 2)
	s.follow(got, []string{open + "/d2", "sessions/s1/" + open + "/d1"}, []string{open + "/d2"})
	for _, group := range []string{fixed, groupedRTName("nowhere")} {
		if _, status := f.openSSE(work, fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, group)); status != http.StatusForbidden {
			t.Errorf("the group %s, which no leading wildcard covers: HTTP %d, want 403", group, status)
		}
	}
}

// Over a WebSocket too, a match for a fixed place doesn't show a write there to
// somebody whom the rules for the group don't let list it.
func TestWhereverQueryWebSocketFixedPlaces(t *testing.T) {
	group, ann := groupedRTName("notes"), groupedRTName("ann")
	f := newGroupedRTFixture(t,
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && resource.data.userId == request.auth.uid; allow write: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
		`match /`+group+`/{id} { allow list: if true; }`,
	)
	f.put("sessions/s1/"+group+"/ben1", "ben", 1)
	f.put("sessions/s1/"+group+"/ann1", ann, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws://fixture/v1/connect", &websocket.DialOptions{HTTPClient: f.client})
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	var m ServerMessage
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "auth", Token: whereverToken(map[string]any{"sub": ann})}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, conn, &m); err != nil || m.Type != "authenticated" {
		t.Fatalf("auth: %+v %v", m, err)
	}
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "listen", ID: "g", Query: json.RawMessage(fmt.Sprintf(`{"collectionGroup":%q,"limit":9}`, group))}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, conn, &m); err != nil || m.Type != "snapshot" {
		t.Fatalf("listen: %+v %v, want a snapshot", m, err)
	}
	raw, _ := json.Marshal(m.Data)
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil || len(snap.Documents) != 1 || snap.Documents[0].Path != "sessions/s1/"+group+"/ann1" {
		t.Fatalf("the snapshot is %s, want ann's only", raw)
	}
	f.put("sessions/s2/"+group+"/ben2", "ben", 2)
	f.put(group+"/ben3", "ben", 2)
	f.put("sessions/s2/"+group+"/ann2", ann, 2)
	m = ServerMessage{}
	if err := wsjson.Read(ctx, conn, &m); err != nil {
		t.Fatal(err)
	}
	if d, _ := m.Data.(map[string]any); m.Type != "change" || d["path"] != "sessions/s2/"+group+"/ann2" {
		t.Errorf("the first change is %+v, want ann2", m)
	}
}
