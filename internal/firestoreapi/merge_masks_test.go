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
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ns-consult/flyerbase/internal/query"
)

// maskData is the part of the Data API a commit uses, in memory. It keeps
// the Data API's own rules on masks: a field can't be both written and
// transformed, and a merge with no mask writes every field it is sent.
type maskData struct {
	mu   sync.Mutex
	seq  uint64
	docs map[string]maskDoc
	// now is the time of every commit, made up for each run.
	now time.Time
	// reads counts the documents read.
	reads int
	// afterRead, if set, runs once, right after the next read.
	afterRead func()
}

type maskDoc struct {
	Path    string            `json:"path"`
	Data    map[string]any    `json:"data"`
	Types   map[string]string `json:"types,omitempty"`
	Version uint64            `json:"version"`
}

// maskSegs splits a field path, or a key of a type map, into its segments.
func maskSegs(path string) []string {
	segs, err := query.FieldPath(path)
	if err != nil {
		return []string{path}
	}
	return segs
}

// maskGet, maskSet and maskDelete work on field paths in nested maps.
func maskGet(m map[string]any, segs []string) (any, bool) {
	v, ok := m[segs[0]]
	if len(segs) == 1 || !ok {
		return v, ok
	}
	in, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	return maskGet(in, segs[1:])
}

func maskSet(m map[string]any, segs []string, v any) {
	if len(segs) == 1 {
		m[segs[0]] = v
		return
	}
	in, ok := m[segs[0]].(map[string]any)
	if !ok {
		in = map[string]any{}
		m[segs[0]] = in
	}
	maskSet(in, segs[1:], v)
}

func maskDelete(m map[string]any, segs []string) {
	if len(segs) == 1 {
		delete(m, segs[0])
	} else if in, ok := m[segs[0]].(map[string]any); ok {
		maskDelete(in, segs[1:])
	}
}

func maskUnder(path, parent string) bool {
	p, q := maskSegs(path), maskSegs(parent)
	return len(p) >= len(q) && slices.Equal(p[:len(q)], q)
}

// maskLeaves is every path of m to a value that isn't a map with fields.
func maskLeaves(m map[string]any, prefix ...string) []string {
	var out []string
	for k, v := range m {
		at := append(slices.Clone(prefix), k)
		if in, ok := v.(map[string]any); ok && len(in) > 0 {
			out = append(out, maskLeaves(in, at...)...)
		} else {
			out = append(out, query.FormatFieldPath(at))
		}
	}
	return out
}

func maskClone(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		if in, ok := v.(map[string]any); ok {
			v = maskClone(in)
		}
		out[k] = v
	}
	return out
}

