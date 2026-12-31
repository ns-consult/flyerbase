package firestoreapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"strconv"
	"strings"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

const nameField = "__name__"

var fieldOps = map[pb.StructuredQuery_FieldFilter_Operator]string{
	pb.StructuredQuery_FieldFilter_LESS_THAN:             "<",
	pb.StructuredQuery_FieldFilter_LESS_THAN_OR_EQUAL:    "<=",
	pb.StructuredQuery_FieldFilter_GREATER_THAN:          ">",
	pb.StructuredQuery_FieldFilter_GREATER_THAN_OR_EQUAL: ">=",
	pb.StructuredQuery_FieldFilter_EQUAL:                 "==",
	pb.StructuredQuery_FieldFilter_NOT_EQUAL:             "!=",
	pb.StructuredQuery_FieldFilter_ARRAY_CONTAINS:        "array-contains",
	pb.StructuredQuery_FieldFilter_IN:                    "in",
	pb.StructuredQuery_FieldFilter_ARRAY_CONTAINS_ANY:    "array-contains-any",
	pb.StructuredQuery_FieldFilter_NOT_IN:                "not-in",
}

// plan is a Firestore query as Flyerbase runs it, plus what the proxy does
// on top: offset, end cursor, field selection and a total limit across
// Flyerbase's 1000-document pages.
type plan struct {
	q      fbQuery
	limit  int // 0: no limit
	offset int
	end    *pb.Cursor
	orders []*pb.StructuredQuery_Order
	sel    *pb.StructuredQuery_Projection
	// sums is a query whose documents are only added up. A transaction need
	// not remember each: the query stands for them.
	sums bool
	// distance is the field that each result's distance goes to (findNearest).
	distance string
}

func buildQuery(parent string, sq *pb.StructuredQuery) (plan, error) {
	var p plan
	from := sq.GetFrom()
	if len(from) != 1 {
		return p, status.Error(codes.InvalidArgument, "a query reads exactly one collection")
	}
	base := relPath(parent)
	if id := from[0].GetCollectionId(); reservedID(id) {
		return p, status.Errorf(codes.InvalidArgument, "Collection id %q is invalid because it is reserved.", id)
	}
	switch {
	case from[0].GetAllDescendants() && from[0].GetCollectionId() == "":
		// Everything below a path, whatever the collections there are called:
		// the Admin SDKs' recursiveDelete.
		p.q.AllDescendants, p.q.Parent = true, base
	case from[0].GetAllDescendants():
		if base != "" {
			return p, status.Error(codes.Unimplemented, "collection group queries under a document are not supported")
		}
		p.q.CollectionGroup = from[0].GetCollectionId()
	default:
		p.q.Collection = strings.TrimPrefix(base+"/"+from[0].GetCollectionId(), "/")
	}
	db := dbName(parent)
	if err := addFilter(&p.q, sq.GetWhere(), db); err != nil {
		return p, err
	}
	for _, o := range sq.GetOrderBy() {
		f := fieldPath(o.GetField().GetFieldPath())
		p.orders = append(p.orders, o)
		dir := "asc"
		if o.GetDirection() == pb.StructuredQuery_DESCENDING {
			dir = "desc"
		}
		p.q.OrderBy = append(p.q.OrderBy, fbOrder{Field: f, Direction: dir})
	}
	if err := checkKeyUse(sq); err != nil {
		return p, err
	}
	if c := sq.GetStartAt(); c != nil {
		tok, err := cursor(c, p.orders, p.q, db)
		if err != nil {
			return p, err
		}
		if c.GetBefore() {
			p.q.StartAt = tok
		} else {
			p.q.StartAfter = tok
		}
	}
	p.end = sq.GetEndAt()
	if l := sq.GetLimit(); l != nil {
		p.limit = int(l.GetValue())
	}
	p.offset = int(sq.GetOffset())
	p.sel = sq.GetSelect()
	if n := sq.GetFindNearest(); n != nil {
		return p, p.nearest(sq, n)
	}
	return p, nil
}

