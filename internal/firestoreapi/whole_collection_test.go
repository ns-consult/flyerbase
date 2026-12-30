package firestoreapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/nulchar"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
)

func wholeRandName(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func wholeAdminCtx(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
}

func wholeGuestCtx(ctx context.Context) context.Context {
	return ctx
}

func wholeUserCtx(ctx context.Context, uid string) context.Context {
	payload, _ := json.Marshal(map[string]any{"sub": uid, "user_id": uid})
	tok := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(payload) + "."
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok))
}

// wholeFakeData is an in-memory Data API server for testing firestoreapi
// without Postgres. It unmarshals /v1/query directly into query.Query so
// any new fields on query.Query work automatically, runs query.Normalize,
// query.Compile (verifying no NUL in SQL args), q.Scope, query.Match,
// query.Compare, and query.DecodeCursor, and denies non-admin callers.
type wholeFakeData struct {
	mu   sync.Mutex
	seq  uint64
	docs map[string]fbDoc
	t    *testing.T
}

func newWholeFakeData(t *testing.T) *wholeFakeData {
	t.Helper()
	return &wholeFakeData{
		seq:  1,
		docs: map[string]fbDoc{},
		t:    t,
	}
}

func (f *wholeFakeData) seed(path string, data map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.docs[path] = fbDoc{Path: path, Data: data, Version: f.seq}
}

func (f *wholeFakeData) exists(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.docs[path]
	return ok
}