func (m *maskData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fail := func(code int, body map[string]any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	if p, ok := strings.CutPrefix(r.URL.Path, "/v1/documents/"); ok && r.Method == http.MethodGet {
		m.reads++
		d, ok := m.docs[p]
		if ok {
			_ = json.NewEncoder(w).Encode(d)
		} else {
			fail(http.StatusNotFound, map[string]any{"error": "not found"})
		}
		if f := m.afterRead; f != nil {
			m.afterRead = nil
			f()
		}
		return
	}
	if r.Method != http.MethodPost || (r.URL.Path != "/v1/batch" && r.URL.Path != "/v1/transactions/commit") {
		fail(http.StatusNotImplemented, map[string]any{"error": "unexpected " + r.Method + " " + r.URL.Path})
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
			}
			IfVersion *uint64
		}
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	next := maps.Clone(m.docs)
	var results []map[string]any
	for _, wr := range req.Writes {
		old, exists := m.docs[wr.Path]
		if wr.IfVersion != nil && *wr.IfVersion != old.Version {
			fail(http.StatusConflict, map[string]any{"error": "version conflict", "path": wr.Path, "version": old.Version})
			return
		}
		doc := maskDoc{Path: wr.Path, Data: map[string]any{}, Types: map[string]string{}, Version: m.seq + 1}
		switch wr.Op {
		case "set":
			doc.Data = maskClone(wr.Data)
			maps.Copy(doc.Types, wr.Types)
		case "merge", "update":
			if wr.Op == "update" && !exists {
				fail(http.StatusNotFound, map[string]any{"error": "not found"})
				return
			}
			doc.Data = maskClone(old.Data)
			maps.Copy(doc.Types, old.Types)
			mask := wr.UpdateMask
			if len(mask) == 0 && (wr.Op == "merge" || len(wr.Transforms) == 0) {
				mask = maskLeaves(wr.Data)
			}
			for _, f := range mask {
				maps.DeleteFunc(doc.Types, func(k, _ string) bool { return maskUnder(k, f) })
				if v, ok := maskGet(wr.Data, maskSegs(f)); ok {
					maskSet(doc.Data, maskSegs(f), v)
				} else {
					maskDelete(doc.Data, maskSegs(f))
				}
				for k, ty := range wr.Types {
					if maskUnder(k, f) {
						doc.Types[k] = ty
					}
				}
			}
		default:
			fail(http.StatusNotImplemented, map[string]any{"error": "op " + wr.Op})
			return
		}
		var trs []any
		for _, tr := range wr.Transforms {
			if slices.ContainsFunc(wr.UpdateMask, func(f string) bool { return slices.Equal(maskSegs(f), maskSegs(tr.Field)) }) {
				fail(http.StatusBadRequest, map[string]any{"error": tr.Field + " is both written and transformed"})
				return
			}
			if tr.Op != "serverTimestamp" {
				fail(http.StatusNotImplemented, map[string]any{"error": "transform " + tr.Op})
				return
			}
			at := m.now.Format("2006-01-02T15:04:05.000000Z")
			maskSet(doc.Data, maskSegs(tr.Field), at)
			doc.Types[tr.Field] = "timestamp"
			trs = append(trs, at)
		}
		next[wr.Path] = doc
		results = append(results, map[string]any{"path": wr.Path, "version": doc.Version, "transformResults": trs})
	}
	m.seq++
	m.docs = next
	_ = json.NewEncoder(w).Encode(map[string]any{"transactionId": "t" + strconv.FormatUint(m.seq, 10), "writes": results})
}

// maskNames turns the names the cases below use, for collections, documents,
// fields and values, into names made up for one run, of any length and mix
// of characters. So nothing can pass by knowing them. Half the field names
// need backticks in a field path.
type maskNames map[string]string

const (
	maskLetters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	maskWord    = maskLetters + "0123456789_"
)

func maskMade(alphabet string) string {
	b := []byte{maskLetters[rand.IntN(len(maskLetters))]}
	for range 3 + rand.IntN(25) {
		b = append(b, alphabet[rand.IntN(len(alphabet))])
	}
	return string(b)
}

// of is the made-up name of a collection, a document or a value.
func (n maskNames) of(s string) string {
	if n[s] == "" {
		n[s] = maskMade(maskWord)
	}
	return n[s]
}

// path is a field path with each segment under its made-up name.
func (n maskNames) path(p string) string {
	segs := strings.Split(p, ".")
	for i, s := range segs {
		k := "field " + s
		if n[k] == "" {
			n[k] = maskMade(maskWord)
			if rand.IntN(2) == 0 {
				n[k] += string(" .`/"[rand.IntN(4)]) + maskMade(maskWord)
			}
		}
		segs[i] = n[k]
	}
	return query.FormatFieldPath(segs)
}

func (n maskNames) paths(ps []string) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, n.path(p))
	}
	return out
}

func (n maskNames) doc(id string) string { return n.of("notes") + "/" + n.of(id) }

// fields renames a document given by its paths and string values; the value
// "time" stays.
func (n maskNames) fields(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v != "time" {
			v = n.of(v)
		}
		out[n.path(k)] = v
	}
	return out
}

// maskEnv is the Firestore service in front of a maskData that holds the
// document "a" = {title: "old", keep: "me", info: {title: "in", keep: "too"}},
// everything under its made-up name.
type maskEnv struct {
	maskNames
	t    *testing.T
	ctx  context.Context
	data *maskData
	c    pb.FirestoreClient
	// db is the database, in a made-up project.
	db string
	// sent is the made-up name of each value written so far, by the value in
	// its own type.
	sent map[string]string
}

var maskOld = map[string]string{"title": "old", "keep": "me", "info.title": "in", "info.keep": "too"}

