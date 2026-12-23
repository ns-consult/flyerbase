package firestoreapi

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/ns-consult/flyerbase/internal/authn"
)

// firebaseTokens signs Firebase ID tokens with a local key, served as the
// JWKS the verifier fetches.
type firebaseTokens struct {
	key  *rsa.PrivateKey
	jwks *httptest.Server
}

const testProject = "demo-acme"

func newFirebaseTokens(t *testing.T) firebaseTokens {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwk := map[string]string{
		"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{jwk}})
	}))
	t.Cleanup(srv.Close)
	return firebaseTokens{key: k, jwks: srv}
}

func (f firebaseTokens) sign(t *testing.T, uid string) string {
	t.Helper()
	now := time.Now()
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	p, _ := json.Marshal(map[string]any{
		"iss": "https://securetoken.google.com/" + testProject, "aud": testProject,
		"sub": uid, "user_id": uid, "auth_time": now.Add(-time.Hour).Unix(),
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
		"firebase": map[string]any{"sign_in_provider": "password", "identities": map[string]any{}},
	})
	in := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(p)
	d := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, d[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type fakeAppCheck map[string]string

func (f fakeAppCheck) VerifyApp(_ context.Context, tok string) (string, error) {
	if app, ok := f[tok]; ok {
		return app, nil
	}
	return "", authn.ErrInvalid
}

func grpcClient(t *testing.T, s stack) pb.FirestoreClient {
	t.Helper()
	conn, err := grpc.NewClient(s.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewFirestoreClient(conn)
}

const root = "projects/" + testProject + "/databases/(default)/documents"

// Real Firebase ID tokens and App Check tokens pass through the service to
// the Data API and realtime gateway, which verify them (#323), over gRPC
// and REST. Without -emulator, "Bearer owner" is just a bad token.
func TestFirebaseTokens(t *testing.T) {
	fb := newFirebaseTokens(t)
	s := startWith(t, options{
		verifier:        &authn.FirebaseVerifier{Project: testProject, JWKSURL: fb.jwks.URL},
		appCheck:        fakeAppCheck{"app-ok": "1:123:web:abc"},
		requireAppCheck: true,
	})
	c := grpcClient(t, s)
	tok := fb.sign(t, "alice")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	with := func(pairs ...string) context.Context {
		return metadata.NewOutgoingContext(ctx, metadata.Pairs(pairs...))
	}
	doc := &pb.Document{Name: root + "/notes/fb", Fields: map[string]*pb.Value{"n": {ValueType: &pb.Value_IntegerValue{IntegerValue: 1}}}}
	commit := func(ctx context.Context) error {
		_, err := c.Commit(ctx, &pb.CommitRequest{Database: "projects/" + testProject + "/databases/(default)", Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: doc}}}})
		return err
	}
	if err := commit(with("authorization", "Bearer "+tok, "x-firebase-appcheck", "app-ok")); err != nil {
		t.Fatalf("signed token with App Check: %v", err)
	}
	for _, c := range []struct {
		name  string
		pairs []string
		want  codes.Code
	}{
		{"no App Check token", []string{"authorization", "Bearer " + tok}, codes.Unauthenticated},
		{"bad App Check token", []string{"authorization", "Bearer " + tok, "x-firebase-appcheck", "forged"}, codes.Unauthenticated},
		{"owner without -emulator", []string{"authorization", "Bearer owner", "x-firebase-appcheck", "app-ok"}, codes.Unauthenticated},
	} {
		if err := commit(with(c.pairs...)); status.Code(err) != c.want {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}

	// REST carries both headers too.
	req, _ := http.NewRequest(http.MethodGet, s.http.URL+"/v1/"+root+"/notes/fb", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Firebase-AppCheck", "app-ok")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Errorf("REST get with both tokens: %d", res.StatusCode)
	}
	req.Header.Del("X-Firebase-AppCheck")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 401 {
		t.Errorf("REST get without App Check: %d, want 401", res.StatusCode)
	}
	// So does a listener, through the realtime gateway.
	lc, err := c.Listen(with("authorization", "Bearer "+tok, "x-firebase-appcheck", "app-ok"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lc.Send(&pb.ListenRequest{Database: "projects/" + testProject + "/databases/(default)", TargetChange: &pb.ListenRequest_AddTarget{AddTarget: &pb.Target{
		TargetId: 1, TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{Documents: []string{root + "/notes/fb"}}},
	}}}); err != nil {
		t.Fatal(err)
	}
	for {
		r, err := lc.Recv()
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		if r.GetDocumentChange() != nil {
			break
		}
	}
}

func TestMoreRPCs(t *testing.T) {
	s := start(t)
	c := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	db := "projects/" + testProject + "/databases/(default)"
	intVal := func(n int64) *pb.Value { return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: n}} }

	// BatchWrite: each write on its own, with its own status.
	var writes []*pb.Write
	for i := range 5 {
		writes = append(writes, &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
			Name: fmt.Sprintf("%s/cities/c%d", root, i), Fields: map[string]*pb.Value{"n": intVal(int64(i))},
		}}})
	}
	writes = append(writes, &pb.Write{
		Operation:       &pb.Write_Update{Update: &pb.Document{Name: root + "/cities/c0", Fields: map[string]*pb.Value{"n": intVal(9)}}},
		CurrentDocument: &pb.Precondition{ConditionType: &pb.Precondition_Exists{Exists: false}},
	})
	bw, err := c.BatchWrite(ctx, &pb.BatchWriteRequest{Database: db, Writes: writes})
	if err != nil {
		t.Fatal(err)
	}
	if len(bw.GetStatus()) != 6 || len(bw.GetWriteResults()) != 6 {
		t.Fatalf("BatchWrite: %v", bw)
	}
	for i, st := range bw.GetStatus() {
		want := codes.OK
		if i == 5 {
			want = codes.AlreadyExists
		}
		if codes.Code(st.GetCode()) != want {
			t.Errorf("write %d: %v, want %v", i, st, want)
		}
	}
	if bw.GetWriteResults()[0].GetUpdateTime() == nil {
		t.Error("BatchWrite result has no update time")
	}

	// ListDocuments pages through a collection in name order.
	var names []string
	token := ""
	for pages := 0; ; pages++ {
		res, err := c.ListDocuments(ctx, &pb.ListDocumentsRequest{Parent: root, CollectionId: "cities", PageSize: 2, PageToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range res.GetDocuments() {
			names = append(names, d.GetName()[len(root)+1:])
		}
		if token = res.GetNextPageToken(); token == "" || pages > 5 {
			break
		}
	}
	if got := strings.Join(names, ","); got != "cities/c0,cities/c1,cities/c2,cities/c3,cities/c4" {
		t.Errorf("ListDocuments: %s", got)
	}

	// UpdateDocument with a mask returns the document as written.
	d, err := c.UpdateDocument(ctx, &pb.UpdateDocumentRequest{
		Document:        &pb.Document{Name: root + "/cities/c1", Fields: map[string]*pb.Value{"m": intVal(7)}},
		UpdateMask:      &pb.DocumentMask{FieldPaths: []string{"m"}},
		CurrentDocument: &pb.Precondition{ConditionType: &pb.Precondition_Exists{Exists: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.GetFields()["n"].GetIntegerValue() != 1 || d.GetFields()["m"].GetIntegerValue() != 7 {
		t.Errorf("UpdateDocument: %v", d.GetFields())
	}
	if _, err := c.UpdateDocument(ctx, &pb.UpdateDocumentRequest{
		Document:        &pb.Document{Name: root + "/cities/none", Fields: map[string]*pb.Value{"m": intVal(7)}},
		UpdateMask:      &pb.DocumentMask{FieldPaths: []string{"m"}},
		CurrentDocument: &pb.Precondition{ConditionType: &pb.Precondition_Exists{Exists: true}},
	}); status.Code(err) != codes.NotFound {
		t.Errorf("UpdateDocument of a missing document: %v, want NotFound", err)
	}

	// DeleteDocument.
	if _, err := c.DeleteDocument(ctx, &pb.DeleteDocumentRequest{Name: root + "/cities/c2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetDocument(ctx, &pb.GetDocumentRequest{Name: root + "/cities/c2"}); status.Code(err) != codes.NotFound {
		t.Errorf("get after DeleteDocument: %v, want NotFound", err)
	}
}

// A transaction read on one replica and committed on another (#324): with
// NATSTxns both replicas see its reads, so a write that lands between the
// read and the commit aborts the commit. Without a shared store the second
// replica doesn't know the transaction.
func TestTransactionsAcrossReplicas(t *testing.T) {
	for _, shared := range []bool{true, false} {
		t.Run(fmt.Sprintf("shared=%v", shared), func(t *testing.T) {
			s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, replica2: true, natsTxns: shared})
			a, b := grpcClient(t, s), grpcClient(t, stack{grpcAddr: s.grpcAddr2})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
			db := "projects/" + testProject + "/databases/(default)"
			name := root + "/counters/c"
			set := func(n int64, txn []byte) error {
				_, err := a.Commit(ctx, &pb.CommitRequest{Database: db, Transaction: txn, Writes: []*pb.Write{{Operation: &pb.Write_Update{Update: &pb.Document{
					Name: name, Fields: map[string]*pb.Value{"n": {ValueType: &pb.Value_IntegerValue{IntegerValue: n}}},
				}}}}})
				return err
			}
			if err := set(1, nil); err != nil {
				t.Fatal(err)
			}
			bt, err := a.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db})
			if err != nil {
				t.Fatal(err)
			}
			id := bt.GetTransaction()
			_, err = b.GetDocument(ctx, &pb.GetDocumentRequest{Name: name, ConsistencySelector: &pb.GetDocumentRequest_Transaction{Transaction: id}})
			if !shared {
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("read on the other replica without a shared store: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := set(2, nil); err != nil {
				t.Fatal(err)
			}
			if err := set(3, id); status.Code(err) != codes.Aborted {
				t.Fatalf("commit after a conflicting write: %v, want Aborted", err)
			}
			// The commit ended the transaction on every replica.
			if _, err := b.GetDocument(ctx, &pb.GetDocumentRequest{Name: name, ConsistencySelector: &pb.GetDocumentRequest_Transaction{Transaction: id}}); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("read in an ended transaction: %v", err)
			}
			// Without a conflict a transaction begun on one replica commits
			// on the other.
			bt, err = b.BeginTransaction(ctx, &pb.BeginTransactionRequest{Database: db})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.GetDocument(ctx, &pb.GetDocumentRequest{Name: name, ConsistencySelector: &pb.GetDocumentRequest_Transaction{Transaction: bt.GetTransaction()}}); err != nil {
				t.Fatal(err)
			}
			if err := set(4, bt.GetTransaction()); err != nil {
				t.Fatalf("commit on the other replica: %v", err)
			}
		})
	}
}

// Aggregations run in the database through POST /v1/aggregate (#321); a
// query with an end cursor, which the Data API can't express, is
// aggregated here from the documents.
func TestAggregations(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for id, d := range map[string]map[string]any{
		"LA": {"state": "CA", "pop": int64(3800000), "area": 1302.0},
		"SF": {"state": "CA", "pop": int64(870000), "area": 121.5},
		"SD": {"state": "CA", "pop": int64(1380000)},
		"NY": {"state": "NY", "pop": int64(8300000), "area": 783.8},
	} {
		if _, err := c.Doc("cities/"+id).Set(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	cities := c.Collection("cities")
	agg := func(q firestore.Query) *firestore.AggregationQuery { return q.NewAggregationQuery() }
	ca := cities.Where("state", "==", "CA")
	s.calls.reset()
	res, err := ca.NewAggregationQuery().WithCount("n").WithSum("pop", "people").WithAvg("pop", "mean").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := countOf(t, res["n"]); got != 3 {
		t.Errorf("count %d, want 3", got)
	}
	if got := countOf(t, res["people"]); got != 6050000 {
		t.Errorf("sum %d, want 6050000", got)
	}
	if got, ok := res["mean"].(*pb.Value); !ok || got.GetDoubleValue() != 6050000.0/3 {
		t.Errorf("avg %v (%T)", res["mean"], res["mean"])
	}
	if got := strings.Join(s.calls.get(), " "); got != "POST /v1/aggregate" {
		t.Errorf("Data API calls %q, want one POST /v1/aggregate", got)
	}

	// A double sum, an avg over no documents, count upTo and a limit.
	res, err = ca.NewAggregationQuery().WithSum("area", "area").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := res["area"].(*pb.Value); !ok || got.GetDoubleValue() != 1423.5 {
		t.Errorf("double sum %v (%T)", res["area"], res["area"])
	}
	res, err = agg(cities.Where("state", "==", "TX")).WithAvg("pop", "mean").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := res["mean"].(*pb.Value); !ok || v.GetNullValue() != structpb.NullValue_NULL_VALUE || v.GetValueType() == nil {
		t.Errorf("avg over nothing %v, want null", res["mean"])
	}
	n, err := agg(cities.Limit(2)).WithCount("n").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := countOf(t, n["n"]); got != 2 {
		t.Errorf("count with limit %d, want 2", got)
	}

	// An end cursor falls back to reading the documents.
	s.calls.reset()
	n, err = agg(cities.OrderBy("pop", firestore.Asc).EndAt(int64(1380000))).WithCount("n").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := countOf(t, n["n"]); got != 2 {
		t.Errorf("count with an end cursor %d, want 2", got)
	}
	if got := strings.Join(s.calls.get(), " "); !strings.Contains(got, "POST /v1/query") {
		t.Errorf("Data API calls %q, want a query", got)
	}
}
