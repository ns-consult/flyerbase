package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// memBlobs is Blobs in memory.
type memBlobs struct {
	mu   sync.Mutex
	objs map[string]memObj
}

type memObj struct {
	data  []byte
	ctype string
}

func (m *memBlobs) Put(_ context.Context, key string, body io.Reader, _ int64, ctype string) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objs == nil {
		m.objs = map[string]memObj{}
	}
	m.objs[key] = memObj{b, ctype}
	return nil
}

func (m *memBlobs) Head(_ context.Context, key string) (int64, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	if !ok {
		return 0, "", ErrNotFound
	}
	return int64(len(o.data)), o.ctype, nil
}

func (m *memBlobs) SignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://blobs.example/" + key + "?sig=x", nil
}

type fixture struct {
	api   *API
	srv   *httptest.Server
	blobs *memBlobs
}

func setup(t *testing.T) fixture {
	t.Helper()
	_, js := testenv.NATS(t)
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	// The rules engine runs behind its HTTP API, as in production, so the
	// request survives JSON.
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)
	blobs := &memBlobs{}
	api := &API{
		Blobs: blobs, Rules: &rules.Client{BaseURL: rsrv.URL}, JS: js, Project: "demo", Env: "dev",
		Auth:   caller.Authenticator{TrustPayloadHeader: true},
		Source: "//flyerbase/projects/demo/envs/dev/storage", MaxSize: 8 << 20,
	}
	if err := api.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return fixture{api, srv, blobs}
}

func claims(who string) string {
	b, _ := json.Marshal(caller.Claims{Sub: who})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (f fixture) put(t *testing.T, who, name, ctype string, body []byte) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPut, f.srv.URL+"/v1/buckets/uploads/objects/"+name, bytes.NewReader(body))
	req.Header.Set("Content-Type", ctype)
	if who != "" {
		req.Header.Set(caller.PayloadHeader, claims(who))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestUploadEmitsFinalizedEvent(t *testing.T) {
	f := setup(t)
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 1000)...)
	code, out := f.put(t, "alice", "users/alice/flyers/jazz.night.png", "image/png", png)
	if code != http.StatusCreated {
		t.Fatalf("upload: %d %v", code, out)
	}
	if out["size"].(float64) != float64(len(png)) || out["rulesetRevision"] == "" {
		t.Fatalf("result: %v", out)
	}

	// The event is on the object's subject, with uploader and metadata.
	msg, err := f.api.JS.Stream(context.Background(), "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := msg.GetLastMsgForSubject(context.Background(), "fb.demo.dev.bucket.uploads.obj.users.alice.flyers.jazz~2Enight~2Epng")
	if err != nil {
		t.Fatal(err)
	}
	var ev event.Event
	if err := json.Unmarshal(raw.Data, &ev); err != nil {
		t.Fatal(err)
	}
	var data event.ObjectData
	_ = json.Unmarshal(ev.Data, &data)
	if ev.Type != event.ObjectFinalized || ev.AuthType != event.AuthUser || ev.AuthID != "alice" ||
		ev.Subject != "buckets/uploads/objects/users/alice/flyers/jazz.night.png" || ev.RulesetRevision == "" {
		t.Fatalf("event: %+v", ev)
	}
	if data.Size != int64(len(png)) || data.ContentType != "image/png" || data.MD5Hash == "" || data.Generation != ev.ID {
		t.Fatalf("data: %+v", data)
	}
	if _, ok := f.blobs.objs["uploads/users/alice/flyers/jazz.night.png"]; !ok {
		t.Fatal("bytes not stored")
	}
}