func newMaskEnv(t *testing.T) *maskEnv {
	t.Helper()
	n := maskNames{}
	stored := map[string]any{}
	for k, v := range n.fields(maskOld) {
		maskSet(stored, maskSegs(k), v)
	}
	first := uint64(1 + rand.IntN(1000))
	m := &maskData{seq: first, now: time.Date(2001+rand.IntN(20), 5, 1+rand.IntN(28), rand.IntN(24), rand.IntN(60), 7, 0, time.UTC),
		docs: map[string]maskDoc{n.doc("a"): {Path: n.doc("a"), Version: first, Data: stored}}}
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
	db := "projects/demo-" + strings.ToLower(maskMade(maskLetters)) + "/databases/(default)"
	return &maskEnv{n, t, ctx, m, pb.NewFirestoreClient(conn), db, map[string]string{}}
}

func (e *maskEnv) name(id string) string { return e.db + "/documents/" + e.doc(id) }

func maskKey(v *pb.Value) string {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// value is a value to write that goes by the name v, a string or one of the
// types that JSON doesn't have or doesn't tell apart. show gives v back only
// for that same value in that same type.
func (e *maskEnv) value(v string, kind int) *pb.Value {
	out := &pb.Value{ValueType: &pb.Value_StringValue{StringValue: v}}
	switch kind % 6 {
	case 1:
		at := time.Unix(rand.Int64N(900_000_000), rand.Int64N(1_000_000)*1000)
		out = &pb.Value{ValueType: &pb.Value_TimestampValue{TimestampValue: timestamppb.New(at)}}
	case 2:
		out = &pb.Value{ValueType: &pb.Value_BytesValue{BytesValue: []byte(v)}}
	case 3:
		out = &pb.Value{ValueType: &pb.Value_ReferenceValue{ReferenceValue: e.db + "/documents/" + e.of("notes") + "/" + v}}
	case 4:
		out = &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: rand.Int64N(1 << 50)}}
	case 5:
		out = &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: float64(rand.IntN(1<<30)) + 0.5}}
	}
	e.sent[maskKey(out)] = v
	return out
}

// merge is setDoc(notes/{id}, fields, {mergeFields: mask}) with a server
// timestamp in each field of stamps.
func (e *maskEnv) merge(id string, fields map[string]string, mask []string, stamps ...string) *pb.Write {
	vs := map[string]*pb.Value{}
	kind := rand.IntN(6)
	for k, v := range e.fields(fields) {
		setPath(vs, maskSegs(k), e.value(v, kind))
		kind++
	}
	w := &pb.Write{
		Operation:  &pb.Write_Update{Update: &pb.Document{Name: e.name(id), Fields: vs}},
		UpdateMask: &pb.DocumentMask{FieldPaths: e.paths(mask)},
	}
	for _, f := range e.paths(stamps) {
		w.UpdateTransforms = append(w.UpdateTransforms, &pb.DocumentTransform_FieldTransform{FieldPath: f,
			TransformType: &pb.DocumentTransform_FieldTransform_SetToServerValue{SetToServerValue: pb.DocumentTransform_FieldTransform_REQUEST_TIME}})
	}
	return w
}

func (e *maskEnv) commit(ws ...*pb.Write) (*pb.CommitResponse, error) {
	return e.c.Commit(e.ctx, &pb.CommitRequest{Database: e.db, Writes: ws})
}

// must commits ws together and checks that each of their stamps comes back
// as a time of the commit.
func (e *maskEnv) must(ws ...*pb.Write) {
	e.t.Helper()
	res, err := e.commit(ws...)
	if err != nil {
		e.t.Fatalf("commit: %v (names %v)", err, e.maskNames)
	}
	if len(res.GetWriteResults()) != len(ws) {
		e.t.Fatalf("results %v, want %d", res.GetWriteResults(), len(ws))
	}
	for i, w := range ws {
		got := res.GetWriteResults()[i].GetTransformResults()
		if len(got) != len(w.GetUpdateTransforms()) {
			e.t.Fatalf("write %d has the transform results %v, want %d", i, got, len(w.GetUpdateTransforms()))
		}
		for _, v := range got {
			if got := e.show(v); got != "time" {
				e.t.Errorf("transform result %s, want the commit's time", got)
			}
		}
	}
}

