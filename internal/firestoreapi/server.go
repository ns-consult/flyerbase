package firestoreapi

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ns-consult/flyerbase/internal/event"
)

// server implements google.firestore.v1.Firestore over Flyerbase.
type server struct {
	pb.UnimplementedFirestoreServer
	fb *fbClient
	// database is the id of the one database served.
	database string

	txns TxnStore
}

func newServer(fb *fbClient, database string, txns TxnStore) *server {
	if txns == nil {
		txns = newMemTxns()
	}
	return &server{fb: fb, database: cmp.Or(database, DefaultDatabase), txns: txns}
}

// dbName is projects/{p}/databases/{d} from any resource name.
func dbName(name string) string {
	if i := strings.Index(name, "/documents"); i >= 0 {
		return name[:i]
	}
	return name
}

func (s *server) toDoc(db string, d fbDoc) *pb.Document {
	ut := d.updateTime()
	ct := ut // stands in for one that isn't known
	if d.CreateTime != nil && d.UpdateTime != nil {
		ct = timestamppb.New(d.CreateTime.Truncate(time.Microsecond))
	}
	return &pb.Document{
		Name:       db + "/documents/" + d.Path,
		Fields:     jsonToDoc(d.Data, d.Types, db),
		CreateTime: ct,
		UpdateTime: ut,
	}
}

func (s *server) GetDocument(ctx context.Context, r *pb.GetDocumentRequest) (*pb.Document, error) {
	if err := s.check(r.GetName(), r.GetName()); err != nil {
		return nil, err
	}
	if err := unsupported(r); err != nil {
		return nil, err
	}
	t, err := s.txn(ctx, r.GetTransaction())
	if err != nil {
		return nil, err
	}
	path := relPath(r.GetName())
	d, found, err := s.fb.get(ctx, path)
	if err != nil {
		return nil, inTxn(t, err)
	}
	if t != nil {
		if err := t.saw(path, d.Version); err != nil {
			return nil, err
		}
		if err := s.keep(ctx, t); err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, status.Errorf(codes.NotFound, "no document %s", r.GetName())
	}
	return project(s.toDoc(dbName(r.GetName()), d), r.GetMask()), nil
}

func (s *server) BatchGetDocuments(r *pb.BatchGetDocumentsRequest, st pb.Firestore_BatchGetDocumentsServer) error {
	if err := s.check(r.GetDatabase(), r.GetDocuments()...); err != nil {
		return err
	}
	if err := unsupported(r); err != nil {
		return err
	}
	ctx := st.Context()
	t, err := s.txn(ctx, r.GetTransaction())
	if err != nil {
		return err
	}
	var newTxn []byte
	if r.GetNewTransaction() != nil {
		if newTxn, t, err = s.begin(ctx, r.GetNewTransaction()); err != nil {
			return err
		}
	}
	// A transaction keeps its reads before the client gets them, many at once:
	// each time it writes all that it has read so far.
	var ready []*pb.BatchGetDocumentsResponse
	send := func() error {
		if err := s.keep(ctx, t); err != nil {
			return err
		}
		for _, res := range ready {
			if err := st.Send(res); err != nil {
				return err
			}
		}
		ready = ready[:0]
		return nil
	}
	atOnce := 1
	if t != nil {
		atOnce = 100
	}
	for i, name := range r.GetDocuments() {
		path := relPath(name)
		d, found, err := s.fb.get(ctx, path)
		if err != nil {
			return inTxn(t, err)
		}
		if t != nil {
			if err := t.saw(path, d.Version); err != nil {
				return err
			}
		}
		res := &pb.BatchGetDocumentsResponse{ReadTime: readNow(d.updateTime())}
		if i == 0 {
			res.Transaction = newTxn
		}
		if found {
			res.Result = &pb.BatchGetDocumentsResponse_Found{Found: project(s.toDoc(r.GetDatabase(), d), r.GetMask())}
		} else {
			res.Result = &pb.BatchGetDocumentsResponse_Missing{Missing: name}
		}
		if ready = append(ready, res); len(ready) >= atOnce {
			if err := send(); err != nil {
				return err
			}
		}
	}
	return send()
}

