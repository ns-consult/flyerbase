package firestoreapi

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ns-consult/flyerbase/internal/query"
)

// fbTransform is a Data API field transform (dataapi.Transform).
type fbTransform struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value,omitempty"`
}

// committed is what a commit did.
type committed struct {
	results []*pb.WriteResult // with the real times
	time    *timestamppb.Timestamp
	// versions are the results' ones. version is the latest, or the latest that
	// is known if nothing was written.
	versions []uint64
	version  uint64
}

// committedAs puts a commit's results together: for each write what the Data
// API says of its document, and the transforms' results.
func (s *server) committedAs(writes []*pb.Write, res fbCommitResult, transformed [][]*pb.Value) committed {
	var c committed
	versions, times := map[string]uint64{}, map[string]*timestamppb.Timestamp{}
	for _, w := range res.Writes {
		versions[w.Path], times[w.Path] = w.Version, timestamppb.New(res.at[w.Path])
		c.version = max(c.version, w.Version)
	}
	if c.version == 0 {
		c.version = s.fb.written.Load()
	}
	if c.time = latest(slices.Collect(maps.Values(times))...); c.time == nil {
		c.time = readNow() // nothing was written
	}
	for i, w := range writes {
		name := w.GetDelete()
		if u := w.GetUpdate(); u != nil {
			name = u.GetName()
		}
		at, version := c.time, c.version
		if t, ok := times[relPath(name)]; ok {
			at, version = t, versions[relPath(name)]
		}
		c.results = append(c.results, &pb.WriteResult{UpdateTime: at, TransformResults: transformed[i]})
		c.versions = append(c.versions, version)
	}
	return c
}

// logged gives the results the times of a client SDK's cache (see versionTime).
func (c committed) logged() ([]*pb.WriteResult, *timestamppb.Timestamp) {
	for i, r := range c.results {
		r.UpdateTime = versionTime(c.versions[i])
	}
	return c.results, versionTime(c.version)
}

// direct commits Firestore writes as one Data API batch that carries their
// masks, transforms and preconditions, so Flyerbase applies Firestore's
// semantics at commit: one call, rules see an update with its mask, and
// server timestamps are the commit time (issue #316). ok is false when a
// write needs what the Data API can't express; apply then falls back to
// reading the documents and writing them whole.
func (s *server) direct(ctx context.Context, db string, writes []*pb.Write, t *txn) (c committed, ok bool, err error) {
	fbw := make([]fbWrite, 0, len(writes))
	// kinds records each transform's result type: "timestamp", "double",
	// "number" or "array".
	kinds := make([][]string, len(writes))
	seen := map[string]bool{}
	if len(writes) == 0 {
		return c, false, nil // nothing to send; apply checks the reads
	}
	for i, w := range writes {
		fw, k, ok, err := directWrite(w, db)
		if err != nil {
			return c, true, err
		}
		if !ok || seen[fw.Path] {
			// Two writes to one document apply in order in Firestore; the
			// Data API takes one write per document.
			return c, false, nil
		}
		seen[fw.Path] = true
		fbw = append(fbw, fw)
		kinds[i] = k
	}
	reads, queries := t.read()
	optional := map[string]bool{} // Firestore deletes a missing document without complaint
	for _, w := range writes {
		if isPlainDelete(w) {
			optional[relPath(w.GetDelete())] = true
		}
	}
	res, err := s.commitOptional(ctx, reads, queries, fbw, optional)
	if status.Code(err) == codes.NotFound && len(optional) > 0 && len(missingDocs(err)) == 0 {
		// A Data API from before it named them. Nothing was written: work it
		// out in apply.
		return c, false, nil
	}
	if status.Code(err) == codes.InvalidArgument && strings.Contains(status.Convert(err).Message(), "ifUpdateTime") {
		return c, false, nil // from before it knew this precondition
	}
	if err != nil {
		return c, true, preconditionStatus(err, writes)
	}
	done := map[string]fbWriteResult{}
	for _, w := range res.Writes {
		done[w.Path] = w
	}
	transformed := make([][]*pb.Value, len(writes))
	for i := range writes {
		w, ok := done[fbw[i].Path]
		if !ok {
			continue // a delete of nothing
		}
		for j, kind := range kinds[i] {
			var v any
			if j < len(w.TransformResults) {
				v = w.TransformResults[j]
			}
			transformed[i] = append(transformed[i], transformResult(kind, v))
		}
	}
	return s.committedAs(writes, res, transformed), true, nil
}