func (f *wholeFakeData) callerClaims(r *http.Request) (sub string, isAdmin bool) {
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || tok == "" {
		return "", false
	}
	payload := tok
	if parts := strings.Split(tok, "."); len(parts) == 3 {
		payload = parts[1]
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil {
		return "", false
	}
	var claims struct {
		Sub   string   `json:"sub"`
		Roles []string `json:"roles"`
	}
	_ = json.Unmarshal(raw, &claims)
	return claims.Sub, slices.Contains(claims.Roles, "admin")
}

func (f *wholeFakeData) allow(_ context.Context, r *http.Request, _, _ string) bool {
	_, isAdmin := f.callerClaims(r)
	return isAdmin
}

func wholeWriteErr(w http.ResponseWriter, code int, errCode, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": errCode, "message": msg})
}

func wholeArgsContainNUL(args []any) bool {
	for _, a := range args {
		switch v := a.(type) {
		case string:
			if nulchar.In(v) {
				return true
			}
		case []string:
			for _, s := range v {
				if nulchar.In(s) {
					return true
				}
			}
		default:
			if nulchar.In(v) {
				return true
			}
		}
	}
	return false
}

func (f *wholeFakeData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/query":
		f.handleQuery(w, r)
	case r.Method == http.MethodPost && (r.URL.Path == "/v1/batch" || r.URL.Path == "/v1/transactions/commit"):
		f.handleCommit(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1/documents/"):
		f.handleDoc(w, r)
	default:
		wholeWriteErr(w, http.StatusNotFound, "not_found", "unknown route "+r.URL.Path)
	}
}

func (f *wholeFakeData) handleDoc(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
	if nulchar.In(p) {
		wholeWriteErr(w, http.StatusBadRequest, "bad_input", "path holds a NUL character")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		if !f.allow(r.Context(), r, "get", p) {
			wholeWriteErr(w, http.StatusForbidden, "permission_denied", "denied")
			return
		}
		d, ok := f.docs[p]
		if !ok {
			wholeWriteErr(w, http.StatusNotFound, "not_found", "missing")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(d)
	case http.MethodDelete:
		if !f.allow(r.Context(), r, "delete", p) {
			wholeWriteErr(w, http.StatusForbidden, "permission_denied", "denied")
			return
		}
		delete(f.docs, p)
		w.WriteHeader(http.StatusNoContent)
	default:
		wholeWriteErr(w, http.StatusMethodNotAllowed, "method_not_allowed", r.Method)
	}
}

func (f *wholeFakeData) handleCommit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Writes []fbWrite `json:"writes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var res fbCommitResult
	res.TransactionID = "tx-" + strconv.FormatUint(f.seq+1, 10)
	for _, wr := range body.Writes {
		if nulchar.In(wr.Path) {
			wholeWriteErr(w, http.StatusBadRequest, "bad_input", "path holds a NUL character")
			return
		}
		if nulchar.In(wr.Data) {
			wholeWriteErr(w, http.StatusBadRequest, "bad_input", "field holds a NUL character")
			return
		}
		action := "update"
		switch wr.Op {
		case "delete":
			action = "delete"
		case "create":
			action = "create"
		case "set":
			if _, ok := f.docs[wr.Path]; !ok {
				action = "create"
			}
		}
		if !f.allow(r.Context(), r, action, wr.Path) {
			wholeWriteErr(w, http.StatusForbidden, "permission_denied", "denied "+action+" on "+wr.Path)
			return
		}
	}
	for _, wr := range body.Writes {
		f.seq++
		switch wr.Op {
		case "delete":
			delete(f.docs, wr.Path)
		case "set", "create", "update":
			data := wr.Data
			if data == nil {
				data = map[string]any{}
			}
			f.docs[wr.Path] = fbDoc{Path: wr.Path, Data: data, Types: wr.Types, Version: f.seq}
		}
		res.Writes = append(res.Writes, struct {
			Path             string `json:"path"`
			Version          uint64 `json:"version"`
			TransformResults []any  `json:"transformResults"`
		}{Path: wr.Path, Version: f.seq})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (f *wholeFakeData) handleQuery(w http.ResponseWriter, r *http.Request) {
	var q query.Query
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
		return
	}
	nq, err := q.Normalize()
	if err != nil {
		wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
		return
	}
	compiled, err := query.Compile(nq, "documents", nil)
	if err != nil {
		wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
		return
	}
	if wholeArgsContainNUL(compiled.Args) {
		wholeWriteErr(w, http.StatusInternalServerError, "internal", "compiled SQL args contain NUL byte")
		return
	}

	var cur query.Cursor
	hasCur := false
	inclusive := false
	if tok := nq.StartAt + nq.StartAfter; tok != "" {
		c, err := query.DecodeCursor(tok)
		if err != nil {
			wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
			return
		}
		cur = c
		hasCur = true
		inclusive = nq.StartAt != ""
	}

	f.mu.Lock()
	var matched []fbDoc
	for _, d := range f.docs {
		if !nq.Scope(d.Path) {
			continue
		}
		qd := query.Document{Path: d.Path, Data: d.Data, Types: d.Types}
		if !query.Match(nq, qd) {
			continue
		}
		matched = append(matched, d)
	}
	readAt := f.seq
	f.mu.Unlock()

	slices.SortFunc(matched, func(a, b fbDoc) int {
		c, _ := query.Compare(nq,
			query.Document{Path: a.Path, Data: a.Data, Types: a.Types},
			query.Document{Path: b.Path, Data: b.Data, Types: b.Types})
		return c
	})

	if hasCur {
		curData := map[string]any{}
		for i, o := range nq.FieldOrders() {
			if i < len(cur.Values) {
				var v any
				_ = json.Unmarshal(cur.Values[i], &v)
				curData[o.Field] = v
			}
		}
		curDoc := query.Document{Path: cur.Path, Data: curData}
		filtered := matched[:0]
		for _, d := range matched {
			c, _ := query.Compare(nq, query.Document{Path: d.Path, Data: d.Data, Types: d.Types}, curDoc)
			if inclusive && c >= 0 || !inclusive && c > 0 {
				filtered = append(filtered, d)
			}
		}
		matched = filtered
	}

	var nextCursor string
	if len(matched) > nq.Limit {
		matched = matched[:nq.Limit]
		last := matched[len(matched)-1]
		lc := query.Cursor{Path: last.Path}
		for _, o := range nq.FieldOrders() {
			v, _ := query.Lookup(last.Data, o.Field)
			raw, _ := json.Marshal(v)
			lc.Add(o.Field, raw, last.Types)
		}
		nextCursor = lc.Encode()
	}

	// Enforce rules: if caller may not list a returned document (or any document
	// when rules deny all), return 403.
	if _, isAdmin := f.callerClaims(r); !isAdmin {
		if len(matched) == 0 {
			wholeWriteErr(w, http.StatusForbidden, "permission_denied", "rules deny listing")
			return
		}
		for _, d := range matched {
			if !f.allow(r.Context(), r, "list", d.Path) {
				wholeWriteErr(w, http.StatusForbidden, "permission_denied", "cannot list "+d.Path)
				return
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(fbQueryResult{
		Documents:  matched,
		ReadAt:     readAt,
		NextCursor: nextCursor,
	})
}

type wholeEnv struct {
	t    *testing.T
	ctx  context.Context
	data *wholeFakeData
	c    pb.FirestoreClient
	db   string
	root string
}

func newWholeEnv(t *testing.T) *wholeEnv {
	t.Helper()
	// Deny non-admin callers on every document; admin ("Bearer owner") is allowed.
	data := newWholeFakeData(t)
	fb := httptest.NewServer(data)
	t.Cleanup(fb.Close)

	g := grpc.NewServer()
	New(Config{Flyerbase: fb.URL, Realtime: fb.URL, Emulator: true}).Register(g)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	db := "projects/demo-" + wholeRandName("p") + "/databases/(default)"
	return &wholeEnv{t: t, ctx: ctx, data: data, c: pb.NewFirestoreClient(conn), db: db, root: db + "/documents"}
}

func (e *wholeEnv) runQuery(ctx context.Context, parent string, sq *pb.StructuredQuery) ([]string, error) {
	st, err := e.c.RunQuery(ctx, &pb.RunQueryRequest{
		Parent:    parent,
		QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: sq},
	})
	if err != nil {
		return nil, err
	}
	var paths []string
	for {
		msg, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return paths, nil
		}
		if err != nil {
			return nil, err
		}
		if d := msg.GetDocument(); d != nil {
			paths = append(paths, relPath(d.GetName()))
		}
	}
}

func wholeRefVal(name string) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: name}}
}

func wholeNameFilter(op pb.StructuredQuery_FieldFilter_Operator, ref string) *pb.StructuredQuery_Filter {
	return &pb.StructuredQuery_Filter{
		FilterType: &pb.StructuredQuery_Filter_FieldFilter{
			FieldFilter: &pb.StructuredQuery_FieldFilter{
				Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"},
				Op:    op,
				Value: wholeRefVal(ref),
			},
		},
	}
}

func wholeRecursiveQuery(root, coll string, limit int32, startAfter string) *pb.StructuredQuery {
	sq := &pb.StructuredQuery{
		Select: &pb.StructuredQuery_Projection{
			Fields: []*pb.StructuredQuery_FieldReference{{FieldPath: "__name__"}},
		},
		From: []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		Where: &pb.StructuredQuery_Filter{
			FilterType: &pb.StructuredQuery_Filter_CompositeFilter{
				CompositeFilter: &pb.StructuredQuery_CompositeFilter{
					Op: pb.StructuredQuery_CompositeFilter_AND,
					Filters: []*pb.StructuredQuery_Filter{
						wholeNameFilter(pb.StructuredQuery_FieldFilter_GREATER_THAN_OR_EQUAL, root+"/"+coll+"/__id-9223372036854775808__"),
						wholeNameFilter(pb.StructuredQuery_FieldFilter_LESS_THAN, root+"/"+coll+"\x00/__id-9223372036854775808__"),
					},
				},
			},
		},
		OrderBy: []*pb.StructuredQuery_Order{
			{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING},
		},
	}
	if limit > 0 {
		sq.Limit = wrapperspb.Int32(limit)
	}
	if startAfter != "" {
		sq.StartAt = &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + startAfter)}, Before: false}
	}
	return sq
}

// TestWholeRecursiveDeleteCollection sends the Admin SDK's recursiveDelete
// queries (kindless allDescendants with NUL upper bound in filter and cursor),
// verifies Firestore document order including subcollections under missing
// intermediate documents, deletes them via BatchWrite, and verifies that a
// sibling collection with the same prefix (sessions2) stays intact.
func TestWholeRecursiveDeleteCollection(t *testing.T) {
	e := newWholeEnv(t)
	coll := wholeRandName("sessions_")
	sibling := coll + "2"

	// Seed documents: nested subcollections, hyphenated id (a-2 vs a/events/e1),
	// missing intermediate docs (ghost and ghost/logs/l2 do not exist), and sibling.
	want := []string{
		coll + "/a",
		coll + "/a/events/e1",
		coll + "/a/z_sub/z1",
		coll + "/a-2",
		coll + "/b",
		coll + "/ghost/logs/l1",
		coll + "/ghost/logs/l2/deep/d1",
	}
	keep := []string{
		sibling + "/k1",
		sibling + "/k1/sub/k2",
		"other/o1",
	}
	for _, p := range append(slices.Clone(want), keep...) {
		e.data.seed(p, map[string]any{"v": p})
	}

	admin := wholeAdminCtx(e.ctx)

	// 1. Filter-bounded kindless query (what Admin SDK recursiveDelete sends).
	got, err := e.runQuery(admin, e.root, wholeRecursiveQuery(e.root, coll, 0, ""))
	if err != nil {
		t.Fatalf("RunQuery(filter NUL bound): %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("RunQuery(filter NUL bound):\ngot:  %v\nwant: %v", got, want)
	}

	// 2. Cursor-bounded kindless query with NUL in StartAt and EndAt cursors.
	cursorQ := &pb.StructuredQuery{
		Select:  &pb.StructuredQuery_Projection{Fields: []*pb.StructuredQuery_FieldReference{{FieldPath: "__name__"}}},
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
		StartAt: &pb.Cursor{Values: []*pb.Value{wholeRefVal(e.root + "/" + coll + "/\x00")}, Before: true},
		EndAt:   &pb.Cursor{Values: []*pb.Value{wholeRefVal(e.root + "/" + coll + "\x00/\x00")}, Before: true},
	}
	gotCur, err := e.runQuery(admin, e.root, cursorQ)
	if err != nil {
		t.Fatalf("RunQuery(cursor NUL bound): %v", err)
	}
	if !slices.Equal(gotCur, want) {
		t.Fatalf("RunQuery(cursor NUL bound):\ngot:  %v\nwant: %v", gotCur, want)
	}

	// 2b. EndAt (inclusive, Before=false) on a prefix document path stops before its subcollections.
	prefixEndQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
		StartAt: &pb.Cursor{Values: []*pb.Value{wholeRefVal(e.root + "/" + coll + "/a")}, Before: true},
		EndAt:   &pb.Cursor{Values: []*pb.Value{wholeRefVal(e.root + "/" + coll + "/a")}, Before: false},
	}
	gotPrefixEnd, err := e.runQuery(admin, e.root, prefixEndQ)
	if err != nil {
		t.Fatalf("RunQuery(prefix EndAt): %v", err)
	}
	if wantPrefix := []string{coll + "/a"}; !slices.Equal(gotPrefixEnd, wantPrefix) {
		t.Fatalf("RunQuery(prefix EndAt): got %v, want %v", gotPrefixEnd, wantPrefix)
	}

	// 3. Delete every returned document with BatchWrite (as BulkWriter / recursiveDelete does).
	var writes []*pb.Write
	for _, p := range got {
		writes = append(writes, &pb.Write{Operation: &pb.Write_Delete{Delete: e.root + "/" + p}})
	}
	bw, err := e.c.BatchWrite(admin, &pb.BatchWriteRequest{Database: e.db, Writes: writes})
	if err != nil {
		t.Fatalf("BatchWrite delete: %v", err)
	}
	for i, st := range bw.GetStatus() {
		if st.GetCode() != 0 {
			t.Fatalf("BatchWrite delete[%d] failed: %v", i, st)
		}
	}

	// Everything under coll is gone; sibling (sessions2) and other stay.
	for _, p := range want {
		if e.data.exists(p) {
			t.Errorf("document %q was not deleted", p)
		}
	}
	for _, p := range keep {
		if !e.data.exists(p) {
			t.Errorf("sibling/other document %q was unexpectedly deleted", p)
		}
	}
}

// TestWholeKindlessBelowDocumentAndPaging checks kindless queries below a
// document path (including a document that does not exist itself), ascending
// and descending order, and multi-page iteration with StartAfter cursors.
func TestWholeKindlessBelowDocumentAndPaging(t *testing.T) {
	e := newWholeEnv(t)
	coll := wholeRandName("items_")
	ghost := coll + "/ghost"

	// ghost itself does not exist, nor does ghost/logs/m2.
	wantUnderGhost := []string{
		ghost + "/a_sub/d1",
		ghost + "/a_sub/d2",
		ghost + "/logs/m1",
		ghost + "/logs/m2/deep/x1",
		ghost + "/logs/m2/deep/x2",
		ghost + "/logs/m2-extra",
		ghost + "/z_sub/z1",
	}
	outside := []string{
		coll + "/ghost2/a_sub/d1",
		coll + "/other",
		coll + "2/ghost/a_sub/d1",
	}
	for _, p := range append(slices.Clone(wantUnderGhost), outside...) {
		e.data.seed(p, map[string]any{"v": p})
	}

	admin := wholeAdminCtx(e.ctx)

	// 1. Kindless query with Parent = .../documents/<coll>/ghost (missing intermediate doc).
	kindlessBelow := &pb.StructuredQuery{
		Select:  &pb.StructuredQuery_Projection{Fields: []*pb.StructuredQuery_FieldReference{{FieldPath: "__name__"}}},
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
	}
	gotBelow, err := e.runQuery(admin, e.root+"/"+ghost, kindlessBelow)
	if err != nil {
		t.Fatalf("RunQuery(kindless below missing doc): %v", err)
	}
	if !slices.Equal(gotBelow, wantUnderGhost) {
		t.Fatalf("RunQuery(kindless below missing doc):\ngot:  %v\nwant: %v", gotBelow, wantUnderGhost)
	}

	// 2. Descending order below the same path.
	descQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_DESCENDING}},
	}
	gotDesc, err := e.runQuery(admin, e.root+"/"+ghost, descQ)
	if err != nil {
		t.Fatalf("RunQuery(kindless desc): %v", err)
	}
	wantDesc := slices.Clone(wantUnderGhost)
	slices.Reverse(wantDesc)
	if !slices.Equal(gotDesc, wantDesc) {
		t.Fatalf("RunQuery(kindless desc):\ngot:  %v\nwant: %v", gotDesc, wantDesc)
	}

	// 3. Multi-page collection traversal across 9 documents -> multiple pages.
	pageSize := int32(2 + rand.IntN(3))
	var paged []string
	var after string
	pages := 0
	for {
		page, err := e.runQuery(admin, e.root, wholeRecursiveQuery(e.root, coll, pageSize, after))
		if err != nil {
			t.Fatalf("RunQuery(page %d): %v", pages+1, err)
		}
		pages++
		paged = append(paged, page...)
		if len(page) < int(pageSize) {
			break
		}
		after = page[len(page)-1]
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if pages < 2 {
		t.Errorf("expected at least 2 pages with limit=%d over 9 docs, got %d", pageSize, pages)
	}
	wantAllColl := append(slices.Clone(wantUnderGhost), coll+"/ghost2/a_sub/d1", coll+"/other")
	if !slices.Equal(paged, wantAllColl) {
		t.Fatalf("paged results:\ngot:  %v\nwant: %v", paged, wantAllColl)
	}
}

// TestWholePermissionsAndNULRefused checks that callers who may not list or
// delete still receive PermissionDenied, and that NUL in document fields,
// written document names, or non-__name__ filters is still refused.
func TestWholePermissionsAndNULRefused(t *testing.T) {
	e := newWholeEnv(t)
	coll := wholeRandName("secret_")
	docPath := coll + "/s1"
	e.data.seed(docPath, map[string]any{"title": "private"})

	// 1. Guest and unprivileged user cannot list or delete via recursiveDelete queries.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"guest", wholeGuestCtx(e.ctx)},
		{"user", wholeUserCtx(e.ctx, "mallory")},
	} {
		_, err := e.runQuery(tc.ctx, e.root, wholeRecursiveQuery(e.root, coll, 0, ""))
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s RunQuery(recursiveDelete): got %v, want PermissionDenied", tc.name, err)
		}
		_, err = e.c.Commit(tc.ctx, &pb.CommitRequest{
			Database: e.db,
			Writes:   []*pb.Write{{Operation: &pb.Write_Delete{Delete: e.root + "/" + docPath}}},
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s Commit(delete): got %v, want PermissionDenied", tc.name, err)
		}
	}
	if !e.data.exists(docPath) {
		t.Fatalf("document %q was deleted by unauthorized caller", docPath)
	}

	// 2. NUL in written document name, document field, or regular field filter is refused.
	admin := wholeAdminCtx(e.ctx)
	strVal := func(s string) *pb.Value { return &pb.Value{ValueType: &pb.Value_StringValue{StringValue: s}} }

	if _, err := e.c.Commit(admin, &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   e.root + "/" + coll + "/bad\x00name",
			Fields: map[string]*pb.Value{"title": strVal("ok")},
		}}}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Commit(NUL in doc name): got %v, want InvalidArgument", err)
	}

	if _, err := e.c.Commit(admin, &pb.CommitRequest{
		Database: e.db,
		Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   e.root + "/" + coll + "/okname",
			Fields: map[string]*pb.Value{"title": strVal("bad\x00val")},
		}}}},
	}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Commit(NUL in field value): got %v, want InvalidArgument", err)
	}

	badField := wholeRandName("fld_")
	badFieldFilterQ := &pb.StructuredQuery{
		From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
		Where: &pb.StructuredQuery_Filter{
			FilterType: &pb.StructuredQuery_Filter_FieldFilter{
				FieldFilter: &pb.StructuredQuery_FieldFilter{
					Field: &pb.StructuredQuery_FieldReference{FieldPath: badField},
					Op:    pb.StructuredQuery_FieldFilter_LESS_THAN,
					Value: strVal(wholeRandName("v") + "\x00"),
				},
			},
		},
	}
	if _, err := e.runQuery(admin, e.root, badFieldFilterQ); status.Code(err) != codes.InvalidArgument {
		t.Errorf("RunQuery(NUL in field filter): got %v, want InvalidArgument", err)
	}
}

// TestWholeUnchanged checks that normal single-collection and collection-group
// queries continue to behave as before.
func TestWholeUnchanged(t *testing.T) {
	e := newWholeEnv(t)
	coll := wholeRandName("notes_")
	e.data.seed(coll+"/n1", map[string]any{"tag": "a"})
	e.data.seed(coll+"/n2", map[string]any{"tag": "b"})
	e.data.seed(coll+"/n1/replies/r1", map[string]any{"tag": "a"})

	admin := wholeAdminCtx(e.ctx)
	got, err := e.runQuery(admin, e.root, &pb.StructuredQuery{
		From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
	})
	if err != nil {
		t.Fatalf("single collection query: %v", err)
	}
	if want := []string{coll + "/n1", coll + "/n2"}; !slices.Equal(got, want) {
		t.Errorf("single collection got %v, want %v", got, want)
	}

	gotGroup, err := e.runQuery(admin, e.root, &pb.StructuredQuery{
		From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "replies", AllDescendants: true}},
	})
	if err != nil {
		t.Fatalf("collection group query: %v", err)
	}
	if want := []string{coll + "/n1/replies/r1"}; !slices.Equal(gotGroup, want) {
		t.Errorf("collection group got %v, want %v", gotGroup, want)
	}
}

// TestWholeDemo prints the recursiveDelete query result and deletion outcome
// for sessions (with a subcollection under a missing document) beside sessions2.
func TestWholeDemo(t *testing.T) {
	e := newWholeEnv(t)
	for _, p := range []string{
		"sessions/a",
		"sessions/a/events/e1",
		"sessions/a-2",
		"sessions/ghost/logs/l1",
		"sessions2/keep",
	} {
		e.data.seed(p, map[string]any{"v": p})
	}
	admin := wholeAdminCtx(e.ctx)

	got, err := e.runQuery(admin, e.root, wholeRecursiveQuery(e.root, "sessions", 0, ""))
	if err != nil {
		fmt.Printf("RunQuery(recursiveDelete sessions) error: %v\n", err)
		t.Fatalf("RunQuery failed: %v", err)
	}
	fmt.Printf("RunQuery(recursiveDelete sessions) -> %v\n", got)

	var writes []*pb.Write
	for _, p := range got {
		writes = append(writes, &pb.Write{Operation: &pb.Write_Delete{Delete: e.root + "/" + p}})
	}
	if _, err := e.c.BatchWrite(admin, &pb.BatchWriteRequest{Database: e.db, Writes: writes}); err != nil {
		fmt.Printf("BatchWrite error: %v\n", err)
		t.Fatalf("BatchWrite failed: %v", err)
	}
	fmt.Printf("deleted %d documents; sessions2/keep exists=%v\n", len(got), e.data.exists("sessions2/keep"))

	want := []string{"sessions/a", "sessions/a/events/e1", "sessions/a-2", "sessions/ghost/logs/l1"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !e.data.exists("sessions2/keep") {
		t.Fatal("sessions2/keep was deleted")
	}
}

func wholeCedarEngine(t *testing.T) *rules.Engine {
	t.Helper()
	dir := t.TempDir()
	schema := `entity User = { roles: Set<String> };
entity Guest;
entity Collection;
entity Doc in [Collection];
type RequestContext = { now: datetime, limit?: Long };
action get, list, create, update, delete appliesTo {
  principal: [User, Guest],
  resource: [Doc],
  context: RequestContext,
};
`
	policies := `
@id("admin-all")
permit (principal is User, action, resource is Doc)
when { principal.roles.contains("admin") };

@id("reader-list-only")
permit (principal == User::"reader", action in [Action::"get", Action::"list"], resource is Doc);
`
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "allow.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs)
}

func wholeCedarPrincipal(r *http.Request) rules.Ref {
	auth := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || tok == "" {
		return rules.Ref{Type: "Guest", ID: "anonymous"}
	}
	payload := tok
	if parts := strings.Split(tok, "."); len(parts) == 3 {
		payload = parts[1]
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil {
		return rules.Ref{Type: "Guest", ID: "anonymous"}
	}
	var claims struct {
		Sub   string   `json:"sub"`
		Roles []string `json:"roles"`
	}
	if json.Unmarshal(raw, &claims) != nil || claims.Sub == "" {
		return rules.Ref{Type: "Guest", ID: "anonymous"}
	}
	roles := make([]any, len(claims.Roles))
	for i, role := range claims.Roles {
		roles[i] = role
	}
	return rules.Ref{Type: "User", ID: claims.Sub, Properties: map[string]any{"roles": roles}}
}

// TestWholeClosingEndCursorAndRealRules closes attack gaps in firestoreapi:
// checks plain (non-NUL) EndAt cursors on hyphenated document names in
// Firestore segment order (asc & desc), checks dataapi.QueryRequest JSON
// compatibility, and checks list/delete permissions against a real Cedar
// rules.Engine with randomized collections.
func TestWholeClosingEndCursorAndRealRules(t *testing.T) {
	eng := wholeCedarEngine(t)
	inner := newWholeFakeData(t)

	var (
		lastMu       sync.Mutex
		lastNorm     query.Query
		lastCompiled query.Compiled
	)

	// Wrap inner with strict dataapi.QueryRequest decoding, SQL capture, and real Cedar rules enforcement.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subj := wholeCedarPrincipal(r)
		evalDoc := func(action, docPath string) bool {
			top := strings.SplitN(strings.Trim(docPath, "/"), "/", 2)[0]
			d, err := eng.Evaluate(r.Context(), rules.Request{
				Subject:  subj,
				Action:   action,
				Resource: rules.Ref{Type: "Doc", ID: docPath, Parents: []rules.Ref{{Type: "Collection", ID: top}}},
				Context:  map[string]any{"now": time.Now().UTC()},
			})
			return err == nil && d.Allow
		}

		if r.Method == http.MethodPost && r.URL.Path == "/v1/query" {
			rawBody, err := io.ReadAll(r.Body)
			if err != nil {
				wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
				return
			}
			var dq dataapi.QueryRequest
			dec := json.NewDecoder(bytes.NewReader(rawBody))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&dq); err != nil {
				wholeWriteErr(w, http.StatusBadRequest, "bad_input", "dataapi.QueryRequest decode: "+err.Error())
				return
			}
			if nq, nerr := dq.Normalize(); nerr == nil {
				if comp, cerr := query.Compile(nq, "documents", nil); cerr == nil {
					lastMu.Lock()
					lastNorm = nq
					lastCompiled = comp
					lastMu.Unlock()
				}
			}
			// Check real Cedar list permission before forwarding.
			if !evalDoc("list", "probe/doc") {
				wholeWriteErr(w, http.StatusForbidden, "permission_denied", "cedar rules deny list")
				return
			}
			// Forward to inner with admin auth (since Cedar already authorized list).
			r2 := r.Clone(r.Context())
			r2.Body = io.NopCloser(bytes.NewReader(rawBody))
			r2.Header = r.Header.Clone()
			r2.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","roles":["admin"]}`)))
			inner.ServeHTTP(w, r2)
			return
		}

		if r.Method == http.MethodPost && (r.URL.Path == "/v1/batch" || r.URL.Path == "/v1/transactions/commit") {
			rawBody, err := io.ReadAll(r.Body)
			if err != nil {
				wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
				return
			}
			var body struct {
				Writes []fbWrite `json:"writes"`
			}
			if err := json.Unmarshal(rawBody, &body); err != nil {
				wholeWriteErr(w, http.StatusBadRequest, "bad_input", err.Error())
				return
			}
			for _, wr := range body.Writes {
				act := "update"
				if wr.Op == "delete" {
					act = "delete"
				}
				if !evalDoc(act, wr.Path) {
					wholeWriteErr(w, http.StatusForbidden, "permission_denied", "cedar rules deny "+act+" on "+wr.Path)
					return
				}
			}
			r2 := r.Clone(r.Context())
			r2.Body = io.NopCloser(bytes.NewReader(rawBody))
			r2.Header = r.Header.Clone()
			r2.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","roles":["admin"]}`)))
			inner.ServeHTTP(w, r2)
			return
		}
		inner.ServeHTTP(w, r)
	})

	fb := httptest.NewServer(handler)
	t.Cleanup(fb.Close)

	g := grpc.NewServer()
	New(Config{Flyerbase: fb.URL, Realtime: fb.URL, Emulator: true}).Register(g)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	db := "projects/demo-" + wholeRandName("p") + "/databases/(default)"
	root := db + "/documents"
	e := &wholeEnv{t: t, ctx: ctx, data: inner, c: pb.NewFirestoreClient(conn), db: db, root: root}

	coll := wholeRandName("sess_")
	sibling := coll + "2"
	extraSib := coll + "_keep"
	docs := []string{
		coll + "/a",
		coll + "/a/events/e1",
		coll + "/a/z_sub/z1",
		coll + "/a-2",
		coll + "/a-2/events/e1",
		coll + "/b",
		coll + "/ghost/logs/l1",
	}
	keep := []string{
		sibling + "/s1",
		extraSib + "/k1",
	}
	for _, p := range append(slices.Clone(docs), keep...) {
		inner.seed(p, map[string]any{"v": p})
	}

	admin := wholeAdminCtx(ctx)
	reader := wholeUserCtx(ctx, "reader")
	mallory := wholeUserCtx(ctx, "mallory")
	guest := wholeGuestCtx(ctx)

	// 1. Plain (non-NUL) EndAt cursor at coll/a-2 MUST keep coll/a/events/e1 and coll/a/z_sub/z1.
	incEndQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
		StartAt: &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/a")}, Before: true},
		EndAt:   &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/a-2")}, Before: false},
	}
	gotInc, err := e.runQuery(admin, root, incEndQ)
	if err != nil {
		t.Fatalf("RunQuery(inclusive EndAt a-2): %v", err)
	}
	wantInc := []string{coll + "/a", coll + "/a/events/e1", coll + "/a/z_sub/z1", coll + "/a-2"}
	if !slices.Equal(gotInc, wantInc) {
		t.Fatalf("RunQuery(inclusive EndAt a-2):\ngot:  %v\nwant: %v", gotInc, wantInc)
	}

	excEndQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
		StartAt: &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/a")}, Before: true},
		EndAt:   &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/a-2")}, Before: true},
	}
	gotExc, err := e.runQuery(admin, root, excEndQ)
	if err != nil {
		t.Fatalf("RunQuery(exclusive EndAt a-2): %v", err)
	}
	wantExc := []string{coll + "/a", coll + "/a/events/e1", coll + "/a/z_sub/z1"}
	if !slices.Equal(gotExc, wantExc) {
		t.Fatalf("RunQuery(exclusive EndAt a-2):\ngot:  %v\nwant: %v", gotExc, wantExc)
	}

	descEndQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_DESCENDING}},
		StartAt: &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/b")}, Before: true},
		EndAt:   &pb.Cursor{Values: []*pb.Value{wholeRefVal(root + "/" + coll + "/a")}, Before: false},
	}
	gotDesc, err := e.runQuery(admin, root, descEndQ)
	if err != nil {
		t.Fatalf("RunQuery(desc EndAt a): %v", err)
	}
	wantDesc := []string{coll + "/b", coll + "/a-2/events/e1", coll + "/a-2", coll + "/a/z_sub/z1", coll + "/a/events/e1", coll + "/a"}
	if !slices.Equal(gotDesc, wantDesc) {
		t.Fatalf("RunQuery(desc EndAt a):\ngot:  %v\nwant: %v", gotDesc, wantDesc)
	}

	// 1b. Kindless AllDescendants below a missing document: verify compiled SQL uses descendant path
	// (never exact `collection =`) and Scope accepts only true descendants.
	docParent := coll + "/ghost"
	belowQ := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{AllDescendants: true}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_ASCENDING}},
	}
	gotBelow, err := e.runQuery(admin, root+"/"+docParent, belowQ)
	if err != nil {
		t.Fatalf("RunQuery(kindless below %s): %v", docParent, err)
	}
	if wantBelow := []string{docParent + "/logs/l1"}; !slices.Equal(gotBelow, wantBelow) {
		t.Fatalf("RunQuery(kindless below %s): got %v, want %v", docParent, gotBelow, wantBelow)
	}
	lastMu.Lock()
	belowNorm := lastNorm
	belowSQL := lastCompiled.SQL
	belowArgs := lastCompiled.Args
	lastMu.Unlock()
	upperSQL := strings.ToUpper(belowSQL)
	wherePart := belowSQL
	if wi := strings.Index(upperSQL, "WHERE "); wi >= 0 {
		wherePart = belowSQL[wi+6:]
		if oi := strings.Index(strings.ToUpper(wherePart), " ORDER BY "); oi >= 0 {
			wherePart = wherePart[:oi]
		}
	}
	if strings.Contains(wherePart, "collection =") {
		t.Errorf("kindless query below %q compiled to exact collection = match instead of descendant path:\n%s", docParent, belowSQL)
	}
	if !strings.Contains(wherePart, "path") || len(belowArgs) == 0 {
		t.Errorf("kindless query below %q missing path filter or args:\nSQL: %s\nArgs: %v", docParent, belowSQL, belowArgs)
	}
	for _, tc := range []struct {
		p    string
		want bool
	}{
		{docParent + "/logs/l1", true},
		{docParent + "/logs/l2/deep/d1", true},
		{docParent, false},
		{docParent + "2/logs/l1", false},
		{coll + "/other", false},
		{sibling + "/ghost/logs/l1", false},
		{"", false},
	} {
		if got := belowNorm.Scope(tc.p); got != tc.want {
			t.Errorf("belowNorm.Scope(%q) = %v, want %v", tc.p, got, tc.want)
		}
	}

	// 2. Real Cedar rules enforcement: guest & mallory cannot list or delete; reader can list but not delete.
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"guest", guest},
		{"mallory", mallory},
	} {
		if _, err := e.runQuery(tc.ctx, root, wholeRecursiveQuery(root, coll, 0, "")); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s recursiveDelete RunQuery: got %v, want PermissionDenied", tc.name, err)
		}
		if _, err := e.c.Commit(tc.ctx, &pb.CommitRequest{
			Database: db,
			Writes:   []*pb.Write{{Operation: &pb.Write_Delete{Delete: root + "/" + coll + "/a"}}},
		}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s delete Commit: got %v, want PermissionDenied", tc.name, err)
		}
	}

	gotReader, err := e.runQuery(reader, root, wholeRecursiveQuery(root, coll, 0, ""))
	if err != nil {
		t.Fatalf("reader RunQuery(recursiveDelete): %v", err)
	}
	if !slices.Equal(gotReader, docs) {
		t.Fatalf("reader RunQuery:\ngot:  %v\nwant: %v", gotReader, docs)
	}
	if _, err := e.c.Commit(reader, &pb.CommitRequest{
		Database: db,
		Writes:   []*pb.Write{{Operation: &pb.Write_Delete{Delete: root + "/" + coll + "/a"}}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("reader delete Commit: got %v, want PermissionDenied", err)
	}
	for _, p := range docs {
		if !inner.exists(p) {
			t.Fatalf("document %q disappeared despite denied deletes", p)
		}
	}

	// 3. Admin deletes the randomized collection and all descendants; siblings stay intact.
	var writes []*pb.Write
	for _, p := range gotReader {
		writes = append(writes, &pb.Write{Operation: &pb.Write_Delete{Delete: root + "/" + p}})
	}
	bw, err := e.c.BatchWrite(admin, &pb.BatchWriteRequest{Database: db, Writes: writes})
	if err != nil {
		t.Fatalf("admin BatchWrite delete: %v", err)
	}
	for i, st := range bw.GetStatus() {
		if st.GetCode() != 0 {
			t.Fatalf("admin BatchWrite[%d]: %v", i, st)
		}
	}
	for _, p := range docs {
		if inner.exists(p) {
			t.Errorf("admin delete left %q behind", p)
		}
	}
	for _, p := range keep {
		if !inner.exists(p) {
			t.Errorf("sibling %q was unexpectedly deleted", p)
		}
	}
}