func (s *server) BeginTransaction(ctx context.Context, r *pb.BeginTransactionRequest) (*pb.BeginTransactionResponse, error) {
	if err := s.check(r.GetDatabase()); err != nil {
		return nil, err
	}
	id, _, err := s.begin(ctx, r.GetOptions())
	if err != nil {
		return nil, err
	}
	return &pb.BeginTransactionResponse{Transaction: id}, nil
}

func (s *server) Rollback(ctx context.Context, r *pb.RollbackRequest) (*emptypb.Empty, error) {
	s.end(ctx, r.GetTransaction())
	return &emptypb.Empty{}, nil
}

func (s *server) Commit(ctx context.Context, r *pb.CommitRequest) (*pb.CommitResponse, error) {
	t, err := s.txn(ctx, r.GetTransaction())
	if err != nil {
		return nil, err
	}
	defer s.end(context.WithoutCancel(ctx), r.GetTransaction())
	c, err := s.apply(ctx, r.GetDatabase(), r.GetWrites(), t)
	if err != nil {
		return nil, inTxn(t, err)
	}
	return &pb.CommitResponse{WriteResults: c.results, CommitTime: c.time}, nil
}

// Write is the client SDKs' streaming write: a handshake, then batches.
func (s *server) Write(st pb.Firestore_WriteServer) error {
	ctx := st.Context()
	first, err := st.Recv()
	if err != nil {
		return err
	}
	db := first.GetDatabase()
	if err := s.check(db); err != nil {
		return err
	}
	streamID := fmt.Sprintf("%x", time.Now().UnixNano())
	tok := 0
	next := func() []byte { tok++; return fmt.Appendf(nil, "%s-%d", streamID, tok) }
	if err := st.Send(&pb.WriteResponse{StreamId: streamID, StreamToken: next()}); err != nil {
		return err
	}
	for {
		req, err := st.Recv()
		if err != nil {
			return err
		}
		if len(req.GetWrites()) == 0 {
			continue
		}
		c, err := s.apply(ctx, db, req.GetWrites(), nil)
		if err != nil {
			return err
		}
		results, ct := c.logged()
		if err := st.Send(&pb.WriteResponse{StreamToken: next(), WriteResults: results, CommitTime: ct}); err != nil {
			return err
		}
	}
}

// docState is a document as a batch sees it while applying writes.
type docState struct {
	version uint64 // in Flyerbase when the batch began; 0 if absent
	exists  bool
	fields  map[string]*pb.Value
	touched bool
	// updatedAt is fbDoc.updatedAt.
	updatedAt func(*timestamppb.Timestamp) bool
	// stamps are the server timestamps that writes set.
	stamps []stamp
	// verified is set when a verify write names the document.
	verified bool
	// denied is why the caller may not read the document. It is then taken for
	// missing, since the caller may be allowed to create it.
	denied error
	// blind is set when the commit's result doesn't depend on what a denied
	// document is, so that it can be written without knowing.
	blind bool
}

// stamp is a field that a write sets to the time of the commit, which only the
// Data API knows. value is what stands for it until then.
type stamp struct {
	field string
	value *pb.Value
}

// takeStamps takes the server timestamps that no later write replaced out of
// the document, as transforms for the Data API.
func (st *docState) takeStamps() []fbTransform {
	var out []fbTransform
	for _, x := range st.stamps {
		if v, _ := lookup(st.fields, fieldSegs(x.field)); v == x.value {
			deletePath(st.fields, fieldSegs(x.field))
			out = append(out, fbTransform{Field: fieldPath(x.field), Op: "serverTimestamp"})
		}
	}
	return out
}

// apply commits Firestore writes as one Flyerbase batch: directly when the
// Data API can express them (direct), and otherwise by computing each
// document's next state here (masks, transforms, preconditions) and
// writing it whole with a version check, which has the same result. Plain batches retry on
// a version conflict; a transaction's conflict goes back to the SDK, which
// retries the transaction.
func (s *server) apply(ctx context.Context, db string, writes []*pb.Write, t *txn) (committed, error) {
	if err := s.checkWrites(db, writes); err != nil {
		return committed{}, err
	}
	for attempt := 0; ; attempt++ {
		c, err := s.applyOnce(ctx, db, writes, t)
		if status.Code(err) == codes.Aborted && t == nil && attempt < 5 {
			continue
		}
		return c, err
	}
}