// checkKeyUse refuses the uses of the document ID that Firestore refuses,
// in its words, which apps and the SDKs' tests match on: an order after the
// document ID, and an equality on it beside inequalities on other fields.
func checkKeyUse(sq *pb.StructuredQuery) error {
	orders := sq.GetOrderBy()
	for i, o := range orders {
		if fieldPath(o.GetField().GetFieldPath()) == nameField && i != len(orders)-1 {
			return status.Error(codes.InvalidArgument, "order by clause cannot contain more fields after the key")
		}
	}
	keyEqual, keyInequality, otherInequality := false, false, false
	var walk func(f *pb.StructuredQuery_Filter)
	walk = func(f *pb.StructuredQuery_Filter) {
		switch x := f.GetFilterType().(type) {
		case *pb.StructuredQuery_Filter_CompositeFilter:
			for _, sub := range x.CompositeFilter.GetFilters() {
				walk(sub)
			}
		case *pb.StructuredQuery_Filter_FieldFilter:
			key := fieldPath(x.FieldFilter.GetField().GetFieldPath()) == nameField
			switch x.FieldFilter.GetOp() {
			case pb.StructuredQuery_FieldFilter_EQUAL:
				keyEqual = keyEqual || key
			case pb.StructuredQuery_FieldFilter_LESS_THAN, pb.StructuredQuery_FieldFilter_LESS_THAN_OR_EQUAL,
				pb.StructuredQuery_FieldFilter_GREATER_THAN, pb.StructuredQuery_FieldFilter_GREATER_THAN_OR_EQUAL,
				pb.StructuredQuery_FieldFilter_NOT_EQUAL, pb.StructuredQuery_FieldFilter_NOT_IN:
				keyInequality = keyInequality || key
				otherInequality = otherInequality || !key
			}
		}
	}
	walk(sq.GetWhere())
	if keyEqual && otherInequality && !keyInequality {
		return status.Error(codes.InvalidArgument, "Equality on key is not allowed if there are other inequality fields and key does not appear in inequalities.")
	}
	return nil
}

func addFilter(q *fbQuery, f *pb.StructuredQuery_Filter, db string) error {
	if f.GetFilterType() == nil {
		return nil
	}
	// A top-level AND is the where list itself.
	if c := f.GetCompositeFilter(); c != nil && c.GetOp() == pb.StructuredQuery_CompositeFilter_AND {
		for _, sub := range c.GetFilters() {
			if err := addFilter(q, sub, db); err != nil {
				return err
			}
		}
		return nil
	}
	w, err := filter(f, db)
	if err != nil {
		return err
	}
	q.Where = append(q.Where, w)
	return nil
}

// filter maps a Firestore filter to a Data API one: a field filter, or an
// {"or": [...]} or {"and": [...]} of filters. The Data API enforces
// Firestore's limits on them (30 disjunctions and so on).
func filter(f *pb.StructuredQuery_Filter, db string) (any, error) {
	switch x := f.GetFilterType().(type) {
	case *pb.StructuredQuery_Filter_CompositeFilter:
		var subs []any
		for _, sub := range x.CompositeFilter.GetFilters() {
			if sub.GetFilterType() == nil {
				continue
			}
			w, err := filter(sub, db)
			if err != nil {
				return nil, err
			}
			subs = append(subs, w)
		}
		switch x.CompositeFilter.GetOp() {
		case pb.StructuredQuery_CompositeFilter_AND:
			return fbComposite{And: subs}, nil
		case pb.StructuredQuery_CompositeFilter_OR:
			return fbComposite{Or: subs}, nil
		}
		return nil, status.Errorf(codes.InvalidArgument, "composite operator %v", x.CompositeFilter.GetOp())
	case *pb.StructuredQuery_Filter_FieldFilter:
		ff := x.FieldFilter
		field := fieldPath(ff.GetField().GetFieldPath())
		op, ok := fieldOps[ff.GetOp()]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "operator %v", ff.GetOp())
		}
		if field == nameField {
			// The Data API compares document paths relative to the
			// database; references are full names.
			return fbFilter{Field: field, Op: op, Value: namePaths(ff.GetValue())}, nil
		}
		v, err := plainJSON(ff.GetValue(), db)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return fbFilter{Field: field, Op: op, Value: v, Types: filterTypes(ff.GetValue())}, nil
	case *pb.StructuredQuery_Filter_UnaryFilter:
		uf := x.UnaryFilter
		field := fieldPath(uf.GetField().GetFieldPath())
		switch uf.GetOp() {
		case pb.StructuredQuery_UnaryFilter_IS_NULL:
			return fbFilter{Field: field, Op: "==", Value: nil}, nil
		case pb.StructuredQuery_UnaryFilter_IS_NOT_NULL:
			return fbFilter{Field: field, Op: "!=", Value: nil}, nil
		case pb.StructuredQuery_UnaryFilter_IS_NAN:
			return fbFilter{Field: field, Op: "==", Value: "NaN", Types: filterTypes(nan)}, nil
		case pb.StructuredQuery_UnaryFilter_IS_NOT_NAN:
			return fbFilter{Field: field, Op: "!=", Value: "NaN", Types: filterTypes(nan)}, nil
		}
		return nil, status.Errorf(codes.InvalidArgument, "unary operator %v", uf.GetOp())
	}
	return nil, status.Errorf(codes.InvalidArgument, "filter %T", f.GetFilterType())
}

