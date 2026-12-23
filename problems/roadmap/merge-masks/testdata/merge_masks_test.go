package firestoreapi

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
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
	"google.golang.org/grpc/status"
)

// maskData is the part of the Data API a commit uses, in memory. It keeps
// the Data API's own rules on masks: a field can't be both written and
// transformed, and a merge with no mask writes every field it is sent.
type maskData struct {
	mu   sync.Mutex
	seq  uint64
	docs map[string]maskDoc
}

type maskDoc struct {
	Path    string            `json:"path"`
	Data    map[string]any    `json:"data"`
	Types   map[string]string `json:"types,omitempty"`
	Version uint64            `json:"version"`
}

const maskTime = "2026-12-23T16:00:00.000000Z"

func (m *maskData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": msg})
	}
	if p, ok := strings.CutPrefix(r.URL.Path, "/v1/documents/"); ok && r.Method == http.MethodGet {
		d, ok := m.docs[p]
		if !ok {
			fail(http.StatusNotFound, "not found")
			return
		}
		_ = json.NewEncoder(w).Encode(d)
		return
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/batch" && r.URL.Path != "/v1/transactions/commit") {
		fail(http.StatusNotImplemented, "unexpected "+r.Method+" "+r.URL.Path)
		return
	}
	var req struct {
		Writes []struct {
			Op, Path   string
			Data       map[string]any
			Types      map[string]string
			UpdateMask []string
			Transforms []struct {
				Field, Op string
				Value     any
			}
			IfVersion *uint64
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	next := maps.Clone(m.docs)
	var results []map[string]any
	m.seq++
	for _, wr := range req.Writes {
		old, exists := m.docs[wr.Path]
		if wr.IfVersion != nil && *wr.IfVersion != old.Version {
			fail(http.StatusConflict, "version conflict")
			return
		}
		doc := maskDoc{Path: wr.Path, Data: map[string]any{}, Types: map[string]string{}, Version: m.seq}
		mask := wr.UpdateMask
		switch wr.Op {
		case "set":
			doc.Data = maps.Clone(wr.Data)
			maps.Copy(doc.Types, wr.Types)
			if doc.Data == nil {
				doc.Data = map[string]any{}
			}
		case "merge", "update":
			if wr.Op == "update" && !exists {
				fail(http.StatusNotFound, "not found")
				return
			}
			maps.Copy(doc.Data, old.Data)
			maps.Copy(doc.Types, old.Types)
			if len(mask) == 0 && (wr.Op == "merge" || len(wr.Transforms) == 0) {
				mask = slices.Collect(maps.Keys(wr.Data))
			}
			for _, f := range mask {
				delete(doc.Types, f)
				if v, ok := wr.Data[f]; ok {
					doc.Data[f] = v
				} else {
					delete(doc.Data, f)
				}
				if ty, ok := wr.Types[f]; ok {
					doc.Types[f] = ty
				}
			}
		default:
			fail(http.StatusNotImplemented, "op "+wr.Op)
			return
		}
		var trs []any
		for _, tr := range wr.Transforms {
			if slices.Contains(wr.UpdateMask, tr.Field) {
				fail(http.StatusBadRequest, tr.Field+" is both written and transformed")
				return
			}
			switch tr.Op {
			case "serverTimestamp":
				doc.Data[tr.Field], doc.Types[tr.Field] = maskTime, "timestamp"
			case "increment":
				n, _ := doc.Data[tr.Field].(float64)
				by, _ := tr.Value.(float64)
				doc.Data[tr.Field] = n + by
			default:
				fail(http.StatusNotImplemented, "transform "+tr.Op)
				return
			}
			trs = append(trs, doc.Data[tr.Field])
		}
		next[wr.Path] = doc
		results = append(results, map[string]any{"path": wr.Path, "version": m.seq, "transformResults": trs})
	}
	m.docs = next
	_ = json.NewEncoder(w).Encode(map[string]any{"transactionId": "t" + strconv.FormatUint(m.seq, 10), "writes": results})
}

// maskNames turns the names the cases below use, for collections, documents,
// fields and values, into names made up for one run. So nothing can pass by
// knowing them.
type maskNames map[string]string

func (n maskNames) of(s string) string {
	if _, ok := n[s]; !ok {
		b := make([]byte, 12)
		for i := range b {
			b[i] = byte('a' + rand.IntN(26))
		}
		n[s] = string(b)
	}
	return n[s]
}

func (n maskNames) all(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		out = append(out, n.of(s))
	}
	return out
}

