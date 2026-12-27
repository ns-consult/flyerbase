package firestoreapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/metadata"
)

// onCommit runs a hook once, just before a commit reaches the Data API.
type onCommit struct{ hook atomic.Pointer[func()] }

func (o *onCommit) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/v1/batch" || r.URL.Path == "/v1/transactions/commit" {
		if f := o.hook.Swap(nil); f != nil {
			(*f)()
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The web SDK's transactions carry no transaction id. For a document that one
// read and didn't write, the commit has a verify write with the precondition
// it read under. In the browser and in firebase/firestore/lite it is JSON.
func TestVerifyOverREST(t *testing.T) {
	tr := &onCommit{}
	s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, transport: tr})
	g := grpcClient(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))

	name := func(id string) string { return root + "/notes/" + id }
	set := func(id string, n int) map[string]any {
		return map[string]any{"update": map[string]any{"name": name(id), "fields": map[string]any{"n": map[string]any{"integerValue": fmt.Sprint(n)}}}}
	}
	verify := func(id string, precondition map[string]any) map[string]any {
		return map[string]any{"verify": name(id), "currentDocument": precondition}
	}
	commit := func(ws ...any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"writes": ws})
		req, _ := http.NewRequest(http.MethodPost, s.http.URL+"/v1/"+strings.TrimSuffix(root, "/documents")+"/documents:commit", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	get := func(id string) *pb.Document {
		t.Helper()
		d, err := g.GetDocument(ctx, &pb.GetDocumentRequest{Name: name(id)})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	n := func(id string) int64 { t.Helper(); return get(id).GetFields()["n"].GetIntegerValue() }
	asRead := func(id string) map[string]any {
		t.Helper()
		return map[string]any{"updateTime": get(id).GetUpdateTime().AsTime().Format(time.RFC3339Nano)}
	}
	missing := map[string]any{"exists": false}
	must := func(code int, body string) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
	}
	// The codes on which the SDK runs the transaction again.
	refused := func(code int, body string) {
		t.Helper()
		if !strings.Contains(body, `"FAILED_PRECONDITION"`) && !strings.Contains(body, `"ABORTED"`) && !strings.Contains(body, `"ALREADY_EXISTS"`) {
			t.Fatalf("%d %s, want the commit refused", code, body)
		}
	}
	must(commit(set("a", 1), set("b", 1)))

	// Reads that still hold, with and without a write beside them.
	read := asRead("a")
	must(commit(verify("a", read)))
	must(commit(verify("none", missing)))
	must(commit(set("b", 2), verify("a", read), verify("none", missing)))
	if got := n("b"); got != 2 {
		t.Fatalf("b = %d, want 2", got)
	}

	// Reads that no longer hold.
	must(commit(set("a", 2)))
	refused(commit(verify("a", read)))
	refused(commit(verify("a", missing)))
	refused(commit(set("b", 3), verify("a", read)))

	// The document changes, or appears, after the check and before the
	// writes are applied: the commit must not go through on the old read.
	read = asRead("a")
	change := func(id string, v int) {
		f := func() { must(commit(set(id, v))) }
		tr.hook.Store(&f)
	}
	change("a", 3)
	refused(commit(set("b", 4), verify("a", read)))
	if got := n("a"); got != 3 {
		t.Fatalf("a = %d, want 3: the change in between did not run", got)
	}
	change("late", 1)
	refused(commit(set("b", 5), verify("late", missing)))
	if got := n("b"); got != 2 {
		t.Fatalf("b = %d, want 2: a refused commit wrote it", got)
	}
}