func (s *server) applyOnce(ctx context.Context, db string, writes []*pb.Write, t *txn) (committed, error) {
	if c, ok, err := s.direct(ctx, db, writes, t); ok {
		return c, err
	}
	now := timestamppb.Now()
	states := map[string]*docState{}
	var order []string
	transformResults := make([][]*pb.Value, len(writes))

	state := func(path string) (*docState, error) {
		if st, ok := states[path]; ok {
			return st, nil
		}
		d, found, err := s.fb.get(ctx, path)
		var denied error
		if status.Code(err) == codes.PermissionDenied {
			denied, err = err, nil
		}
		if err != nil {
			return nil, err
		}
		st := &docState{denied: denied, version: d.Version, updatedAt: d.updatedAt, exists: found, fields: map[string]*pb.Value{}}
		if found {
			st.fields = jsonToDoc(d.Data, d.Types, db)
		}
		if t != nil {
			t.mu.Lock()
			rv, read := t.reads.Docs[path]
			t.mu.Unlock()
			if read && rv != d.Version {
				return nil, status.Errorf(codes.Aborted, "%s changed since the transaction read it", path)
			}
		}
		states[path] = st
		order = append(order, path)
		return st, nil
	}

	for i, w := range writes {
		var name string
		verify := false
		switch op := w.GetOperation().(type) {
		case *pb.Write_Update:
			name = op.Update.GetName()
		case *pb.Write_Delete:
			name = op.Delete
		case nil:
			if name, verify = verifyName(w); !verify {
				return committed{}, status.Error(codes.InvalidArgument, "a write with no operation")
			}
		default:
			return committed{}, status.Errorf(codes.Unimplemented, "write %T", op)
		}
		path := relPath(name)
		st, err := state(path)
		if err != nil {
			return committed{}, err
		}
		if st.denied != nil && !st.touched && w.GetCurrentDocument() == nil && !verify {
			st.blind = w.GetDelete() != "" || w.GetUpdateMask() == nil
		}
		if st.denied != nil && !st.touched && (verify || w.GetCurrentDocument().GetUpdateTime() != nil || w.GetCurrentDocument().GetExists()) {
			return committed{}, st.denied
		}
		if pc := w.GetCurrentDocument(); pc != nil {
			switch c := pc.GetConditionType().(type) {
			case *pb.Precondition_Exists:
				if c.Exists && !st.exists && st.touched {
					// Not a missing document but a commit that contradicts
					// itself: an earlier write in it deleted the document.
					return committed{}, status.Errorf(codes.InvalidArgument, "cannot update a document deleted earlier in the same commit: %s", name)
				}
				if c.Exists && !st.exists {
					return committed{}, status.Errorf(codes.NotFound, "no document to update: %s", name)
				}
				if !c.Exists && st.exists {
					return committed{}, status.Errorf(codes.AlreadyExists, "document already exists: %s", name)
				}
			case *pb.Precondition_UpdateTime:
				if !st.exists || !st.updatedAt(c.UpdateTime) {
					return committed{}, status.Errorf(codes.FailedPrecondition, "%s was updated since %v", name, c.UpdateTime.AsTime())
				}
			}
		}
		if verify {
			// Its precondition holds for the version read here, which goes
			// with the commit as a read: the web SDK sends no transaction,
			// so the check must hold when the writes are applied too.
			st.verified = true
			continue
		}
		st.touched = true
		switch op := w.GetOperation().(type) {
		case *pb.Write_Delete:
			st.exists = false
			st.fields = map[string]*pb.Value{}
		case *pb.Write_Update:
			if mask := w.GetUpdateMask(); mask != nil {
				for _, f := range mask.GetFieldPaths() {
					segs := fieldSegs(f)
					if v, ok := lookup(op.Update.GetFields(), segs); ok {
						setPath(st.fields, segs, v)
					} else {
						deletePath(st.fields, segs)
					}
				}
			} else {
				st.fields = maps.Clone(op.Update.GetFields())
				if st.fields == nil {
					st.fields = map[string]*pb.Value{}
				}
			}
			st.exists = true
			for _, tr := range w.GetUpdateTransforms() {
				v, err := transform(st.fields, tr, now)
				if err != nil {
					return committed{}, err
				}
				transformResults[i] = append(transformResults[i], v)
				if tr.GetSetToServerValue() == pb.DocumentTransform_FieldTransform_REQUEST_TIME {
					st.stamps = append(st.stamps, stamp{field: tr.GetFieldPath(), value: v})
				}
			}
		}
	}

	var fbw []fbWrite
	reads, queries := t.read()
	optional := map[string]bool{}
	for _, path := range order {
		st := states[path]
		if st.verified && !st.touched && !slices.ContainsFunc(reads, func(r fbRead) bool { return r.Path == path }) {
			reads = append(reads, fbRead{Path: path, Version: st.version})
		}
		if !st.touched {
			continue
		}
		ifVersion := &st.version
		if st.blind {
			ifVersion = nil
		}
		switch {
		case st.exists:
			stamps := st.takeStamps()
			data, types, err := docToJSON(st.fields, db)
			if err != nil {
				return committed{}, status.Error(codes.InvalidArgument, err.Error())
			}
			fbw = append(fbw, fbWrite{Op: "set", Path: path, Data: data, Types: types, Transforms: stamps, IfVersion: ifVersion})
		default:
			// Also when it isn't there: the rules have to allow it.
			fbw = append(fbw, fbWrite{Op: "delete", Path: path, IfVersion: ifVersion})
			if st.version == 0 {
				optional[path] = true
			}
		}
	}
	var res fbCommitResult
	if len(fbw) > 0 {
		var err error
		res, err = s.commitOptional(ctx, reads, queries, fbw, optional)
		if status.Code(err) == codes.NotFound && len(missingDocs(err)) == 0 {
			// A Data API from before it named them.
			fbw = slices.DeleteFunc(fbw, func(w fbWrite) bool { return w.Op == "delete" && optional[w.Path] })
			res, err = s.commitOptional(ctx, reads, queries, fbw, nil)
		}
		if status.Code(err) == codes.Aborted {
			for _, st := range states {
				if st.denied != nil && !st.blind {
					return committed{}, st.denied // it is there after all
				}
			}
		}
		if err != nil {
			return committed{}, err
		}
	} else if err := s.checkReads(ctx, reads, queries); err != nil {
		return committed{}, err
	}
	for path, st := range states {
		for _, x := range st.stamps {
			if at, ok := res.at[path]; ok {
				x.value.ValueType = &pb.Value_TimestampValue{TimestampValue: timestamppb.New(at)}
			}
		}
	}
	return s.committedAs(writes, res, transformResults), nil
}

