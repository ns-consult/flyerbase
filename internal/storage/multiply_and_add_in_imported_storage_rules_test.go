package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	imported "github.com/ns-consult/flyerbase/internal/rules/storage"
)

type multiplyAndAddJS struct{ jetstream.JetStream }

func (multiplyAndAddJS) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return &jetstream.PubAck{Sequence: 1}, nil
}

type multiplyAndAddWire struct{ http.Handler }

func (w multiplyAndAddWire) RoundTrip(r *http.Request) (*http.Response, error) {
	defer func() { _ = r.Body.Close() }()
	rec := httptest.NewRecorder()
	w.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type multiplyAndAddSite struct {
	t       *testing.T
	handler http.Handler
	store   *LocalStore
	report  *firestore.Report
}

func multiplyAndAddSetup(t *testing.T, body string) multiplyAndAddSite {
	t.Helper()
	f, err := firestore.Parse("rules_version = '2';\nservice firebase.storage {\n" + body + "\n}\n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	opts := firestore.DefaultOptions()
	opts.Source = "storage.rules"
	res, err := imported.TranslateFile(f, opts)
	if err != nil {
		t.Fatalf("TranslateFile: %v", err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("rules.LoadDir: %v", err)
	}
	m, err := imported.Load(dir)
	if err != nil {
		t.Fatalf("imported.Load: %v", err)
	}
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	store.BaseURL = func(context.Context) string { return "https://files.invalid" }
	client := &rules.Client{
		BaseURL: "https://rules.invalid",
		HTTP:    &http.Client{Transport: multiplyAndAddWire{rules.Handler(rules.New(rs))}},
	}
	api := &API{
		Project:  "demo",
		Env:      "dev",
		Source:   "urn:test:files",
		Blobs:    store,
		JS:       multiplyAndAddJS{},
		Rules:    client,
		Firebase: m,
		Auth:     caller.Authenticator{TrustPayloadHeader: true},
	}
	return multiplyAndAddSite{t: t, handler: api.Handler(), store: store, report: res.Report}
}

func (s multiplyAndAddSite) call(who caller.Claims, method, bucket, path, query, body, ctype string) *httptest.ResponseRecorder {
	s.t.Helper()
	escaped := (&url.URL{Path: "/v1/buckets/" + bucket + "/objects/" + path}).EscapedPath()
	r := httptest.NewRequest(method, escaped+query, strings.NewReader(body))
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if who.Sub != "" {
		raw, err := json.Marshal(who)
		if err != nil {
			s.t.Fatal(err)
		}
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(raw))
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	return rec
}

func (s multiplyAndAddSite) list(who caller.Claims, bucket, folder string) []string {
	s.t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/v1/buckets/"+bucket+"/objects?folder="+url.QueryEscape(folder), nil)
	if who.Sub != "" {
		raw, err := json.Marshal(who)
		if err != nil {
			s.t.Fatal(err)
		}
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(raw))
	}
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, r)
	var page Listing
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
		s.t.Fatalf("list %s/%s: %d %s", bucket, folder, rec.Code, rec.Body.String())
	}
	var names []string
	for _, f := range page.Files {
		names = append(names, f.Name)
	}
	return names
}

func multiplyAndAddToken(prefix string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	b.WriteString(prefix)
	for range 6 {
		b.WriteByte(letters[rand.IntN(len(letters))])
	}
	return b.String()
}

func TestMultiplyAndAddInImportedStorageRulesDemo(t *testing.T) {
	s := multiplyAndAddSetup(t, `match /b/{bucket}/o {
  match /photos/{file} {
    allow create: if request.resource.size < 2 * 1024 && request.resource.name == 'photos/' + file;
  }
}`)
	fmt.Printf("import: %d/%d translated\n", s.report.Translated, s.report.Allows)
	ann := caller.Claims{Sub: "ann"}
	small := s.call(ann, http.MethodPut, "app", "photos/cat.jpg", "", strings.Repeat("a", 100), "image/jpeg").Code
	fmt.Printf("PUT photos/cat.jpg 100 bytes -> %d\n", small)
	big := s.call(ann, http.MethodPut, "app", "photos/big.jpg", "", strings.Repeat("a", 2048), "image/jpeg").Code
	fmt.Printf("PUT photos/big.jpg 2048 bytes -> %d\n", big)

	if s.report.Translated != 1 || s.report.Allows != 1 || len(s.report.Issues) != 0 {
		t.Errorf("import report:\n%s", s.report.Markdown())
	}
	if small != http.StatusCreated {
		t.Errorf("100-byte upload got %d, want 201", small)
	}
	if big != http.StatusForbidden {
		t.Errorf("2048-byte upload got %d, want 403", big)
	}
}

