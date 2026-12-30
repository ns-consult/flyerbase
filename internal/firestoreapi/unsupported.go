package firestoreapi

import (
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	errPastRead = status.Error(codes.Unimplemented, "reading at a past time (readTime) is not supported: reads return the current data")
	errExplain  = status.Error(codes.Unimplemented, "explaining a query is not supported")
)

// unsupported refuses a request for something this service doesn't do and
// that would otherwise get another answer: today's documents for a read at a
// past time, and the documents of a query that was only to be explained.
func unsupported(r any) error {
	if x, ok := r.(interface{ GetReadTime() *timestamppb.Timestamp }); ok && x.GetReadTime() != nil {
		return errPastRead
	}
	if x, ok := r.(interface{ GetExplainOptions() *pb.ExplainOptions }); ok && x.GetExplainOptions() != nil {
		return errExplain
	}
	return nil
}