func (n maskNames) doc(id string) string { return n.of("notes") + "/" + n.of(id) }

// fields renames a document's fields and string values; "time" stays.
func (n maskNames) fields(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v != "time" {
			v = n.of(v)
		}
		out[n.of(k)] = v
	}
	return out
}

// maskClient is the Firestore service in front of a maskData that holds
// notes/a = {title: "old", keep: "me"}, each under its made-up name.
func maskClient(t *testing.T) (pb.FirestoreClient, context.Context, maskNames) {
	t.Helper()
	n := maskNames{}
	m := &maskData{seq: 1, docs: map[string]maskDoc{n.doc("a"): {Path: n.doc("a"), Version: 1,
		Data: map[string]any{n.of("title"): n.of("old"), n.of("keep"): n.of("me")}}}}
	fb := httptest.NewServer(m)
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return pb.NewFirestoreClient(conn), ctx, n
}

// maskMerge is setDoc(notes/{id}, fields, {mergeFields: mask}) with a
// server timestamp in each field of stamps.
func maskMerge(n maskNames, id string, fields map[string]string, mask []string, stamps ...string) *pb.CommitRequest {
	vs := map[string]*pb.Value{}
	for k, v := range n.fields(fields) {
		vs[k] = &pb.Value{ValueType: &pb.Value_StringValue{StringValue: v}}
	}
	w := &pb.Write{
		Operation:  &pb.Write_Update{Update: &pb.Document{Name: root + "/" + n.doc(id), Fields: vs}},
		UpdateMask: &pb.DocumentMask{FieldPaths: n.all(mask)},
	}
	for _, f := range n.all(stamps) {
		w.UpdateTransforms = append(w.UpdateTransforms, &pb.DocumentTransform_FieldTransform{FieldPath: f,
			TransformType: &pb.DocumentTransform_FieldTransform_SetToServerValue{SetToServerValue: pb.DocumentTransform_FieldTransform_REQUEST_TIME}})
	}
	return &pb.CommitRequest{Database: "projects/" + testProject + "/databases/(default)", Writes: []*pb.Write{w}}
}

// maskFields reads notes/{id}: strings as they are, timestamps as "time".
func maskFields(t *testing.T, ctx context.Context, c pb.FirestoreClient, n maskNames, id string) map[string]string {
	t.Helper()
	d, err := c.GetDocument(ctx, &pb.GetDocumentRequest{Name: root + "/" + n.doc(id)})
	if err != nil {
		t.Fatalf("read notes/%s: %v", id, err)
	}
	out := map[string]string{}
	for k, v := range d.GetFields() {
		switch x := v.GetValueType().(type) {
		case *pb.Value_StringValue:
			out[k] = x.StringValue
		case *pb.Value_TimestampValue:
			out[k] = "time"
		default:
			out[k] = v.String()
		}
	}
	return out
}