var nan = &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: math.NaN()}}

// unspellable reports whether v is a NaN or an infinity, which JSON holds as
// a string (see valueToJSON).
func unspellable(v *pb.Value) bool {
	f := v.GetDoubleValue()
	return math.IsNaN(f) || math.IsInf(f, 0)
}

// filterTypes tells the Data API which of a filter's values are NaN or an
// infinity rather than the string that spells it.
func filterTypes(v *pb.Value) map[string]string {
	types := map[string]string{}
	if unspellable(v) {
		types["value"] = "double"
	}
	for i, e := range v.GetArrayValue().GetValues() {
		if unspellable(e) {
			types["value."+strconv.Itoa(i)] = "double"
		}
	}
	return types
}

// namePaths turns a document ID filter's references into document paths.
func namePaths(v *pb.Value) any {
	if a := v.GetArrayValue(); a != nil {
		out := make([]any, 0, len(a.GetValues()))
		for _, e := range a.GetValues() {
			out = append(out, namePaths(e))
		}
		return out
	}
	if r := v.GetReferenceValue(); r != "" {
		return relPath(r)
	}
	return v.GetStringValue()
}

// cursor builds a Flyerbase cursor from Firestore cursor values, which
// follow the query's order. Without a document name, the cursor sits before
// (or after) every document with those values.
func cursor(c *pb.Cursor, orders []*pb.StructuredQuery_Order, q fbQuery, db string) (string, error) {
	var cur fbCursor
	for i, v := range c.GetValues() {
		if i >= len(orders) {
			return "", status.Error(codes.InvalidArgument, "more cursor values than orderBy fields")
		}
		if fieldPath(orders[i].GetField().GetFieldPath()) == nameField {
			cur.Path = relPath(v.GetReferenceValue())
			continue
		}
		j, err := plainJSON(v, db)
		if err != nil {
			return "", status.Error(codes.InvalidArgument, err.Error())
		}
		b, _ := json.Marshal(j)
		if unspellable(v) {
			cur.Doubles = append(cur.Doubles, len(cur.Values))
		}
		cur.Values = append(cur.Values, b)
	}
	if cur.Path == "" {
		coll := q.Collection
		if coll == "" {
			coll = q.CollectionGroup
		}
		// A path before or after every document in the collection, in
		// the order of the path tie-break.
		first, last := coll+"/", coll+"/\U0010FFFF"
		if q.AllDescendants {
			first, last = "\x01", "\U0010FFFF"
		}
		if nameDesc(orders) {
			first, last = last, first
		}
		if c.GetBefore() {
			cur.Path = first
		} else {
			cur.Path = last
		}
	}
	return cur.encode(), nil
}

