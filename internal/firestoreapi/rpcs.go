package firestoreapi

import (
	"context"
	"encoding/base64"
	"slices"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// UpdateDocument is a one-write commit that returns the document as written.
func (s *server) UpdateDocument(ctx context.Context, r *pb.UpdateDocumentRequest) (*pb.Document, error) {
	w := &pb.Write{
		Operation:       &pb.Write_Update{Update: r.GetDocument()},
		UpdateMask:      r.GetUpdateMask(),
		CurrentDocument: r.GetCurrentDocument(),
	}
	name := r.GetDocument().GetName()
	if _, _, err := s.apply(ctx, dbName(name), []*pb.Write{w}, nil); err != nil {
		return nil, err
	}
	return s.GetDocument(ctx, &pb.GetDocumentRequest{Name: name, Mask: r.GetMask()})
}

// DeleteDocument is a one-write commit.
func (s *server) DeleteDocument(ctx context.Context, r *pb.DeleteDocumentRequest) (*emptypb.Empty, error) {
	w := &pb.Write{Operation: &pb.Write_Delete{Delete: r.GetName()}, CurrentDocument: r.GetCurrentDocument()}
	if _, _, err := s.apply(ctx, dbName(r.GetName()), []*pb.Write{w}, nil); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// BatchWrite applies writes one by one, not atomically, and reports each
// write's status: what BulkWriter and recursiveDelete use.
func (s *server) BatchWrite(ctx context.Context, r *pb.BatchWriteRequest) (*pb.BatchWriteResponse, error) {
	res := &pb.BatchWriteResponse{}
	for _, w := range r.GetWrites() {
		results, _, err := s.apply(ctx, r.GetDatabase(), []*pb.Write{w}, nil)
		st := grpcstatus.Convert(err)
		res.Status = append(res.Status, &status.Status{Code: int32(st.Code()), Message: st.Message()})
		wr := &pb.WriteResult{}
		if err == nil && len(results) == 1 {
			wr = results[0]
		}
		res.WriteResults = append(res.WriteResults, wr)
	}
	return res, nil
}

const (
	defaultPageSize = 300
	maxPageSize     = 1000
)

// ListDocuments lists a collection's documents in name order, a page at a
// time. Only documents that exist are listed: Flyerbase has no "missing"
// documents (ones with subcollections but no fields), so show_missing
// changes nothing.
func (s *server) ListDocuments(ctx context.Context, r *pb.ListDocumentsRequest) (*pb.ListDocumentsResponse, error) {
	if err := s.check(r.GetParent(), r.GetParent()); err != nil {
		return nil, err
	}
	if err := unsupported(r); err != nil {
		return nil, err
	}
	if r.GetCollectionId() == "" {
		return nil, grpcstatus.Error(codes.InvalidArgument, "collection_id is required")
	}
	size := int(r.GetPageSize())
	if size <= 0 {
		size = defaultPageSize
	}
	size = min(size, maxPageSize)
	db := dbName(r.GetParent())
	sq := &pb.StructuredQuery{
		From:    []*pb.StructuredQuery_CollectionSelector{{CollectionId: r.GetCollectionId()}},
		OrderBy: []*pb.StructuredQuery_Order{{Field: &pb.StructuredQuery_FieldReference{FieldPath: nameField}, Direction: pb.StructuredQuery_ASCENDING}},
		Limit:   wrapperspb.Int32(int32(size + 1)),
	}
	if tok := r.GetPageToken(); tok != "" {
		last, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil {
			return nil, grpcstatus.Error(codes.InvalidArgument, "bad page_token")
		}
		sq.StartAt = &pb.Cursor{Values: []*pb.Value{{ValueType: &pb.Value_ReferenceValue{ReferenceValue: string(last)}}}}
	}
	p, err := buildQuery(r.GetParent(), sq)
	if err != nil {
		return nil, err
	}
	t, err := s.txn(ctx, r.GetTransaction())
	if err != nil {
		return nil, err
	}
	res := &pb.ListDocumentsResponse{}
	if _, err := s.run(ctx, db, p, t, func(d *pb.Document) error {
		res.Documents = append(res.Documents, project(d, r.GetMask()))
		return nil
	}); err != nil {
		return nil, inTxn(t, err)
	}
	if err := s.keep(ctx, t); err != nil {
		return nil, err
	}
	if len(res.Documents) > size {
		res.Documents = res.Documents[:size]
		res.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(res.Documents[size-1].GetName()))
	}
	return res, nil
}

// ListCollectionIds lists the collections under a document, or at the top
// level, through the Data API's GET /v1/collections, which only
// privileged callers (the Admin SDKs) may use, as on Firestore. Pages are
// cut here: the token is the last id of the page before.
func (s *server) ListCollectionIds(ctx context.Context, r *pb.ListCollectionIdsRequest) (*pb.ListCollectionIdsResponse, error) { //nolint:revive // the gRPC method name
	if err := s.check(r.GetParent(), r.GetParent()); err != nil {
		return nil, err
	}
	if err := unsupported(r); err != nil {
		return nil, err
	}
	ids, err := s.fb.collections(ctx, relPath(r.GetParent()))
	if err != nil {
		return nil, err
	}
	if tok := r.GetPageToken(); tok != "" {
		last, err := base64.RawURLEncoding.DecodeString(tok)
		if err != nil {
			return nil, grpcstatus.Error(codes.InvalidArgument, "bad page_token")
		}
		i, _ := slices.BinarySearch(ids, string(last))
		for i < len(ids) && ids[i] <= string(last) {
			i++
		}
		ids = ids[i:]
	}
	res := &pb.ListCollectionIdsResponse{}
	if size := int(r.GetPageSize()); size > 0 && len(ids) > size {
		ids = ids[:size]
		res.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(ids[size-1]))
	}
	res.CollectionIds = ids
	return res, nil
}