// show is the name of a value that was written, a stored string as it is,
// and a timestamp as "time" when it is the time of the commit: the Data
// API's, or this machine's clock now.
func (e *maskEnv) show(v *pb.Value) string {
	if name, ok := e.sent[maskKey(v)]; ok {
		return name
	}
	switch x := v.GetValueType().(type) {
	case *pb.Value_StringValue:
		return x.StringValue
	case *pb.Value_TimestampValue:
		at := x.TimestampValue.AsTime()
		if at.Equal(e.data.now) || time.Since(at).Abs() < time.Minute {
			return "time"
		}
		return at.String()
	}
	return v.String()
}

func (e *maskEnv) read(id string) (*pb.Document, error) {
	return e.c.GetDocument(e.ctx, &pb.GetDocumentRequest{Name: e.name(id)})
}

// want checks the document id against its paths and values.
func (e *maskEnv) want(id string, want map[string]string) {
	e.t.Helper()
	d, err := e.read(id)
	if err != nil {
		e.t.Fatalf("read %s: %v", id, err)
	}
	got := map[string]string{}
	var walk func(fs map[string]*pb.Value, prefix ...string)
	walk = func(fs map[string]*pb.Value, prefix ...string) {
		for k, v := range fs {
			at := append(slices.Clone(prefix), k)
			if in := v.GetMapValue(); in != nil && len(in.GetFields()) > 0 {
				walk(in.GetFields(), at...)
			} else {
				got[query.FormatFieldPath(at)] = e.show(v)
			}
		}
	}
	walk(d.GetFields())
	if made := e.fields(want); !maps.Equal(got, made) {
		e.t.Errorf("document %v, want %v (names %v)", got, made, e.maskNames)
	}
}

