package firestoreapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

var (
	unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}
	marshal   = protojson.MarshalOptions{}
)

// restHandler serves the REST mapping of the Firestore API: the unary calls
// of firebase/firestore/lite and of the browser SDK, and the browser SDK's
// streams over WebChannel (see webchannel.go).
func restHandler(s *server, self string, peers Peers) http.Handler {
	wc := newWebChannel(s, self, peers)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// WebChannel sends credentials, so the origin is echoed, not "*".
		origin := r.Header.Get("Origin")
		if origin == "" {
			origin = "*"
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
		allow := r.Header.Get("Access-Control-Request-Headers")
		if allow == "" {
			allow = "authorization, content-type, x-firebase-appcheck"
		}
		h.Set("Access-Control-Allow-Headers", allow)
		h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		h.Set("Access-Control-Expose-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx := metadata.NewIncomingContext(r.Context(), callerMD(r, ""))
		if strings.HasPrefix(r.URL.Path, "/google.firestore.v1.Firestore/") {
			wc.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		resource, method, _ := strings.Cut(path, ":")
		if r.Method == http.MethodGet && method == "" {
			req := &pb.GetDocumentRequest{Name: resource}
			if m := r.URL.Query()["mask.fieldPaths"]; len(m) > 0 {
				req.Mask = &pb.DocumentMask{FieldPaths: m}
			}
			d, err := s.GetDocument(ctx, req)
			write(w, d, err)
			return
		}
		body, err := readBody(w, r, MaxRequest)
		if err != nil {
			write(w, nil, err)
			return
		}
		decode := func(m proto.Message) bool {
			if len(body) == 0 {
				return true
			}
			if err := fromJSON(body, m); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return false
			}
			return true
		}
		db := strings.TrimSuffix(resource, "/documents")
		switch method {
		case "commit":
			req := &pb.CommitRequest{}
			if decode(req) {
				req.Database = db
				res, err := s.Commit(ctx, req)
				write(w, res, err)
			}
		case "beginTransaction":
			req := &pb.BeginTransactionRequest{}
			if decode(req) {
				req.Database = db
				res, err := s.BeginTransaction(ctx, req)
				write(w, res, err)
			}
		case "rollback":
			req := &pb.RollbackRequest{}
			if decode(req) {
				req.Database = db
				res, err := s.Rollback(ctx, req)
				write(w, res, err)
			}
		case "batchGet":
			req := &pb.BatchGetDocumentsRequest{}
			if decode(req) {
				req.Database = db
				st := &collect[pb.BatchGetDocumentsResponse]{ctx: ctx}
				err := s.BatchGetDocuments(req, st)
				writeAll(w, st.out, err)
			}
		case "runQuery":
			req := &pb.RunQueryRequest{}
			if decode(req) {
				req.Parent = resource
				st := &collect[pb.RunQueryResponse]{ctx: ctx}
				err := s.RunQuery(req, st)
				writeAll(w, st.out, err)
			}
		case "runAggregationQuery":
			req := &pb.RunAggregationQueryRequest{}
			if decode(req) {
				req.Parent = resource
				st := &collect[pb.RunAggregationQueryResponse]{ctx: ctx}
				err := s.RunAggregationQuery(req, st)
				writeAll(w, st.out, err)
			}
		default:
			http.Error(w, "not supported: "+r.Method+" "+r.URL.Path, http.StatusNotImplemented)
		}
	})
}

// forwarded are the caller's headers that go on to the Data API and
// realtime gateway: the ID token and the App Check token.
var forwarded = []string{"authorization", appCheckHeader}

// callerMD collects the forwarded headers from a request: its headers,
// then WebChannel's $httpHeaders query parameter (the SDK can't set
// headers there), then form, a WebChannel form's encoded headers.
func callerMD(r *http.Request, form string) metadata.MD {
	md := metadata.MD{}
	for _, name := range forwarded {
		v := r.Header.Get(name)
		if v == "" {
			v = headerFrom(r.URL.Query().Get("$httpHeaders"), name)
		}
		if v == "" {
			v = headerFrom(form, name)
		}
		if v != "" {
			md.Set(name, v)
		}
	}
	return md
}

// restStatus is the HTTP status and body for a gRPC error, as Google APIs map them.
func restStatus(err error) (int, []byte) {
	st := status.Convert(err)
	codes := []int{200, 499, 500, 400, 504, 404, 409, 403, 429, 400, 409, 400, 501, 500, 503, 500, 401}
	code := 500
	if int(st.Code()) < len(codes) {
		code = codes[st.Code()]
	}
	body := fmt.Sprintf(`{"error":{"code":%d,"message":%s,"status":%q}}`, code, jsonString(st.Message()), upperSnake(st.Code().String()))
	return code, []byte(body)
}

func write(w http.ResponseWriter, m proto.Message, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code, b := restStatus(err)
		w.WriteHeader(code)
		_, _ = w.Write(b)
		return
	}
	b, _ := marshal.Marshal(m)
	_, _ = w.Write(b)
}

func writeAll[T any, P interface {
	*T
	proto.Message
}](w http.ResponseWriter, out []P, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code, b := restStatus(err)
		w.WriteHeader(code)
		_, _ = w.Write(b)
		return
	}
	_, _ = io.WriteString(w, "[")
	for i, m := range out {
		if i > 0 {
			_, _ = io.WriteString(w, ",")
		}
		b, _ := marshal.Marshal(m)
		_, _ = w.Write(b)
	}
	_, _ = io.WriteString(w, "]")
}

// collect is a server stream that keeps what the handler sends.
type collect[T any] struct {
	grpc.ServerStream
	ctx context.Context
	out []*T
}

func (c *collect[T]) Send(m *T) error             { c.out = append(c.out, m); return nil }
func (c *collect[T]) Context() context.Context    { return c.ctx }
func (c *collect[T]) SetHeader(metadata.MD) error { return nil }
func (c *collect[T]) SendHeader(metadata.MD) error {
	return nil
}
func (c *collect[T]) SetTrailer(metadata.MD) {}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func upperSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}
