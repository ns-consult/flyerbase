package firestoreapi

import (
	"context"
	"encoding/json"
	"math"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fbTransform is a Data API field transform (dataapi.Transform).
type fbTransform struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value,omitempty"`
}

// direct commits Firestore writes as one Data API batch that carries their
// masks, transforms and preconditions, so Flyerbase applies Firestore's
// semantics at commit: one call, rules see an update with its mask, and
// server timestamps are the commit time (issue #316). ok is false when a
// write needs what the Data API can't express; apply then falls back to
// reading the documents and writing them whole.
func (s *server) direct(ctx context.Context, db string, writes []*pb.Write, t *txn) (results []*pb.WriteResult, ct *timestamppb.Timestamp, ok bool, err error) {
	fbw := make([]fbWrite, 0, len(writes))
	// kinds records each transform's result type: "timestamp", "double",
	// "number" or "array".
	kinds := make([][]string, len(writes))
	seen := map[string]bool{}
	for i, w := range writes {
		fw, k, ok, err := directWrite(w, db)
		if err != nil {
			return nil, nil, true, err
		}
		if !ok || seen[fw.Path] {
			// Two writes to one document apply in order in Firestore; the
			// Data API takes one write per document.
			return nil, nil, false, nil
		}
		seen[fw.Path] = true
		fbw = append(fbw, fw)
		kinds[i] = k
	}
	var reads []fbRead
	if t != nil {
		t.mu.Lock()
		for p, v := range t.reads {
			reads = append(reads, fbRead{Path: p, Version: v})
		}
		t.mu.Unlock()
	}
	res, err := s.fb.commit(ctx, reads, fbw)
	if err != nil {
		return nil, nil, true, preconditionStatus(err, writes)
	}
	var maxVer uint64
	for _, w := range res.Writes {
		maxVer = max(maxVer, w.Version)
	}
	ct = versionTime(maxVer)
	results = make([]*pb.WriteResult, len(writes))
	for i := range writes {
		r := &pb.WriteResult{UpdateTime: ct}
		if i < len(res.Writes) {
			r.UpdateTime = versionTime(res.Writes[i].Version)
			for j, kind := range kinds[i] {
				var v any
				if j < len(res.Writes[i].TransformResults) {
					v = res.Writes[i].TransformResults[j]
				}
				r.TransformResults = append(r.TransformResults, transformResult(kind, v))
			}
		}
		results[i] = r
	}
	return results, ct, true, nil
}

// directWrite maps one Firestore write to a Data API write.
func directWrite(w *pb.Write, db string) (fw fbWrite, kinds []string, ok bool, err error) {
	var ifVersion *uint64
	exists := 0 // -1 must not exist, 1 must exist
	switch c := w.GetCurrentDocument().GetConditionType().(type) {
	case *pb.Precondition_Exists:
		exists = -1
		if c.Exists {
			exists = 1
		}
	case *pb.Precondition_UpdateTime:
		v := timeVersion(c.UpdateTime)
		if v == 0 {
			return fw, nil, false, nil
		}
		ifVersion = &v
	}
	switch op := w.GetOperation().(type) {
	case *pb.Write_Delete:
		if exists != 0 || len(w.GetUpdateTransforms()) > 0 {
			return fw, nil, false, nil
		}
		return fbWrite{Op: "delete", Path: relPath(op.Delete), IfVersion: ifVersion}, nil, true, nil
	case *pb.Write_Update:
		fw = fbWrite{Path: relPath(op.Update.GetName()), IfVersion: ifVersion}
		data, err := docToJSON(op.Update.GetFields(), db)
		if err != nil {
			return fw, nil, true, status.Error(codes.InvalidArgument, err.Error())
		}
		mask := w.GetUpdateMask()
		switch {
		case mask == nil && exists == 0:
			fw.Op = "set"
		case mask == nil && exists < 0:
			fw.Op = "create"
		case mask != nil && exists > 0, mask != nil && ifVersion != nil:
			fw.Op = "update"
		case mask != nil && exists == 0:
			fw.Op = "merge"
		default:
			return fw, nil, false, nil
		}
		if mask != nil {
			fw.UpdateMask = []string{}
			for _, p := range mask.GetFieldPaths() {
				// A field's types travel with it, and the mask clears the
				// old ones.
				fw.UpdateMask = append(fw.UpdateMask, p, typesField+"."+p)
			}
		}
		for _, tr := range w.GetUpdateTransforms() {
			ft, kind, typ, ok := directTransform(tr)
			if !ok {
				return fw, nil, false, nil
			}
			fw.Transforms = append(fw.Transforms, ft)
			kinds = append(kinds, kind)
			if typ == "" {
				continue
			}
			// The result's type goes in the sidecar beside it.
			if data == nil {
				data = map[string]any{}
			}
			types, _ := data[typesField].(map[string]any)
			if types == nil {
				types = map[string]any{}
				data[typesField] = types
			}
			setJSONPath(types, fieldSegs(ft.Field), typ)
			if fw.UpdateMask != nil {
				fw.UpdateMask = append(fw.UpdateMask, typesField+"."+ft.Field)
			}
		}
		fw.Data = data
		return fw, kinds, true, nil
	}
	return fw, nil, false, nil
}

// directTransform maps a field transform. typ is the sidecar type its
// result needs, if any.
func directTransform(tr *pb.DocumentTransform_FieldTransform) (ft fbTransform, kind, typ string, ok bool) {
	ft.Field = fieldPath(tr.GetFieldPath())
	operand := func(v *pb.Value) (any, string, bool) {
		switch x := v.GetValueType().(type) {
		case *pb.Value_IntegerValue:
			// The Data API's numbers are doubles: exact up to 2^53.
			if x.IntegerValue > 1<<53 || x.IntegerValue < -(1<<53) {
				return nil, "", false
			}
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

func setJSONPath(m map[string]any, segs []string, v any) {
	for _, s := range segs[:len(segs)-1] {
		child, ok := m[s].(map[string]any)
		if !ok {
			child = map[string]any{}
			m[s] = child
		}
		m = child
	}
	m[segs[len(segs)-1]] = v
}

// preconditionStatus gives a failed batch the code Firestore would. The
// Data API names the document whose version check failed; when that check
// came from the write's precondition, a create is ALREADY_EXISTS and an
// update time FAILED_PRECONDITION. A transaction's stale read stays
// ABORTED, so the SDK retries it.
func preconditionStatus(err error, writes []*pb.Write) error {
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