// directWrite maps one Firestore write to a Data API write.
func directWrite(w *pb.Write, db string) (fw fbWrite, kinds []string, ok bool, err error) {
	var ifVersion *uint64
	var ifUpdateTime *time.Time
	exists := 0 // -1 must not exist, 1 must exist
	switch c := w.GetCurrentDocument().GetConditionType().(type) {
	case *pb.Precondition_Exists:
		exists = -1
		if c.Exists {
			exists = 1
		}
	case *pb.Precondition_UpdateTime:
		if at := c.UpdateTime.AsTime(); !at.Before(realTimes) {
			ifUpdateTime = &at
			break
		}
		v := timeVersion(c.UpdateTime)
		if v == 0 {
			return fw, nil, false, nil
		}
		ifVersion = &v
	}
	switch op := w.GetOperation().(type) {
	case nil:
		return fw, nil, false, nil // a verify: apply checks it
	case *pb.Write_Delete:
		if exists < 0 || len(w.GetUpdateTransforms()) > 0 {
			return fw, nil, false, nil
		}
		return fbWrite{Op: "delete", Path: relPath(op.Delete), IfVersion: ifVersion, IfUpdateTime: ifUpdateTime}, nil, true, nil
	case *pb.Write_Update:
		fw = fbWrite{Path: relPath(op.Update.GetName()), IfVersion: ifVersion, IfUpdateTime: ifUpdateTime}
		data, types, err := docToJSON(op.Update.GetFields(), db)
		if err != nil {
			return fw, nil, true, status.Error(codes.InvalidArgument, err.Error())
		}
		mask := w.GetUpdateMask()
		switch {
		case mask == nil && exists == 0:
			fw.Op = "set"
		case mask == nil && exists < 0:
			fw.Op = "create"
		case mask != nil && exists > 0, mask != nil && (ifVersion != nil || ifUpdateTime != nil):
			fw.Op = "update"
		case mask != nil && exists == 0:
			fw.Op = "merge"
		default:
			return fw, nil, false, nil
		}
		if mask != nil {
			fw.UpdateMask = unstamped(mask.GetFieldPaths(), w.GetUpdateTransforms())
			if len(fw.UpdateMask) == 0 {
				// With no mask the Data API writes every field it is sent;
				// Firestore writes none, so none is sent.
				data = map[string]any{}
			}
			// The Data API takes types only for what the mask touches.
			types = typesUnder(types, fw.UpdateMask)
		}
		for _, tr := range w.GetUpdateTransforms() {
			ft, kind, typ, ok := directTransform(tr)
			if !ok {
				return fw, nil, false, nil
			}
			fw.Transforms = append(fw.Transforms, ft)
			kinds = append(kinds, kind)
			// The Data API types a server timestamp itself; a double
			// operand makes the result a double.
			if typ == "double" {
				if types == nil {
					types = map[string]string{}
				}
				types[query.FormatTypePath(fieldSegs(ft.Field))] = typ
			}
		}
		fw.Data, fw.Types = data, types
		return fw, kinds, true, nil
	}
	return fw, nil, false, nil
}

// unstamped is mask without the fields that a transform sets to the server
// time. Firestore lets a field be in both, as the SDKs' mergeFields does;
// the Data API refuses that. The time replaces whatever the mask would
// write to the field, so leaving it out of the mask changes nothing.
func unstamped(mask []string, transforms []*pb.DocumentTransform_FieldTransform) []string {
	stamped := map[string]bool{}
	for _, tr := range transforms {
		if tr.GetSetToServerValue() == pb.DocumentTransform_FieldTransform_REQUEST_TIME {
			stamped[query.FormatFieldPath(fieldSegs(tr.GetFieldPath()))] = true
		}
	}
	out := make([]string, 0, len(mask))
	for _, f := range mask {
		if !stamped[query.FormatFieldPath(fieldSegs(f))] {
			out = append(out, f)
		}
	}
	return out
}