// checkReads is a commit with nothing to write: the transaction's reads
// must still be the documents' versions, as a batch would check them, and its
// queries' results still the same.
func (s *server) checkReads(ctx context.Context, reads []fbRead, queries []json.RawMessage) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for _, r := range reads {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			d, _, err := s.fb.get(gctx, r.Path)
			if err != nil {
				return err
			}
			if d.Version != r.Version {
				return status.Errorf(codes.Aborted, "%s changed since the transaction read it", r.Path)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if len(queries) == 0 {
		return nil
	}
	_, err := s.fb.commit(ctx, nil, queries, nil)
	return err
}

func lookup(fields map[string]*pb.Value, segs []string) (*pb.Value, bool) {
	v, ok := fields[segs[0]]
	if !ok {
		return nil, false
	}
	if len(segs) == 1 {
		return v, true
	}
	m := v.GetMapValue()
	if m == nil {
		return nil, false
	}
	return lookup(m.GetFields(), segs[1:])
}

func setPath(fields map[string]*pb.Value, segs []string, v *pb.Value) {
	if len(segs) == 1 {
		fields[segs[0]] = v
		return
	}
	cur := fields[segs[0]].GetMapValue()
	next := map[string]*pb.Value{}
	if cur != nil {
		next = maps.Clone(cur.GetFields())
	}
	setPath(next, segs[1:], v)
	fields[segs[0]] = &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: next}}}
}

func deletePath(fields map[string]*pb.Value, segs []string) {
	if len(segs) == 1 {
		delete(fields, segs[0])
		return
	}
	cur := fields[segs[0]].GetMapValue()
	if cur == nil {
		return
	}
	next := maps.Clone(cur.GetFields())
	deletePath(next, segs[1:])
	fields[segs[0]] = &pb.Value{ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{Fields: next}}}
}

