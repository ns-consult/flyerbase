package firestoreapi

import (
	"context"
	"errors"
	"io"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// MaxRequest is the size of the largest request, as in Firestore:
// https://firebase.google.com/docs/firestore/quotas. It is the size of the
// protobuf message over gRPC, and of the JSON over REST and WebChannel.
const MaxRequest = 18 << 20

// maxReceived is what gRPC reads of a request at all. It answers a larger one
// by itself, with RESOURCE_EXHAUSTED, on which the SDKs send it again. So up to
// here a request is read only to be refused with Firestore's answer.
const maxReceived = 64 << 20

var errTooLarge = status.Errorf(codes.InvalidArgument, "Request payload size exceeds the limit: %d bytes.", MaxRequest)

func checkSize(req any) error {
	if m, ok := req.(proto.Message); ok && proto.Size(m) > MaxRequest {
		return errTooLarge
	}
	return nil
}

// ServerOptions are what a gRPC server for the endpoint needs.
func ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxReceived),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			if err := checkSize(req); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}),
		grpc.ChainStreamInterceptor(func(srv any, st grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
			return next(srv, limitedStream{st})
		}),
	}
}

type limitedStream struct{ grpc.ServerStream }

func (s limitedStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	return checkSize(m)
}

// readBody reads a request's body of at most limit bytes.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		return nil, errTooLarge
	}
	return b, err
}