// directTransform maps a field transform. typ is the sidecar type its
// result needs, if any.
func directTransform(tr *pb.DocumentTransform_FieldTransform) (ft fbTransform, kind, typ string, ok bool) {
	ft.Field = fieldPath(tr.GetFieldPath())
	operand := func(v *pb.Value) (any, string, bool) {
		switch x := v.GetValueType().(type) {
		case *pb.Value_IntegerValue:
			return x.IntegerValue, "number", true
		case *pb.Value_DoubleValue:
			if math.IsNaN(x.DoubleValue) || math.IsInf(x.DoubleValue, 0) {
				return nil, "", false
			}
			return x.DoubleValue, "double", true
		}
		return nil, "", false
	}
	elements := func(a *pb.ArrayValue) ([]any, bool) {
		out := make([]any, 0, len(a.GetValues()))
		for _, v := range a.GetValues() {
			types := map[string]string{}
			j, err := valueToJSON(v, "", types, "")
			if err != nil || len(types) > 0 {
				// A typed element would need its own sidecar entry.
				return nil, false
			}
			out = append(out, j)
		}
		return out, true
	}
	switch x := tr.GetTransformType().(type) {
	case *pb.DocumentTransform_FieldTransform_SetToServerValue:
		if x.SetToServerValue != pb.DocumentTransform_FieldTransform_REQUEST_TIME {
			return ft, "", "", false
		}
		ft.Op = "serverTimestamp"
		return ft, "timestamp", "timestamp", true
	case *pb.DocumentTransform_FieldTransform_Increment:
		ft.Op = "increment"
		ft.Value, kind, ok = operand(x.Increment)
	case *pb.DocumentTransform_FieldTransform_Maximum:
		ft.Op = "maximum"
		ft.Value, kind, ok = operand(x.Maximum)
	case *pb.DocumentTransform_FieldTransform_Minimum:
		ft.Op = "minimum"
		ft.Value, kind, ok = operand(x.Minimum)
	case *pb.DocumentTransform_FieldTransform_AppendMissingElements:
		ft.Op = "arrayUnion"
		ft.Value, ok = elements(x.AppendMissingElements)
		return ft, "array", "", ok
	case *pb.DocumentTransform_FieldTransform_RemoveAllFromArray:
		ft.Op = "arrayRemove"
		ft.Value, ok = elements(x.RemoveAllFromArray)
		return ft, "array", "", ok
	default:
		return ft, "", "", false
	}
	if kind == "double" {
		// A double operand makes the result a double, even a whole one.
		typ = "double"
	}
	return ft, kind, typ, ok
}

// transformResult is a transform's result as Firestore returns it.
func transformResult(kind string, v any) *pb.Value {
	if f, ok := query.ParseDouble(v); ok && (kind == "double" || kind == "number") {
		return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
	}
	switch kind {
	case "timestamp":
		if s, ok := v.(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
				return &pb.Value{ValueType: &pb.Value_TimestampValue{TimestampValue: timestamppb.New(t)}}
			}
		}
	case "double":
		if f, ok := num(v); ok {
			return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
		}
	case "number":
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: i}}
			}
		}
		if f, ok := num(v); ok {
			if f == math.Trunc(f) && math.Abs(f) <= 1<<53 {
				return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: int64(f)}}
			}
			return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
		}
	}
	// Firestore answers null for the array transforms.
	return &pb.Value{ValueType: &pb.Value_NullValue{}}
}

// typesUnder keeps the type map entries that one of the mask paths
// touches: the path itself or anything under it.
func typesUnder(types map[string]string, mask []string) map[string]string {
	var out map[string]string
	for k, t := range types {
		segs, err := query.TypePath(k)
		if err != nil {
			continue
		}
		for _, m := range mask {
			ms := fieldSegs(m)
			if len(segs) >= len(ms) && slices.Equal(segs[:len(ms)], ms) {
				if out == nil {
					out = map[string]string{}
				}
				out[k] = t
				break
			}
		}
	}
	return out
}

