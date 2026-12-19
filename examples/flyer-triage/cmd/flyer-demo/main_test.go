package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func jwt(sub string) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q}`, sub)))
	return "h." + p + ".s"
}

// fakes stands in for the Auth, Data and Storage APIs.
type fakes struct {
	mu      sync.Mutex
	n       int
	claims  map[string][]string
	events  []map[string]any
	deleted []string
	seen    []string // method path, as the backends received them
}

func (f *fakes) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, r.Method+" "+r.URL.Path)
	switch {
	case r.URL.Path == "/v1/accounts:signInAnonymously":
		f.n++
		uid := fmt.Sprintf("u%d", f.n)
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": jwt(uid), "refresh_token": "r-" + uid})
	case r.URL.Path == "/v1/token":
		_ = r.ParseForm()
		if r.Form.Get("grant_type") == "refresh_token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": jwt(strings.TrimPrefix(r.Form.Get("refresh_token"), "r-")) + "-approver", "expires_in": 3600})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "host-token", "expires_in": 3600})
	case r.URL.Path == "/v1/accounts:setClaims":
		if r.Header.Get("Authorization") != "Bearer host-token" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		var b struct {
			UID   string   `json:"uid"`
			Roles []string `json:"roles"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.claims[b.UID] = b.Roles
	case r.URL.Path == "/v1/query":
		_ = json.NewEncoder(w).Encode(map[string]any{"documents": f.events})
	case r.Method == http.MethodDelete:
		f.deleted = append(f.deleted, strings.TrimPrefix(r.URL.Path, "/v1/documents/"))
	case r.Method == http.MethodPut:
		w.WriteHeader(http.StatusCreated)
	default:
		_, _ = io.WriteString(w, "{}")
	}
}

func setup(t *testing.T) (*fakes, *host, *httptest.Server) {
	t.Helper()
	f := &fakes{claims: map[string][]string{}}
	backend := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(backend.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := newHost(backend.URL, backend.URL, backend.URL, tok, 15*time.Minute, 2)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.routes())
	t.Cleanup(srv.Close)
	return f, h, srv
}

func TestSession(t *testing.T) {
	f, h, srv := setup(t)
	f.events = []map[string]any{
		{"path": "events/old", "data": map[string]any{"published": true}},
		{"path": "events/running", "data": map[string]any{"status": "flagged"}},
		{"path": "events/abandoned", "data": map[string]any{"status": "flagged"}},
	}
	h.seen["events/abandoned"] = time.Now().Add(-5 * time.Minute)
	res, err := http.Post(srv.URL+"/api/session", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var s map[string]user
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil || res.StatusCode != 200 {
		t.Fatalf("session: %d %v", res.StatusCode, err)
	}
	if s["alice"].UID != "u1" || s["carol"].UID != "u2" || !strings.HasSuffix(s["carol"].Token, "-approver") {
		t.Fatalf("session = %+v", s)
	}
	if got := f.claims["u2"]; len(got) != 1 || got[0] != "approver" {
		t.Fatalf("carol's roles = %v", got)
	}
	if strings.Join(f.deleted, ",") != "events/old,events/abandoned" {
		t.Fatalf("deleted %v, want the finished and the abandoned runs", f.deleted)
	}
	// The limiter allows two sessions a minute here.
	for i, want := range []int{200, 429} {
		r, _ := http.Post(srv.URL+"/api/session", "", nil)
		_ = r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("session %d: %d, want %d", i+2, r.StatusCode, want)
		}
	}
}

func TestRoutes(t *testing.T) {
	f, _, srv := setup(t)
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"POST", "/api/data/v1/query", 200},
		{"GET", "/api/data/v1/query", 404},
		{"POST", "/api/data/v1/documents/approvals/demo-1", 200},
		{"GET", "/api/data/v1/documents/events/e1", 200},
		{"DELETE", "/api/data/v1/documents/events/e1", 200},
		{"DELETE", "/api/data/v1/documents/approvals/a1", 404},
		{"POST", "/api/data/v1/batch", 404},
		{"POST", "/api/data/v1/documents/users/u1", 404},
		{"GET", "/api/data/v1/documents/events/../users/x", 404},
		{"PUT", "/api/storage/v1/buckets/uploads/objects/flyers/u1/01-jazz-night.png", 201},
		{"PUT", "/api/storage/v1/buckets/uploads/objects/users/u1/x.png", 404},
		{"PUT", "/api/storage/v1/buckets/uploads/objects/flyers/u1/own-ab12cd34ef.png", 404},
		{"PUT", "/api/storage/v1/buckets/uploads/objects/flyers/u1/own-x.jpg", 404},
		{"GET", "/api/storage/v1/buckets/uploads/objects/flyers/u1/01-jazz-night.png", 404},
		{"GET", "/flyers/01-jazz-night.png", 200},
		{"GET", "/api/flyers", 200},
		{"GET", "/", 200},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader("{}"))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, res.StatusCode, c.want)
		}
	}
	for _, s := range f.seen {
		if strings.Contains(s, "/api/") {
			t.Errorf("backend saw the host's prefix: %s", s)
		}
	}
}

func TestSweep(t *testing.T) {
	f, h, _ := setup(t)
	f.events = []map[string]any{{"path": "events/a", "data": map[string]any{}}}
	t0 := time.Now()
	if err := h.sweep(t.Context(), t0); err != nil {
		t.Fatal(err)
	}
	if err := h.sweep(t.Context(), t0.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("deleted too soon: %v", f.deleted)
	}
	if err := h.sweep(t.Context(), t0.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "events/a" {
		t.Fatalf("deleted %v", f.deleted)
	}
}

func TestOwnFlyer(t *testing.T) {
	_, _, srv := setup(t) // two own flyers a minute here
	path := srv.URL + "/api/storage/v1/buckets/uploads/objects/flyers/u1/own-ab12cd34ef.jpg"
	put := func(typ string, size int) int {
		req, _ := http.NewRequest(http.MethodPut, path, bytes.NewReader(make([]byte, size)))
		req.Header.Set("Content-Type", typ)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	for i, c := range []struct {
		typ  string
		size int
		want int
	}{
		{"image/png", 100, 415},
		{"image/jpeg", maxOwnFlyer + 1, 413},
		{"image/jpeg", 100, 201},
		{"image/jpeg", 100, 201},
		{"image/jpeg", 100, 429},
	} {
		if got := put(c.typ, c.size); got != c.want {
			t.Errorf("upload %d (%s, %d bytes): %d, want %d", i, c.typ, c.size, got, c.want)
		}
	}
}