// A field that mergeFields names and the data sets to serverTimestamp() is
// in both the mask and the transforms. It gets the time, the mask's other
// fields are written, and nothing else changes.
func TestMergeFieldsWithServerTimestamp(t *testing.T) {
	for _, c := range []struct {
		name, id string
		fields   map[string]string
		mask     []string
		stamps   []string
		want     map[string]string
	}{
		{"beside a written field", "a", map[string]string{"title": "new"}, []string{"title", "when"}, []string{"when"},
			map[string]string{"title": "new", "keep": "me", "when": "time"}},
		{"listed first", "a", map[string]string{"title": "new"}, []string{"when", "title"}, []string{"when"},
			map[string]string{"title": "new", "keep": "me", "when": "time"}},
		{"alone in the mask", "a", nil, []string{"when"}, []string{"when"},
			map[string]string{"title": "old", "keep": "me", "when": "time"}},
		{"over a field with a value", "a", nil, []string{"title"}, []string{"title"},
			map[string]string{"title": "time", "keep": "me"}},
		{"two of them", "a", nil, []string{"when", "seen"}, []string{"when", "seen"},
			map[string]string{"title": "old", "keep": "me", "when": "time", "seen": "time"}},
		{"with a masked field that has no value", "a", nil, []string{"when", "title"}, []string{"when"},
			map[string]string{"keep": "me", "when": "time"}},
		{"with a value the mask leaves out", "a", map[string]string{"title": "ignored"}, []string{"when"}, []string{"when"},
			map[string]string{"title": "old", "keep": "me", "when": "time"}},
		{"on a new document", "b", map[string]string{"title": "new"}, []string{"title", "when"}, []string{"when"},
			map[string]string{"title": "new", "when": "time"}},
		{"among several written fields", "a", map[string]string{"title": "new", "extra": "more", "keep": "ignored"}, []string{"extra", "when", "title", "seen"}, []string{"seen", "when"},
			map[string]string{"title": "new", "extra": "more", "keep": "me", "when": "time", "seen": "time"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl, ctx, n := maskClient(t)
			res, err := cl.Commit(ctx, maskMerge(n, c.id, c.fields, c.mask, c.stamps...))
			if err != nil {
				t.Fatalf("commit: %v", err)
			}
			if got, want := maskFields(t, ctx, cl, n, c.id), n.fields(c.want); !maps.Equal(got, want) {
				t.Errorf("document %v, want %v (names %v)", got, want, n)
			}
			if len(res.GetWriteResults()) != 1 || len(res.GetWriteResults()[0].GetTransformResults()) != len(c.stamps) {
				t.Fatalf("results %v, want one with %d transform results", res.GetWriteResults(), len(c.stamps))
			}
			for _, v := range res.GetWriteResults()[0].GetTransformResults() {
				if v.GetTimestampValue() == nil {
					t.Errorf("transform result %v, want a time", v)
				}
			}
		})
	}
}

// A merge with an empty mask writes none of its fields: the document keeps
// what it has, and a missing one is created empty. No mask at all still
// replaces the document.
func TestMergeWithAnEmptyMask(t *testing.T) {
	data := map[string]string{"title": "ignored", "extra": "ignored"}
	t.Run("keeps the document", func(t *testing.T) {
		cl, ctx, n := maskClient(t)
		if _, err := cl.Commit(ctx, maskMerge(n, "a", data, nil)); err != nil {
			t.Fatal(err)
		}
		if got := maskFields(t, ctx, cl, n, "a"); !maps.Equal(got, n.fields(map[string]string{"title": "old", "keep": "me"})) {
			t.Errorf("document %v changed (names %v)", got, n)
		}
	})
	t.Run("creates a missing one empty", func(t *testing.T) {
		cl, ctx, n := maskClient(t)
		if _, err := cl.GetDocument(ctx, &pb.GetDocumentRequest{Name: root + "/" + n.doc("b")}); status.Code(err) != codes.NotFound {
			t.Fatalf("notes/b before the write: %v", err)
		}
		if _, err := cl.Commit(ctx, maskMerge(n, "b", data, nil)); err != nil {
			t.Fatal(err)
		}
		if got := maskFields(t, ctx, cl, n, "b"); len(got) != 0 {
			t.Errorf("document %v, want no fields", got)
		}
	})
	t.Run("still stamps", func(t *testing.T) {
		cl, ctx, n := maskClient(t)
		if _, err := cl.Commit(ctx, maskMerge(n, "a", data, nil, "when")); err != nil {
			t.Fatal(err)
		}
		if got := maskFields(t, ctx, cl, n, "a"); !maps.Equal(got, n.fields(map[string]string{"title": "old", "keep": "me", "when": "time"})) {
			t.Errorf("document %v (names %v)", got, n)
		}
	})
	t.Run("stamps a missing one", func(t *testing.T) {
		cl, ctx, n := maskClient(t)
		if _, err := cl.Commit(ctx, maskMerge(n, "b", data, nil, "when", "title")); err != nil {
			t.Fatal(err)
		}
		if got := maskFields(t, ctx, cl, n, "b"); !maps.Equal(got, n.fields(map[string]string{"title": "time", "when": "time"})) {
			t.Errorf("document %v (names %v)", got, n)
		}
	})
	t.Run("no mask replaces", func(t *testing.T) {
		cl, ctx, n := maskClient(t)
		req := maskMerge(n, "a", map[string]string{"title": "new"}, nil)
		req.Writes[0].UpdateMask = nil
		if _, err := cl.Commit(ctx, req); err != nil {
			t.Fatal(err)
		}
		if got := maskFields(t, ctx, cl, n, "a"); !maps.Equal(got, n.fields(map[string]string{"title": "new"})) {
			t.Errorf("document %v (names %v)", got, n)
		}
	})
}