// preconditionStatus gives a failed batch the code Firestore would. The
// Data API names the document whose version check failed; when that check
// came from the write's precondition, a create is ALREADY_EXISTS and an
// update time FAILED_PRECONDITION. A transaction's stale read stays
// ABORTED, so the SDK retries it.
func preconditionStatus(err error, writes []*pb.Write) error {
	if missing := missingDocs(err); status.Code(err) == codes.NotFound && len(missing) > 0 {
		return status.Errorf(codes.NotFound, "no document to delete: %s", strings.Join(missing, ", "))
	}
	if status.Code(err) != codes.Aborted {
		return err
	}
	msg := status.Convert(err).Message()
	var conflict struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(msg), &conflict) != nil || conflict.Path == "" {
		return err
	}
	for _, w := range writes {
		name := w.GetDelete()
		if u := w.GetUpdate(); u != nil {
			name = u.GetName()
		}
		if relPath(name) != conflict.Path {
			continue
		}
		switch c := w.GetCurrentDocument().GetConditionType().(type) {
		case *pb.Precondition_Exists:
			if !c.Exists {
				return status.Errorf(codes.AlreadyExists, "document already exists: %s", name)
			}
		case *pb.Precondition_UpdateTime:
			return status.Errorf(codes.FailedPrecondition, "%s was updated since %v", name, c.UpdateTime.AsTime())
		}
	}
	return err
}

// commitOptional commits a batch without those deletes in optional whose
// document isn't there. The Data API refuses such a batch, writes nothing and
// names them, once the rules allow all of its writes.
func (s *server) commitOptional(ctx context.Context, reads []fbRead, queries []json.RawMessage, writes []fbWrite, optional map[string]bool) (fbCommitResult, error) {
	for {
		if len(writes) == 0 {
			return fbCommitResult{}, s.checkReads(ctx, reads, queries)
		}
		res, err := s.fb.commit(ctx, reads, queries, writes)
		if status.Code(err) != codes.NotFound {
			return res, err
		}
		missing := missingDocs(err)
		rest := slices.DeleteFunc(slices.Clone(writes), func(w fbWrite) bool {
			return w.Op == "delete" && optional[w.Path] && slices.Contains(missing, w.Path)
		})
		if len(rest) != len(writes)-len(missing) || len(missing) == 0 {
			return res, err
		}
		writes = rest
	}
}

// missingDocs are the documents that a refused batch deletes and that aren't there.
func missingDocs(err error) []string {
	var body struct {
		Missing []string `json:"missing"`
	}
	_ = json.Unmarshal([]byte(status.Convert(err).Message()), &body)
	return body.Missing
}

// isPlainDelete reports whether w deletes a document with no precondition.
func isPlainDelete(w *pb.Write) bool {
	return w.GetDelete() != "" && w.GetCurrentDocument() == nil
}

// fromJSON reads a request's JSON into m. Verify writes, which the Go
// protos don't know, end up where verifyName finds them, as over gRPC.
func fromJSON(b []byte, m proto.Message) error {
	if err := unmarshal.Unmarshal(b, m); err != nil {
		return err
	}
	req, ok := m.(interface{ GetWrites() []*pb.Write })
	if !ok || len(req.GetWrites()) == 0 {
		return nil
	}
	var raw struct {
		Writes []struct {
			Verify string `json:"verify"`
		} `json:"writes"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	for i, w := range req.GetWrites() {
		if i < len(raw.Writes) && raw.Writes[i].Verify != "" {
			setVerify(w, raw.Writes[i].Verify)
		}
	}
	return nil
}

// setVerify makes w a verify write of the document name.
func setVerify(w *pb.Write, name string) {
	w.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, verifyField, protowire.BytesType), name))
}

// verifyField is Write.verify's number.
const verifyField = 5

// verifyName is the document a verify write names (Write.verify),
// which the Go protos don't have: the JS SDK sends one for each document a
// transaction read and did not write, with the precondition it read under.
func verifyName(w *pb.Write) (string, bool) {
	b := w.ProtoReflect().GetUnknown()
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", false
		}
		b = b[n:]
		if num == verifyField && typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return "", false
			}
			return string(v), true
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return "", false
		}
		b = b[n:]
	}
	return "", false
}
