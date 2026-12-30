package firestoreapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const tooLargeMessage = "Request payload size exceeds the limit: 18874368 bytes."

// The largest commits: as many writes and as many bytes as a request may have,
// first new documents, then changes, whose events carry both versions. Reading
// back right after waits for the projection.
func TestLargestCommit(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	const writes, size = 500, 36_000
	for n, letter := range []string{"a", "b"} {
		text := strings.Repeat(letter, size)
		b := c.Batch() //nolint:staticcheck // the commit has to be one request
		for i := range writes {
			b.Set(c.Doc(fmt.Sprintf("cities/c%d", i)), map[string]any{"n": n, "text": text})
		}
		began := time.Now()
		if _, err := b.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		committed := time.Since(began)
		for _, i := range []int{0, writes - 1} {
			d, err := c.Doc(fmt.Sprintf("cities/c%d", i)).Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := d.DataAt("text"); got != text {
				t.Errorf("c%d doesn't have the text of commit %d", i, n)
			}
		}
		t.Logf("%d writes, %d MiB: committed in %s, readable after %s", writes, writes*size>>20, committed, time.Since(began))
	}
}

// One write more than a commit may have is refused, and nothing is saved.
func TestTooManyWrites(t *testing.T) {
	s := start(t)
	c := client(t, s)
	b := c.Batch() //nolint:staticcheck // the commit has to be one request
	for i := range 501 {
		b.Set(c.Doc(fmt.Sprintf("cities/c%d", i)), map[string]any{"n": i})
	}
	_, err := b.Commit(t.Context())
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "500") {
		t.Errorf("501 writes: %v", err)
	}
	if ds, err := c.Collection("cities").Documents(t.Context()).GetAll(); err != nil || len(ds) != 0 {
		t.Errorf("%d documents, %v", len(ds), err)
	}
}

// Every transport refuses a request above the limit the way Firestore does,
// and saves nothing of it.
func TestRequestTooLarge(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	text := strings.Repeat("x", 1_000_000)
	writes := func(n int) []any {
		var ws []any
		for i := range n {
			ws = append(ws, map[string]any{"update": map[string]any{"name": fmt.Sprintf("%s/cities/c%d", root, i),
				"fields": map[string]any{"text": map[string]any{"stringValue": text}}}})
		}
		return ws
	}

	b := c.Batch() //nolint:staticcheck // the commit has to be one request
	for i := range 19 {
		b.Set(c.Doc(fmt.Sprintf("cities/c%d", i)), map[string]any{"text": text})
	}
	if _, err := b.Commit(ctx); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tooLargeMessage) {
		t.Errorf("gRPC: %v", err)
	}

	st, err := grpcClient(t, s).Write(metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer owner"))
	if err != nil {
		t.Fatal(err)
	}
	db := "projects/" + testProject + "/databases/(default)"
	if err := st.Send(&pb.WriteRequest{Database: db}); err != nil {
		t.Fatal(err)
	}
	first, err := st.Recv()
	if err != nil {
		t.Fatal(err)
	}
	large := &pb.WriteRequest{StreamToken: first.StreamToken}
	for i := range 19 {
		large.Writes = append(large.Writes, &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: fmt.Sprintf("%s/cities/c%d", root, i),
			Fields: map[string]*pb.Value{"text": {ValueType: &pb.Value_StringValue{StringValue: text}}}}}})
	}
	_ = st.Send(large)
	if _, err := st.Recv(); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), tooLargeMessage) {
		t.Errorf("gRPC, a stream: %v", err)
	}

	send := func(contentType, target, body string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.http.URL+target, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer owner")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out)
	}
	body, _ := json.Marshal(map[string]any{"writes": writes(19)})
	if code, out := send("application/json", "/v1/"+db+"/documents:commit", string(body)); code != http.StatusBadRequest ||
		!strings.Contains(out, tooLargeMessage) || !strings.Contains(out, "INVALID_ARGUMENT") {
		t.Errorf("REST: %d %s", code, out)
	}

	// WebChannel, with a form that is larger than the limit for the message in
	// it, and one that is larger than any form may be.
	for name, first := range map[string]string{
		"message": string(body),
		"form":    strings.Repeat("\"", MaxRequest+1<<20),
	} {
		channel := "/google.firestore.v1.Firestore/Write/channel?"
		form := url.Values{"count": {"1"}, "ofs": {"0"}, "req0___data__": {first}, "headers": {"Authorization:Bearer owner\r\n"}}
		code, out := send("application/x-www-form-urlencoded", channel+url.Values{"VER": {"8"}, "RID": {"1"}, "CVER": {"22"}}.Encode(), form.Encode())
		_, rest, found := strings.Cut(out, `["c","`)
		if code != http.StatusOK || !found {
			t.Errorf("WebChannel, %s: %d %.300s", name, code, out)
			continue
		}
		sid, _, _ := strings.Cut(rest, `"`)
		res, err := http.Get(s.http.URL + channel + url.Values{"VER": {"8"}, "RID": {"rpc"}, "SID": {sid}, "AID": {"0"}, "CI": {"1"}, "TYPE": {"xmlhttp"}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if !strings.Contains(string(got), tooLargeMessage) {
			t.Errorf("WebChannel, %s: %.300s", name, got)
		}
	}

	if ds, err := c.Collection("cities").Documents(ctx).GetAll(); err != nil || len(ds) != 0 {
		t.Errorf("%d documents, %v", len(ds), err)
	}
	// Just below the limit, the same requests are saved.
	body, _ = json.Marshal(map[string]any{"writes": writes(18)})
	if code, out := send("application/json", "/v1/"+db+"/documents:commit", string(body)); code != http.StatusOK {
		t.Errorf("REST below the limit: %d %.300s", code, out)
	}
}