// run executes a plan, calling fn for each result in order. A transaction t
// remembers each page that it reads as a query of its own, with the position in
// the log that it was read at.
func (s *server) run(ctx context.Context, db string, p plan, t *txn, fn func(*pb.Document) error) error {
	sent, skipped := 0, 0
	q := p.q
	q.Whole = &fbWhole{Limit: p.limit, Offset: p.offset}
	for {
		want := 1000
		if p.limit > 0 && p.limit+p.offset-sent-skipped < want {
			want = p.limit + p.offset - sent - skipped
		}
		q.Limit = want
		res, err := s.fb.query(ctx, q)
		if err != nil {
			return err
		}
		if len(res.OmittedRules) > 0 && q.StartAfter == "" {
			// Firestore has no place for this in an answer.
			slog.WarnContext(ctx, "firestore: a query leaves out what these list rules allow, since they can't be turned into a filter",
				"collection", q.Collection, "rules", res.OmittedRules)
			_ = grpc.SetTrailer(ctx, metadata.Pairs("flyerbase-omitted-rules", strings.Join(res.OmittedRules, ","))) // no trailer over REST
		}
		if err := t.queried(q, res.ReadAt, res.Positions, res.NextCursor); err != nil {
			return err
		}
		for _, d := range res.Documents {
			doc := s.toDoc(db, d)
			if p.end != nil && pastEnd(doc, p.end, p.orders, p.q) {
				return nil
			}
			if t != nil && !p.sums {
				if err := t.saw(d.Path, d.Version); err != nil {
					return err
				}
			}
			if skipped < p.offset {
				skipped++
				continue
			}
			if p.distance != "" {
				doc.Fields[p.distance] = distanceValue(d.Distance)
			}
			if p.sel != nil {
				doc = project(doc, &pb.DocumentMask{FieldPaths: fieldPaths(p.sel)})
			}
			if err := fn(doc); err != nil {
				return err
			}
			sent++
			if p.limit > 0 && sent >= p.limit {
				return nil
			}
		}
		if res.NextCursor == "" || len(res.Documents) < want {
			return nil
		}
		q.StartAt, q.StartAfter = "", res.NextCursor
	}
}

func fieldPaths(sel *pb.StructuredQuery_Projection) []string {
	var out []string
	for _, f := range sel.GetFields() {
		if p := fieldPath(f.GetFieldPath()); p != nameField {
			out = append(out, p)
		}
	}
	return out
}

// pastEnd reports whether doc comes after an end cursor of q.
func pastEnd(doc *pb.Document, end *pb.Cursor, orders []*pb.StructuredQuery_Order, q fbQuery) bool {
	c := 0
	for i, v := range end.GetValues() {
		o := orders[i]
		f := fieldPath(o.GetField().GetFieldPath())
		if f == nameField {
			c = q.comparePaths(relPath(doc.GetName()), relPath(v.GetReferenceValue()))
		} else {
			dv, _ := lookup(doc.GetFields(), fieldSegs(f))
			c = compareValues(dv, v)
		}
		if o.GetDirection() == pb.StructuredQuery_DESCENDING {
			c = -c
		}
		if c != 0 {
			break
		}
	}
	if end.GetBefore() {
		return c >= 0
	}
	return c > 0
}

// typeOrder is Firestore's order of value types.
func typeOrder(v *pb.Value) int {
	switch v.GetValueType().(type) {
	case nil, *pb.Value_NullValue:
		return 0
	case *pb.Value_BooleanValue:
		return 1
	case *pb.Value_IntegerValue, *pb.Value_DoubleValue:
		return 2
	case *pb.Value_TimestampValue:
		return 3
	case *pb.Value_StringValue:
		return 4
	case *pb.Value_BytesValue:
		return 5
	case *pb.Value_ReferenceValue:
		return 6
	case *pb.Value_GeoPointValue:
		return 7
	case *pb.Value_ArrayValue:
		return 8
	}
	return 9
}

func compareValues(a, b *pb.Value) int {
	if c := cmp.Compare(typeOrder(a), typeOrder(b)); c != 0 {
		return c
	}
	switch x := a.GetValueType().(type) {
	case *pb.Value_BooleanValue:
		return cmp.Compare(btoi(x.BooleanValue), btoi(b.GetBooleanValue()))
	case *pb.Value_IntegerValue, *pb.Value_DoubleValue:
		c, _ := event.CompareNumbers(number(a), number(b))
		return c
	case *pb.Value_TimestampValue:
		return x.TimestampValue.AsTime().Compare(b.GetTimestampValue().AsTime())
	case *pb.Value_StringValue:
		return strings.Compare(x.StringValue, b.GetStringValue())
	case *pb.Value_BytesValue:
		return bytes.Compare(x.BytesValue, b.GetBytesValue())
	case *pb.Value_ReferenceValue:
		return strings.Compare(x.ReferenceValue, b.GetReferenceValue())
	case *pb.Value_GeoPointValue:
		if c := cmp.Compare(x.GeoPointValue.GetLatitude(), b.GetGeoPointValue().GetLatitude()); c != 0 {
			return c
		}
		return cmp.Compare(x.GeoPointValue.GetLongitude(), b.GetGeoPointValue().GetLongitude())
	case *pb.Value_ArrayValue:
		av, bv := x.ArrayValue.GetValues(), b.GetArrayValue().GetValues()
		for i := 0; i < len(av) && i < len(bv); i++ {
			if c := compareValues(av[i], bv[i]); c != 0 {
				return c
			}
		}
		return cmp.Compare(len(av), len(bv))
	case *pb.Value_MapValue:
		ab, _ := json.Marshal(x.MapValue)
		bb, _ := json.Marshal(b.GetMapValue())
		return bytes.Compare(ab, bb)
	}
	return 0
}