func TestUploadRules(t *testing.T) {
	f := setup(t)
	img := []byte("GIF89a....")
	cases := []struct {
		name, who, path, ctype string
		body                   []byte
		want                   int
	}{
		{"own folder", "alice", "users/alice/a.gif", "image/gif", img, 201},
		{"someone else's folder", "bob", "users/alice/b.gif", "image/gif", img, 403},
		{"not an image", "alice", "users/alice/notes.pdf", "application/pdf", img, 403},
		{"over the 5 MB rule", "alice", "users/alice/big.png", "image/png", make([]byte, 5<<20+1), 403},
		{"over the hard cap", "alice", "users/alice/huge.png", "image/png", make([]byte, 8<<20+1), 413},
		{"unauthenticated", "", "users/alice/c.gif", "image/gif", img, 403},
		{"no rule covers the folder", "alice", "public/a.gif", "image/gif", img, 403},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code, out := f.put(t, c.who, c.path, c.ctype, c.body); code != c.want {
				t.Fatalf("got %d %v, want %d", code, out, c.want)
			}
		})
	}
	if n := len(f.blobs.objs); n != 1 {
		t.Fatalf("%d objects stored, want only the allowed one", n)
	}
}

func TestBadInput(t *testing.T) {
	f := setup(t)
	p := caller.Principal{AuthType: event.AuthUser, ID: "alice"}
	for _, name := range []string{"users/alice/../bob/x.gif", "/users/alice/x.gif", "users/alice/", "users//alice/x.gif", "users/alice/a\x00.gif", ""} {
		if _, err := f.api.Upload(context.Background(), p, "uploads", name, strings.NewReader("GIF89a"), 6, "image/gif"); !errors.Is(err, ErrBadInput) {
			t.Errorf("%q: got %v", name, err)
		}
	}
	_, err := f.api.Upload(context.Background(), p, "uploads", "users/alice/x.png", strings.NewReader("abc"), 10, "image/png")
	if !errors.Is(err, ErrBadInput) {
		t.Fatalf("got %v", err)
	}
}

func TestSignedURL(t *testing.T) {
	f := setup(t)
	if code, _ := f.put(t, "alice", "users/alice/a.gif", "image/gif", []byte("GIF89a")); code != 201 {
		t.Fatal(code)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(who, name, q string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, f.srv.URL+"/v1/buckets/uploads/objects/"+name+q, nil)
		if who != "" {
			req.Header.Set(caller.PayloadHeader, claims(who))
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	if r := get("alice", "users/alice/a.gif", ""); r.StatusCode != http.StatusTemporaryRedirect ||
		!strings.HasPrefix(r.Header.Get("Location"), "https://blobs.example/uploads/users/alice/a.gif") {
		t.Fatalf("owner: %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	if r := get("bob", "users/alice/a.gif", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("other user: %d", r.StatusCode)
	}
	if r := get("alice", "users/alice/missing.gif", ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("owner, missing: %d", r.StatusCode)
	}
	if r := get("bob", "users/alice/missing.gif", ""); r.StatusCode != http.StatusForbidden {
		t.Fatalf("other user, missing: %d (must not reveal existence)", r.StatusCode)
	}
	if r := get("alice", "users/alice/a.gif", "?alt=url"); r.StatusCode != http.StatusOK {
		t.Fatalf("alt=url: %d", r.StatusCode)
	}
}

// TestS3 runs the real client against an S3-compatible store.
func TestS3(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	ctx := context.Background()
	s := NewS3(S3Config{Endpoint: endpoint, Bucket: fmt.Sprintf("fb-test-%d", time.Now().UnixNano()), AccessKey: key, SecretKey: secret})
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureBucket(ctx); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
	body := []byte("flyer bytes")
	// A plain io.Reader, as the HTTP handler passes: not seekable.
	stream := io.MultiReader(bytes.NewReader(body))
	if err := s.Put(ctx, "uploads/users/alice/f.png", stream, int64(len(body)), "image/png"); err != nil {
		t.Fatal(err)
	}
	size, ctype, err := s.Head(ctx, "uploads/users/alice/f.png")
	if err != nil || size != int64(len(body)) || ctype != "image/png" {
		t.Fatalf("head: %d %q %v", size, ctype, err)
	}
	if _, _, err := s.Head(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("head missing: %v", err)
	}
	u, err := s.SignGet(ctx, "uploads/users/alice/f.png", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u) //nolint:gosec,noctx // URL comes from our own signer
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Equal(got, body) {
		t.Fatalf("signed GET: %d %q", resp.StatusCode, got)
	}
}