// transform applies one field transform and returns its result.
func transform(fields map[string]*pb.Value, tr *pb.DocumentTransform_FieldTransform, now *timestamppb.Timestamp) (*pb.Value, error) {
	segs := fieldSegs(tr.GetFieldPath())
	cur, _ := lookup(fields, segs)
	var next *pb.Value
	switch x := tr.GetTransformType().(type) {
	case *pb.DocumentTransform_FieldTransform_SetToServerValue:
		// Until the Data API sets it to the commit's time.
		next = &pb.Value{ValueType: &pb.Value_TimestampValue{TimestampValue: now}}
	case *pb.DocumentTransform_FieldTransform_Increment:
		next = numOp(cur, x.Increment, func(a, b float64) float64 { return a + b }, event.AddWhole)
	case *pb.DocumentTransform_FieldTransform_Maximum:
		next = x.Maximum // what a field that holds no number becomes
		if isNumber(cur) {
			next = numOp(cur, x.Maximum, func(a, b float64) float64 { return max(a, b) }, func(a, b int64) int64 { return max(a, b) })
		}
	case *pb.DocumentTransform_FieldTransform_Minimum:
		next = x.Minimum // what a field that holds no number becomes
		if isNumber(cur) {
			next = numOp(cur, x.Minimum, func(a, b float64) float64 { return min(a, b) }, func(a, b int64) int64 { return min(a, b) })
		}
	case *pb.DocumentTransform_FieldTransform_AppendMissingElements:
		vals := append([]*pb.Value(nil), cur.GetArrayValue().GetValues()...)
		for _, e := range x.AppendMissingElements.GetValues() {
			if !containsValue(vals, e) {
				vals = append(vals, e)
			}
		}
		next = &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: vals}}}
	case *pb.DocumentTransform_FieldTransform_RemoveAllFromArray:
		var vals []*pb.Value
		for _, e := range cur.GetArrayValue().GetValues() {
			if !containsValue(x.RemoveAllFromArray.GetValues(), e) {
				vals = append(vals, e)
			}
		}
		next = &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: vals}}}
	default:
		return nil, status.Errorf(codes.Unimplemented, "transform %T", x)
	}
	setPath(fields, segs, next)
	if _, ok := tr.GetTransformType().(*pb.DocumentTransform_FieldTransform_SetToServerValue); ok {
		return next, nil
	}
	// Firestore returns the new value only for server timestamps and
	// numeric transforms; arrays answer null.
	if next.GetArrayValue() != nil {
		return &pb.Value{ValueType: &pb.Value_NullValue{}}, nil
	}
	return next, nil
}

func isNumber(v *pb.Value) bool {
	switch v.GetValueType().(type) {
	case *pb.Value_IntegerValue, *pb.Value_DoubleValue:
		return true
	}
	return false
}

func numOp(cur, by *pb.Value, f func(a, b float64) float64, i func(a, b int64) int64) *pb.Value {
	ci, cInt := cur.GetValueType().(*pb.Value_IntegerValue)
	bi, bInt := by.GetValueType().(*pb.Value_IntegerValue)
	if !isNumber(cur) {
		// Not a number yet: Firestore treats it as 0 for increment.
		cInt, ci = true, &pb.Value_IntegerValue{IntegerValue: 0}
	}
	if cInt && bInt {
		return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: i(ci.IntegerValue, bi.IntegerValue)}}
	}
	return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f(asFloat(cur), asFloat(by))}}
}

func asFloat(v *pb.Value) float64 {
	switch x := v.GetValueType().(type) {
	case *pb.Value_IntegerValue:
		return float64(x.IntegerValue)
	case *pb.Value_DoubleValue:
		return x.DoubleValue
	}
	return 0
}

func containsValue(vals []*pb.Value, v *pb.Value) bool {
	for _, e := range vals {
		if compareValues(e, v) == 0 {
			return true
		}
	}
	return false
}

// project applies a read mask.
func project(d *pb.Document, mask *pb.DocumentMask) *pb.Document {
	if mask == nil {
		return d
	}
	f := map[string]*pb.Value{}
	for _, p := range mask.GetFieldPaths() {
		segs := fieldSegs(p)
		if v, ok := lookup(d.Fields, segs); ok {
			setPath(f, segs, v)
		}
	}
	d.Fields = f
	return d
}