func TestMultiplyAndAddInImportedStorageRulesAPI(t *testing.T) {
	bkt := multiplyAndAddToken("bkt")
	uid := multiplyAndAddToken("u")
	dir := multiplyAndAddToken("d")
	file := multiplyAndAddToken("f") + ".txt"
	prefix := multiplyAndAddToken("p") + "/"
	kb := rand.IntN(3) + 2     // [2, 4]
	delta := rand.IntN(20) + 5 // [5, 24]

	s := multiplyAndAddSetup(t, fmt.Sprintf(`function capBytes(k) {
  let oneKB = 1024;
  return k * oneKB;
}
match /b/{bucket}/o {
  match /mb/{file} {
    allow create: if request.resource.size < 5 * 1024 * 1024;
  }
  match /cap/{file} {
    allow create: if request.resource.size < capBytes(%d);
  }
  match /frac/{file} {
    allow create: if request.resource.size < 1.5 * 1024;
  }
  match /grow/{file} {
    allow create: if resource == null || request.resource.size <= resource.size + %d;
    allow delete: if request.resource == null || request.resource.size < 2 * 1024;
  }
  match /strictdel/{file} {
    allow write: if request.resource.size + 1 < 2 * 1024;
  }
  match /users/{owner}/{file} {
    allow create, get: if owner == 'u_' + request.auth.uid && request.resource == null || (owner == 'u_' + request.auth.uid && request.resource.name == 'users/' + owner + '/' + file);
  }
  match /guestor/{file} {
    allow get: if ('u_' + request.auth.uid == 'x') || file == '%s';
    allow delete: if !('u_' + request.auth.uid == 'x');
  }
  match /claims/{file} {
    allow create: if request.resource.size < request.auth.token.kb * 1024
                  && (request.auth.token.kb * 1024) in [%d]
                  && !((request.auth.token.kb * 1024) in [%d.0])
                  && request.auth.token.prefix + file == '%s' + file;
  }
  match /modzero/{file} {
    allow create: if (5.0 %% 0.0) != 0;
    allow get: if !((5.0 %% 0.0) == 0);
    allow delete: if !((resource.size %% 0.0) == 0);
  }
  match /listok/{dir}/{file} {
    allow list: if dir + '/ok' == '%s/ok';
  }
  match /listfile/{dir}/{file} {
    allow list: if dir + '/' + file == '%s/%s';
  }
  match /src/{file} {
    allow get, delete: if resource.size * 2 <= 40;
  }
  match /dst/{file} {
    allow create: if request.resource.size * 2 <= 40 && request.resource.name == 'dst/' + file;
  }
}`, kb, delta, file, kb*1024, kb*1024, prefix, dir, dir, file))

	if s.report.Translated != s.report.Allows || len(s.report.Issues) != 0 {
		t.Fatalf("expected all API rules translated cleanly:\n%s", s.report.Markdown())
	}

	user := caller.Claims{
		Sub: uid,
		Custom: map[string]any{
			"kb":     kb,
			"prefix": prefix,
		},
	}
	other := caller.Claims{
		Sub: uid + "x",
		Custom: map[string]any{
			"kb":     kb,
			"prefix": prefix + "x",
		},
	}
	guest := caller.Claims{}

	// 5 * 1024 * 1024 and exact kb * 1024 and 1.5 * 1024 boundaries.
	if got := s.call(user, http.MethodPut, bkt, "mb/"+file, "", "hello", "text/plain").Code; got != 201 {
		t.Errorf("mb upload got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "cap/"+file, "", strings.Repeat("x", kb*1024-1), "text/plain").Code; got != 201 {
		t.Errorf("cap below limit got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "cap/"+file, "", strings.Repeat("x", kb*1024), "text/plain").Code; got != 403 {
		t.Errorf("cap at limit got %d, want 403", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "frac/"+file, "", strings.Repeat("x", 1535), "text/plain").Code; got != 201 {
		t.Errorf("1.5*1024 below limit got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "frac/"+file, "", strings.Repeat("x", 1536), "text/plain").Code; got != 403 {
		t.Errorf("1.5*1024 at limit got %d, want 403", got)
	}

	// Overwrite comparing request.resource.size with resource.size + delta, and delete with request.resource == null.
	if got := s.call(user, http.MethodPut, bkt, "grow/"+file, "", strings.Repeat("a", 10), "text/plain").Code; got != 201 {
		t.Errorf("grow initial upload got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "grow/"+file, "", strings.Repeat("a", 10+delta), "text/plain").Code; got != 201 {
		t.Errorf("grow overwrite at +delta got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "grow/"+file, "", strings.Repeat("a", 10+2*delta+1), "text/plain").Code; got != 403 {
		t.Errorf("grow overwrite above +delta got %d, want 403", got)
	}
	if got := s.call(user, http.MethodDelete, bkt, "grow/"+file, "", "", "").Code; got != 200 {
		t.Errorf("grow delete with request.resource == null || ... got %d, want 200", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "strictdel/"+file, "", "abc", "text/plain").Code; got != 201 {
		t.Errorf("strictdel upload got %d, want 201", got)
	}
	if got := s.call(user, http.MethodDelete, bkt, "strictdel/"+file, "", "", "").Code; got != 403 {
		t.Errorf("strictdel delete with request.resource.size + 1 got %d, want 403", got)
	}

	// Text + with uid, path names, guest error under ! and ||.
	userFile := "users/u_" + uid + "/" + file
	if got := s.call(user, http.MethodPut, bkt, userFile, "", "hi", "text/plain").Code; got != 201 {
		t.Errorf("owner upload got %d, want 201", got)
	}
	if got := s.call(user, http.MethodGet, bkt, userFile, "", "", "").Code; got != 307 {
		t.Errorf("owner get got %d, want 307", got)
	}
	if got := s.call(other, http.MethodGet, bkt, userFile, "", "", "").Code; got != 403 {
		t.Errorf("other user get got %d, want 403", got)
	}
	if got := s.call(guest, http.MethodGet, bkt, userFile, "", "", "").Code; got != 403 {
		t.Errorf("guest get got %d, want 403", got)
	}
	if err := s.store.PutGeneration(t.Context(), bkt+"/guestor/"+file, strings.NewReader("hi"), 2, "text/plain", "g1"); err != nil {
		t.Fatal(err)
	}
	if got := s.call(guest, http.MethodGet, bkt, "guestor/"+file, "", "", "").Code; got != 307 {
		t.Errorf("guestor || fallback got %d, want 307", got)
	}
	if got := s.call(guest, http.MethodDelete, bkt, "guestor/"+file, "", "", "").Code; got != 403 {
		t.Errorf("guestor !('u_' + uid == 'x') got %d, want 403", got)
	}

	// Claims with number multiplication and text concatenation.
	if got := s.call(user, http.MethodPut, bkt, "claims/"+file, "", strings.Repeat("b", kb*1024-1), "text/plain").Code; got != 201 {
		t.Errorf("claims upload below limit got %d, want 201", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "claims/"+file, "", strings.Repeat("b", kb*1024), "text/plain").Code; got != 403 {
		t.Errorf("claims upload at limit got %d, want 403", got)
	}
	if got := s.call(other, http.MethodPut, bkt, "claims/"+file, "", "b", "text/plain").Code; got != 403 {
		t.Errorf("claims upload with wrong prefix got %d, want 403", got)
	}
	if got := s.call(user, http.MethodPut, bkt, "modzero/"+file, "", "b", "text/plain").Code; got != 403 {
		t.Errorf("modzero (5.0 %% 0.0) != 0 got %d, want 403", got)
	}
	if err := s.store.PutGeneration(t.Context(), bkt+"/modzero/"+file, strings.NewReader("b"), 1, "text/plain", "gmz"); err != nil {
		t.Fatal(err)
	}
	if got := s.call(user, http.MethodGet, bkt, "modzero/"+file, "", "", "").Code; got != 403 {
		t.Errorf("modzero !((5.0 %% 0.0) == 0) got %d, want 403", got)
	}
	if got := s.call(user, http.MethodDelete, bkt, "modzero/"+file, "", "", "").Code; got != 403 {
		t.Errorf("modzero !((resource.size %% 0.0) == 0) got %d, want 403", got)
	}

	// Listing with folder text concat vs file text concat.
	if err := s.store.PutGeneration(t.Context(), bkt+"/listok/"+dir+"/"+file, strings.NewReader("hi"), 2, "text/plain", "g2"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.PutGeneration(t.Context(), bkt+"/listfile/"+dir+"/"+file, strings.NewReader("hi"), 2, "text/plain", "g3"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(s.list(user, bkt, "listok/"+dir), "listok/"+dir+"/"+file) {
		t.Error("listok should include file when folder concat holds")
	}
	if slices.Contains(s.list(user, bkt, "listfile/"+dir), "listfile/"+dir+"/"+file) {
		t.Error("listfile should exclude file when rule uses trailing file wildcard")
	}

	// Copy and move check resource.size * 2 and request.resource.name == 'dst/' + file.
	if err := s.store.PutGeneration(t.Context(), bkt+"/src/"+file, strings.NewReader(strings.Repeat("z", 20)), 20, "text/plain", "g4"); err != nil {
		t.Fatal(err)
	}
	if got := s.call(user, http.MethodPost, bkt, "dst/"+file, "?copyFrom="+url.QueryEscape("src/"+file), "", "").Code; got != 201 {
		t.Errorf("copy of 20-byte file got %d, want 201", got)
	}
	if err := s.store.PutGeneration(t.Context(), bkt+"/src/"+file, strings.NewReader(strings.Repeat("z", 21)), 21, "text/plain", "g5"); err != nil {
		t.Fatal(err)
	}
	if got := s.call(user, http.MethodPost, bkt, "dst/"+file, "?copyFrom="+url.QueryEscape("src/"+file), "", "").Code; got != 403 {
		t.Errorf("copy of 21-byte file got %d, want 403", got)
	}
	if err := s.store.PutGeneration(t.Context(), bkt+"/src/"+file, strings.NewReader(strings.Repeat("z", 15)), 15, "text/plain", "g6"); err != nil {
		t.Fatal(err)
	}
	if got := s.call(user, http.MethodPost, bkt, "dst/"+file, "?copyFrom="+url.QueryEscape("src/"+file)+"&move=true", "", "").Code; got != 201 {
		t.Errorf("move of 15-byte file got %d, want 201", got)
	}
}