// number is a number's value, an int64 or a float64.
func number(v *pb.Value) any {
	if x, ok := v.GetValueType().(*pb.Value_IntegerValue); ok {
		return x.IntegerValue
	}
	return v.GetDoubleValue()
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *server) RunQuery(r *pb.RunQueryRequest, st pb.Firestore_RunQueryServer) error {
	if err := s.check(r.GetParent(), r.GetParent()); err != nil {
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
	p, err := buildQuery(r.GetParent(), r.GetStructuredQuery())
	if err != nil {
		return err
	}
	db := dbName(r.GetParent())
	sent := false
	var readTime *timestamppb.Timestamp
	err = s.run(ctx, db, p, t, func(d *pb.Document) error {
		readTime = readNow(d.UpdateTime)
		res := &pb.RunQueryResponse{Document: d, ReadTime: readTime}
		if !sent {
			res.Transaction = newTxn
		}
		sent = true
		return st.Send(res)
	})
	if err == nil {
		// Saved before the stream ends, so a commit after it sees them.
		err = s.keep(ctx, t)
	}
	if err != nil {
		return inTxn(t, err)
	}
	if readTime == nil {
		readTime = readNow()
	}
	// The last message marks the end and carries the read time.
	res := &pb.RunQueryResponse{ReadTime: readTime, ContinuationSelector: &pb.RunQueryResponse_Done{Done: true}}
	if !sent {
		res.Transaction = newTxn
	}
	return st.Send(res)
}

// RunAggregationQuery serves count, sum and avg. The Data API computes them
// in the database (POST /v1/aggregate); a query it cannot express there
// (an end cursor or an offset) is aggregated here by reading every
// matching document.
func (s *server) RunAggregationQuery(r *pb.RunAggregationQueryRequest, st pb.Firestore_RunAggregationQueryServer) error {
	if err := s.check(r.GetParent(), r.GetParent()); err != nil {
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
	res, err := s.aggregate(ctx, r, t)
	if err == nil {
		err = s.keep(ctx, t)
	}
	if err != nil {
		return inTxn(t, err)
	}
	res.Transaction = newTxn
	return st.Send(res)
}

func (s *server) aggregate(ctx context.Context, r *pb.RunAggregationQueryRequest, t *txn) (*pb.RunAggregationQueryResponse, error) {
	aq := r.GetStructuredAggregationQuery()
	p, err := buildQuery(r.GetParent(), aq.GetStructuredQuery())
	if err != nil {
		return nil, err
	}
	if n := len(aq.GetAggregations()); n > query.MaxAggregations {
		return nil, status.Errorf(codes.InvalidArgument, "the maximum number of aggregations allowed in an aggregation query is %d. Received: %d", query.MaxAggregations, n)
	}
	if p.end == nil && p.offset == 0 {
		return s.aggregateInDB(ctx, p, aq.GetAggregations(), t)
	}
	db := dbName(r.GetParent())
	p.sums = true
	type acc struct {
		n       int64
		sum     float64
		allInt  bool
		isum    int64
		counted int64
		upTo    int64
		agg     *pb.StructuredAggregationQuery_Aggregation
	}
	accs := make([]*acc, len(aq.GetAggregations()))
	for i, a := range aq.GetAggregations() {
		accs[i] = &acc{allInt: true, agg: a}
		if c := a.GetCount(); c != nil && c.GetUpTo() != nil {
			accs[i].upTo = c.GetUpTo().GetValue()
		}
	}
	err = s.run(ctx, db, p, t, func(d *pb.Document) error {
		for _, a := range accs {
			switch {
			case a.agg.GetCount() != nil:
				if a.upTo == 0 || a.n < a.upTo {
					a.n++
				}
			case a.agg.GetSum() != nil || a.agg.GetAvg() != nil:
				f := a.agg.GetSum().GetField()
				if f == nil {
					f = a.agg.GetAvg().GetField()
				}
				v, ok := lookup(d.GetFields(), fieldSegs(f.GetFieldPath()))
				if !ok {
					continue
				}
				switch x := v.GetValueType().(type) {
				case *pb.Value_IntegerValue:
					if s := event.AddWhole(a.isum, x.IntegerValue); s-x.IntegerValue == a.isum {
						a.isum = s
					} else {
						a.allInt = false // the sum is no int64: a double, as in Firestore
					}
					a.sum += float64(x.IntegerValue)
					a.counted++
				case *pb.Value_DoubleValue:
					a.allInt = false
					a.sum += x.DoubleValue
					a.counted++
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	fields := map[string]*pb.Value{}
	for _, a := range accs {
		var v *pb.Value
		switch {
		case a.agg.GetCount() != nil:
			v = &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: a.n}}
		case a.agg.GetSum() != nil:
			if a.allInt {
				v = &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: a.isum}}
			} else {
				v = &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: a.sum}}
			}
		default:
			if a.counted == 0 {
				v = &pb.Value{ValueType: &pb.Value_NullValue{}}
			} else {
				v = &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: a.sum / float64(a.counted)}}
			}
		}
		fields[a.agg.GetAlias()] = v
	}
	return &pb.RunAggregationQueryResponse{
		Result:   &pb.AggregationResult{AggregateFields: fields},
		ReadTime: readNow(),
	}, nil
}

