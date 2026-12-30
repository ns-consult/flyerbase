package dataapi_test

import (
	"net/http"
	"testing"

	"bytes"
	"context"
	"encoding/json"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"io"
	"net/http/httptest"
	"time"
)

// TestCheckInsideMapExtraDataAPI refuses a write whose nested map is the
// wrong kind with 403, not 400, and keeps a get() of a missing lookup closed.
func TestCheckInsideMapExtraDataAPI(t *testing.T) {
	src := `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /people/{id} { allow read, write: if true; }
    match /notes/{id} {
      allow create: if request.resource.data.meta.keys().hasOnly(['title'])
        && request.resource.data.meta.title.size() <= 4;
      allow get: if 'ann' in get(/databases/$(database)/documents/people/p1).data.members.keys();
    }
  }
}
`
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Report; r.Translated != r.Allows || r.Dropped != 0 {
		t.Fatalf("translate:\n%s", r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: subject.Scope{Project: "acme", Env: "dev", Database: "default"}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = checkInsideMapLogLoader{log: l, m: m}
	api := &dataapi.API{Log: l, Source: "//test/check-inside-map-extra", TrustPayloadHeader: true, Rules: eng, Firestore: m}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	client := &http.Client{Timeout: 15 * time.Second}
	send := func(method, path string, body any) (int, string) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/v1/documents/"+path, r)
		if err != nil {
			t.Fatal(err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Jwt-Payload", checkInsideMapPayloadHeader(t, map[string]any{"sub": "ann"}))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if st, b := send(http.MethodPost, "notes/ok", map[string]any{"meta": map[string]any{"title": "abcd"}}); st != http.StatusCreated {
		t.Fatalf("good create: %d %s", st, b)
	}
	for _, c := range []struct {
		about string
		doc   map[string]any
	}{
		{"meta is a text", map[string]any{"meta": "abcd"}},
		{"meta is a list", map[string]any{"meta": []any{"title"}}},
		{"title is a number", map[string]any{"meta": map[string]any{"title": 3}}},
		{"title is missing", map[string]any{"meta": map[string]any{}}},
		{"meta is missing", map[string]any{}},
		{"meta is null", map[string]any{"meta": nil}},
	} {
		st, b := send(http.MethodPost, "notes/"+c.about, c.doc)
		if st != http.StatusForbidden {
			t.Errorf("create with %s: got %d %s, want 403", c.about, st, b)
		}
	}
	if err := dataapi.AskFirestoreRules(ctx, rs, m, dataapi.FirestoreCase{
		UID: "ann", Documents: map[string]map[string]any{"notes/ok": {"meta": map[string]any{"title": "abcd"}}}, Get: "notes/ok",
	}, time.Now()); err {
		t.Error("get without the people document was allowed")
	}
}