// with is maskOld with some paths changed; "" takes one away.
func with(changes map[string]string) map[string]string {
	out := maps.Clone(maskOld)
	for k, v := range changes {
		if v == "" {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

// stale has another client change the document right after the write reads
// it. The write may then fail as ABORTED, for the SDK to retry, or take the
// change in; it may not undo it.
func (e *maskEnv) stale(w *pb.Write, taken map[string]string) {
	e.t.Helper()
	path := e.doc("a")
	e.data.mu.Lock()
	moved := e.data.docs[path]
	moved.Data = maskClone(moved.Data)
	maskSet(moved.Data, maskSegs(e.path("keep")), e.of("moved"))
	change := func() {
		e.data.seq++
		moved.Version = e.data.seq
		e.data.docs = maps.Clone(e.data.docs)
		e.data.docs[path] = moved
	}
	e.data.afterRead = change
	e.data.mu.Unlock()
	_, err := e.commit(w)
	e.data.mu.Lock()
	if e.data.afterRead != nil { // it read nothing: change it now
		e.data.afterRead = nil
		moved.Data = maskClone(e.data.docs[path].Data)
		moved.Types = e.data.docs[path].Types
		maskSet(moved.Data, maskSegs(e.path("keep")), e.of("moved"))
		change()
	}
	e.data.mu.Unlock()
	switch {
	case err == nil:
		e.want("a", taken)
	case status.Code(err) == codes.Aborted:
		e.want("a", with(map[string]string{"keep": "moved"}))
	default:
		e.t.Errorf("commit: %v, want it to work or ABORTED", err)
	}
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
			with(map[string]string{"title": "new", "when": "time"})},
		{"listed first", "a", map[string]string{"title": "new"}, []string{"when", "title"}, []string{"when"},
			with(map[string]string{"title": "new", "when": "time"})},
		{"alone in the mask", "a", nil, []string{"when"}, []string{"when"}, with(map[string]string{"when": "time"})},
		{"over a field with a value", "a", nil, []string{"title"}, []string{"title"}, with(map[string]string{"title": "time"})},
		{"two of them", "a", nil, []string{"when", "seen"}, []string{"when", "seen"},
			with(map[string]string{"when": "time", "seen": "time"})},
		{"one in the mask and one not", "a", nil, []string{"seen"}, []string{"when", "seen"},
			with(map[string]string{"when": "time", "seen": "time"})},
		{"with a masked field that has no value", "a", nil, []string{"when", "title"}, []string{"when"},
			with(map[string]string{"title": "", "when": "time"})},
		{"with a value the mask leaves out", "a", map[string]string{"title": "ignored"}, []string{"when"}, []string{"when"},
			with(map[string]string{"when": "time"})},
		{"on a new document", "b", map[string]string{"title": "new"}, []string{"title", "when"}, []string{"when"},
			map[string]string{"title": "new", "when": "time"}},
		{"among several written fields", "a", map[string]string{"title": "new", "extra": "more", "keep": "ignored"},
			[]string{"extra", "when", "title", "seen"}, []string{"seen", "when"},
			with(map[string]string{"title": "new", "extra": "more", "when": "time", "seen": "time"})},
		{"in a nested field", "a", map[string]string{"info.title": "new"}, []string{"info.title", "info.when"}, []string{"info.when"},
			with(map[string]string{"info.title": "new", "info.when": "time"})},
		{"over a nested field with a value", "a", nil, []string{"info.title"}, []string{"info.title"},
			with(map[string]string{"info.title": "time"})},
		{"deep in a new document", "b", map[string]string{"title": "new"}, []string{"info.more.when", "title"}, []string{"info.more.when"},
			map[string]string{"title": "new", "info.more.when": "time"}},
		{"in a map the mask writes whole", "a", map[string]string{"info.title": "new"}, []string{"info", "when"}, []string{"info.when", "when"},
			with(map[string]string{"info.title": "new", "info.keep": "", "info.when": "time", "when": "time"})},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newMaskEnv(t)
			e.must(e.merge(c.id, c.fields, c.mask, c.stamps...))
			e.want(c.id, c.want)
		})
	}
	t.Run("keeps what another client writes meanwhile", func(t *testing.T) {
		e := newMaskEnv(t)
		e.stale(e.merge("a", map[string]string{"title": "new"}, []string{"title", "when"}, "when"),
			with(map[string]string{"title": "new", "when": "time", "keep": "moved"}))
	})
	// Every kind of value beside every other, more fields than anyone lists by
	// hand, and stamps all over the document.
	t.Run("many fields and many stamps", func(t *testing.T) {
		e := newMaskEnv(t)
		fields, want := map[string]string{}, with(nil)
		var mask, stamps []string
		for i := range 12 + rand.IntN(20) {
			f := []string{"", "info.", "info.more."}[i%3] + "written" + strconv.Itoa(i)
			fields[f], want[f] = "value"+strconv.Itoa(i), "value"+strconv.Itoa(i)
			mask = append(mask, f)
		}
		for i := range 6 + rand.IntN(20) {
			f := []string{"", "info.", "info.more."}[i%3] + "stamped" + strconv.Itoa(i)
			want[f] = "time"
			mask, stamps = append(mask, f), append(stamps, f)
		}
		rand.Shuffle(len(mask), func(i, j int) { mask[i], mask[j] = mask[j], mask[i] })
		e.must(e.merge("a", fields, mask, stamps...))
		e.want("a", want)
	})
	t.Run("in a commit with other writes", func(t *testing.T) {
		e := newMaskEnv(t)
		ws := []*pb.Write{
			e.merge("a", map[string]string{"title": "new"}, []string{"title", "when"}, "when"),
			e.merge("b", map[string]string{"extra": "more"}, []string{"when", "extra", "seen"}, "seen", "when"),
			e.merge("c", nil, []string{"when"}, "when"),
			e.merge("d", map[string]string{"title": "other"}, []string{"title"}),
		}
		rand.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
		e.must(ws...)
		e.want("a", with(map[string]string{"title": "new", "when": "time"}))
		e.want("b", map[string]string{"extra": "more", "when": "time", "seen": "time"})
		e.want("c", map[string]string{"when": "time"})
		e.want("d", map[string]string{"title": "other"})
	})
	t.Run("keeps its preconditions", func(t *testing.T) {
		e := newMaskEnv(t)
		merge := func(id string, pc *pb.Precondition) *pb.Write {
			w := e.merge(id, map[string]string{"title": "new"}, []string{"title", "when"}, "when")
			w.CurrentDocument = pc
			return w
		}
		at := func(ts *timestamppb.Timestamp) *pb.Precondition {
			return &pb.Precondition{ConditionType: &pb.Precondition_UpdateTime{UpdateTime: ts}}
		}
		if _, err := e.commit(merge("b", &pb.Precondition{ConditionType: &pb.Precondition_Exists{Exists: true}})); status.Code(err) != codes.NotFound {
			t.Errorf("an update of a missing document: %v, want NOT_FOUND", err)
		}
		d, err := e.read("a")
		if err != nil {
			t.Fatal(err)
		}
		old := d.GetUpdateTime()
		e.must(merge("a", at(old)))
		e.want("a", with(map[string]string{"title": "new", "when": "time"}))
		w := merge("a", at(old))
		w.GetUpdate().Fields = nil
		if _, err := e.commit(w); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("a merge at an old update time: %v, want FAILED_PRECONDITION", err)
		}
		e.want("a", with(map[string]string{"title": "new", "when": "time"}))
	})
	// The Data API can express these as they are, so they still go to it in
	// one call, without a read first.
	t.Run("leaves other writes at one call", func(t *testing.T) {
		e := newMaskEnv(t)
		replace := e.merge("c", map[string]string{"title": "new"}, nil, "when")
		replace.UpdateMask = nil
		for i, w := range []*pb.Write{
			e.merge("a", map[string]string{"title": "new"}, []string{"title"}),
			e.merge("a", map[string]string{"title": "new"}, []string{"title"}, "when"),
			e.merge("b", map[string]string{"info.title": "new"}, []string{"info.title"}, "info.when"),
			replace,
		} {
			e.must(w)
			if e.data.reads != 0 {
				t.Fatalf("write %d read %d documents before it committed, want none", i, e.data.reads)
			}
		}
		e.want("a", with(map[string]string{"title": "new", "when": "time"}))
		e.want("b", map[string]string{"info.title": "new", "info.when": "time"})
		e.want("c", map[string]string{"title": "new", "when": "time"})
	})
}