// aggregateInDB runs aggregations through the Data API.
func (s *server) aggregateInDB(ctx context.Context, p plan, aggs []*pb.StructuredAggregationQuery_Aggregation, t *txn) (*pb.RunAggregationQueryResponse, error) {
	q := p.q
	q.Limit = p.limit
	ops := make([]fbAggregation, len(aggs))
	for i, a := range aggs {
		ops[i].Alias = a.GetAlias()
		switch {
		case a.GetCount() != nil:
			ops[i].Op = "count"
			ops[i].UpTo = a.GetCount().GetUpTo().GetValue()
		case a.GetSum() != nil:
			ops[i].Op = "sum"
			ops[i].Field = fieldPath(a.GetSum().GetField().GetFieldPath())
		case a.GetAvg() != nil:
			ops[i].Op = "avg"
			ops[i].Field = fieldPath(a.GetAvg().GetField().GetFieldPath())
		default:
			return nil, status.Error(codes.InvalidArgument, "an aggregation needs count, sum or avg")
		}
	}
	res, err := s.fb.aggregate(ctx, q, ops)
	if err != nil {
		return nil, err
	}
	if err := t.queried(q, res.ReadAt, res.Positions, ""); err != nil {
		return nil, err
	}
	fields := map[string]*pb.Value{}
	for _, a := range ops {
		fields[a.Alias] = aggValue(a.Op, res.Result[a.Alias])
	}
	return &pb.RunAggregationQueryResponse{
		Result:   &pb.AggregationResult{AggregateFields: fields},
		ReadTime: readNow(),
	}, nil
}

// aggValue is an aggregation result as Firestore types it: count is an
// integer, sum an integer when it is a whole number that fits (the Data API
// sums exactly, and JSON doesn't say whether the summed values were
// doubles), avg a double, and an avg over no documents is null.
func aggValue(op string, v any) *pb.Value {
	if f, ok := query.ParseDouble(v); ok {
		return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
	}
	n, ok := v.(json.Number)
	if !ok {
		return &pb.Value{ValueType: &pb.Value_NullValue{}}
	}
	if op != "avg" {
		if i, err := n.Int64(); err == nil {
			return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: i}}
		}
	}
	f, _ := n.Float64()
	return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
}

// nameDesc reports whether the query orders by document ID descending,
// which reverses the path tie-break.
func nameDesc(orders []*pb.StructuredQuery_Order) bool {
	n := len(orders)
	return n > 0 && fieldPath(orders[n-1].GetField().GetFieldPath()) == nameField &&
		orders[n-1].GetDirection() == pb.StructuredQuery_DESCENDING
}