// A merge with an empty mask writes none of its fields: the document keeps
// what it has, and a missing one is created empty. No mask at all still
// replaces the document.
func TestMergeWithAnEmptyMask(t *testing.T) {
	data := map[string]string{"title": "ignored", "extra": "ignored", "info.title": "ignored"}
	for _, c := range []struct {
		name, id string
		stamps   []string
		want     map[string]string
	}{
		{"keeps the document", "a", nil, maskOld},
		{"creates a missing one empty", "b", nil, map[string]string{}},
		{"still stamps", "a", []string{"when"}, with(map[string]string{"when": "time"})},
		{"stamps over a value", "a", []string{"info.title", "title"}, with(map[string]string{"title": "time", "info.title": "time"})},
		{"stamps a missing one", "b", []string{"when", "info.title"}, map[string]string{"when": "time", "info.title": "time"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newMaskEnv(t)
			e.must(e.merge(c.id, data, nil, c.stamps...))
			e.want(c.id, c.want)
		})
	}
	t.Run("keeps what another client writes meanwhile", func(t *testing.T) {
		e := newMaskEnv(t)
		e.stale(e.merge("a", data, nil, "when"), with(map[string]string{"when": "time", "keep": "moved"}))
	})
	t.Run("in a commit with other writes", func(t *testing.T) {
		e := newMaskEnv(t)
		many := []string{"when"}
		for i := range 5 + rand.IntN(20) {
			many = append(many, "stamped"+strconv.Itoa(i))
		}
		ws := []*pb.Write{
			e.merge("a", data, nil, many...),
			e.merge("b", data, nil),
			e.merge("c", data, nil, "when"),
			e.merge("d", map[string]string{"title": "other"}, []string{"title"}),
		}
		rand.Shuffle(len(ws), func(i, j int) { ws[i], ws[j] = ws[j], ws[i] })
		e.must(ws...)
		want := with(nil)
		for _, f := range many {
			want[f] = "time"
		}
		e.want("a", want)
		e.want("b", map[string]string{})
		e.want("c", map[string]string{"when": "time"})
		e.want("d", map[string]string{"title": "other"})
	})
	t.Run("no mask replaces", func(t *testing.T) {
		e := newMaskEnv(t)
		w := e.merge("a", map[string]string{"title": "new"}, nil)
		w.UpdateMask = nil
		e.must(w)
		e.want("a", map[string]string{"title": "new"})
	})
}
