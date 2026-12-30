package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // test
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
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
	gen   string
}

func (m *memBlobs) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, ctype, gen string) error {
	if err := m.Put(ctx, key, body, size, ctype); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.objs[key]
	o.gen = gen
	m.objs[key] = o
	return nil
}

func (m *memBlobs) Stat(_ context.Context, key string) (Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	if !ok {
		return Info{}, ErrNotFound
	}
	sum := md5.Sum(o.data) //nolint:gosec // test
	return Info{Size: int64(len(o.data)), ContentType: o.ctype, MD5Hash: base64.StdEncoding.EncodeToString(sum[:]), Generation: o.gen}, nil
}

func (m *memBlobs) ListPage(_ context.Context, prefix, after string, limit int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys[:min(limit, len(keys))], nil
}

func (m *memBlobs) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func (m *memBlobs) Mark(_ context.Context, key, ctype, gen string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objs[key]
	if !ok {
		return ErrNotFound
	}
	o.ctype, o.gen = ctype, gen
	m.objs[key] = o
	return nil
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
	m.objs[key] = memObj{data: b, ctype: ctype}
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
	t.Cleanup(func() { eventtest.CheckStream(t, js, "FB_DEMO_DEV_STORAGE", nil) })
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
	eventtest.CheckRaw(t, raw.Data)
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

func (f fixture) register(t *testing.T, who, name, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/v1/buckets/uploads/objects/"+name, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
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

// events returns the finalized events on the uploads bucket's stream, oldest first.
func (f fixture) events(t *testing.T) []event.Event {
	t.Helper()
	ctx := context.Background()
	st, err := f.api.JS.Stream(ctx, "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	info, err := st.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if err != nil {
			t.Fatal(err)
		}
		eventtest.CheckRaw(t, m.Data)
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestRegisterCopiedObject(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	gif := []byte("GIF89a copied by rclone")
	// Copied into the store directly: bytes, no generation, no event.
	if err := f.blobs.Put(ctx, "uploads/users/alice/old.gif", bytes.NewReader(gif), int64(len(gif)), "image/gif"); err != nil {
		t.Fatal(err)
	}
	code, out := f.register(t, "alice", "users/alice/old.gif", `{"timeCreated":"2024-03-01T10:00:00.123456Z"}`)
	if code != http.StatusCreated || out["registered"] != true || out["generation"] == "" || out["generation"] != out["eventId"] {
		t.Fatalf("register: %d %v", code, out)
	}
	sum := md5.Sum(gif) //nolint:gosec // test
	if out["size"].(float64) != float64(len(gif)) || out["contentType"] != "image/gif" || out["md5Hash"] != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("object: %v", out)
	}
	evs := f.events(t)
	if len(evs) != 1 {
		t.Fatalf("%d events, want 1", len(evs))
	}
	var data event.ObjectData
	_ = json.Unmarshal(evs[0].Data, &data)
	if evs[0].Type != event.ObjectFinalized || evs[0].AuthID != "alice" || evs[0].ID != out["generation"] ||
		data.TimeCreated != "2024-03-01T10:00:00.123456Z" || data.Generation != evs[0].ID || data.Size != int64(len(gif)) {
		t.Fatalf("event %+v data %+v", evs[0], data)
	}

	// Again: known, no second event.
	code, again := f.register(t, "alice", "users/alice/old.gif", "")
	if code != http.StatusOK || again["registered"] != nil || again["generation"] != out["generation"] {
		t.Fatalf("second register: %d %v", code, again)
	}
	// An uploaded object is registered already.
	if code, _ := f.put(t, "alice", "users/alice/new.gif", "image/gif", gif); code != 201 {
		t.Fatal(code)
	}
	if code, up := f.register(t, "alice", "users/alice/new.gif", ""); code != http.StatusOK || up["registered"] != nil {
		t.Fatalf("register uploaded: %d %v", code, up)
	}
	if n := len(f.events(t)); n != 2 {
		t.Fatalf("%d events, want 2 (one register, one upload)", n)
	}
}

func TestRegisterWithoutEvent(t *testing.T) {
	f := setup(t)
	gif := []byte("GIF89a")
	if err := f.blobs.Put(context.Background(), "uploads/users/alice/quiet.gif", bytes.NewReader(gif), 6, "image/gif"); err != nil {
		t.Fatal(err)
	}
	code, out := f.register(t, "alice", "users/alice/quiet.gif", `{"noEvent":true}`)
	if code != http.StatusCreated || out["eventId"] != nil || out["generation"] == "" {
		t.Fatalf("register: %d %v", code, out)
	}
	if n := len(f.events(t)); n != 0 {
		t.Fatalf("%d events, want none", n)
	}
	if code, _ := f.register(t, "alice", "users/alice/quiet.gif", ""); code != http.StatusOK {
		t.Fatalf("second register: %d", code)
	}
}

func TestRegisterRefusals(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	pdf := []byte("%PDF-1.7")
	for _, k := range []string{"uploads/users/alice/a.gif", "uploads/users/alice/notes.pdf"} {
		ctype := "image/gif"
		if strings.HasSuffix(k, ".pdf") {
			ctype = "application/pdf"
		}
		if err := f.blobs.Put(ctx, k, bytes.NewReader(pdf), int64(len(pdf)), ctype); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, who, path, body string
		want                  int
	}{
		{"someone else's folder", "bob", "users/alice/a.gif", "", 403},
		{"the stored type breaks the rules", "alice", "users/alice/notes.pdf", "", 403},
		{"missing, may write there", "alice", "users/alice/none.gif", "", 404},
		{"missing, may not write there", "bob", "users/alice/none.gif", "", 403},
		{"bad time", "alice", "users/alice/a.gif", `{"timeCreated":"yesterday"}`, 400},
		{"unknown option", "alice", "users/alice/a.gif", `{"events":false}`, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if code, out := f.register(t, c.who, c.path, c.body); code != c.want {
				t.Fatalf("got %d %v, want %d", code, out, c.want)
			}
		})
	}
	p := caller.Principal{AuthType: event.AuthUser, ID: "alice"}
	if _, err := f.api.Register(ctx, p, "uploads", "users/alice/../x.gif", RegisterOptions{}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad name: %v", err)
	}
	if n := len(f.events(t)); n != 0 {
		t.Fatalf("%d events, want none", n)
	}
}

func TestImport(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	gif := []byte("GIF89a")
	copied := func(name string) {
		if err := f.blobs.Put(ctx, "uploads/"+name, bytes.NewReader(gif), 6, "image/gif"); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"users/alice/a.gif", "users/alice/b.gif", "users/alice/c.gif", "users/bob/x.gif", "public/p.gif"} {
		copied(n)
	}
	if code, _ := f.put(t, "alice", "users/alice/up.gif", "image/gif", gif); code != 201 {
		t.Fatal(code)
	}
	alice := caller.Principal{AuthType: event.AuthUser, ID: "alice"}

	var foreseen []ImportResult
	dry, err := f.api.Import(ctx, alice, "uploads", "users/", ImportOptions{DryRun: true, OnObject: func(r ImportResult) { foreseen = append(foreseen, r) }})
	if err != nil || dry.WouldRegister != 3 || dry.Known != 1 || dry.Failed != 1 || dry.Registered != 0 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if n := len(f.events(t)); n != 1 {
		t.Fatalf("dry run appended events: %d", n)
	}

	var seen []ImportResult
	rep, err := f.api.Import(ctx, alice, "uploads", "users/", ImportOptions{PageSize: 2, OnObject: func(r ImportResult) { seen = append(seen, r) }})
	if err != nil {
		t.Fatal(err)
	}
	// bob's folder is not alice's to write: reported, and the walk goes on.
	if rep.Registered != 3 || rep.Known != 1 || rep.Failed != 1 || rep.Last != "users/bob/x.gif" {
		t.Fatalf("report: %+v", rep)
	}
	names := make([]string, len(seen))
	for i, r := range seen {
		names[i] = r.Name + "=" + r.Outcome
	}
	want := []string{"users/alice/a.gif=registered", "users/alice/b.gif=registered", "users/alice/c.gif=registered",
		"users/alice/up.gif=known", "users/bob/x.gif=failed"}
	if !slices.Equal(names, want) {
		t.Fatalf("objects: %v", names)
	}
	// The dry run said the same of each, and why.
	for i, r := range foreseen {
		if r.Outcome == "would_register" {
			foreseen[i].Outcome = "registered"
		}
	}
	if !slices.Equal(foreseen, seen) {
		t.Fatalf("the dry run foresaw %+v, want %+v", foreseen, seen)
	}
	if n := len(f.events(t)); n != 4 {
		t.Fatalf("%d events, want 4 (one upload, three registered)", n)
	}

	// A re-run registers nothing new; resuming skips what came before.
	again, err := f.api.Import(ctx, alice, "uploads", "users/alice/", ImportOptions{})
	if err != nil || again.Registered != 0 || again.Known != 4 {
		t.Fatalf("re-run: %+v %v", again, err)
	}
	resumed, err := f.api.Import(ctx, alice, "uploads", "users/", ImportOptions{StartAfter: "users/alice/c.gif"})
	if err != nil || resumed.Known+resumed.Failed != 2 {
		t.Fatalf("resume: %+v %v", resumed, err)
	}
	if _, err := f.api.Import(ctx, alice, "Bad Bucket", "", ImportOptions{}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("bad bucket: %v", err)
	}
}

func (f fixture) delete(t *testing.T, who, name string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, f.srv.URL+"/v1/buckets/uploads/objects/"+name, nil)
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

func TestDelete(t *testing.T) {
	f := setup(t)
	gif := []byte("GIF89a to delete")
	code, up := f.put(t, "alice", "users/alice/gone.gif", "image/gif", gif)
	if code != 201 {
		t.Fatal(code)
	}
	if code, _ := f.delete(t, "bob", "users/alice/gone.gif"); code != http.StatusForbidden {
		t.Fatalf("bob deletes alice's object: %d", code)
	}
	if code, _ := f.delete(t, "", "users/alice/gone.gif"); code != http.StatusForbidden {
		t.Fatalf("unauthenticated delete: %d", code)
	}
	code, out := f.delete(t, "alice", "users/alice/gone.gif")
	if code != http.StatusOK || out["generation"] != up["generation"] || out["eventId"] == "" || out["size"].(float64) != float64(len(gif)) {
		t.Fatalf("delete: %d %v (upload %v)", code, out, up)
	}
	if _, ok := f.blobs.objs["uploads/users/alice/gone.gif"]; ok {
		t.Fatal("bytes still stored")
	}
	evs := f.events(t)
	if len(evs) != 2 || evs[1].Type != event.ObjectDeleted || evs[1].ID != out["eventId"] || evs[1].AuthID != "alice" ||
		evs[1].Subject != "buckets/uploads/objects/users/alice/gone.gif" || evs[1].RulesetRevision == "" {
		t.Fatalf("events: %+v", evs)
	}
	var data event.ObjectData
	_ = json.Unmarshal(evs[1].Data, &data)
	if data.Generation != up["generation"] || data.ContentType != "image/gif" || data.MD5Hash != up["md5Hash"] {
		t.Fatalf("data: %+v", data)
	}
	// Gone: 404 for the owner, 403 for anyone who could not delete it anyway.
	if code, _ := f.delete(t, "alice", "users/alice/gone.gif"); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
	if code, _ := f.delete(t, "bob", "users/alice/gone.gif"); code != http.StatusForbidden {
		t.Fatalf("bob, missing: %d", code)
	}
	if n := len(f.events(t)); n != 2 {
		t.Fatalf("%d events after refused deletes, want 2", n)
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
	// Registry: no generation on a plain Put, Mark keeps bytes and type,
	// PutGeneration stores it with the upload.
	sum := md5.Sum(body) //nolint:gosec // test
	info, err := s.Stat(ctx, "uploads/users/alice/f.png")
	if err != nil || info.Generation != "" || info.Size != int64(len(body)) || info.MD5Hash != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("stat: %+v %v", info, err)
	}
	if err := s.Mark(ctx, "uploads/users/alice/f.png", "image/png", "01GEN"); err != nil {
		t.Fatal(err)
	}
	if info, err = s.Stat(ctx, "uploads/users/alice/f.png"); err != nil || info.Generation != "01GEN" || info.ContentType != "image/png" || info.Size != int64(len(body)) {
		t.Fatalf("stat after mark: %+v %v", info, err)
	}
	if err := s.PutGeneration(ctx, "uploads/users/alice/g b.png", bytes.NewReader(body), int64(len(body)), "image/png", "01UP"); err != nil {
		t.Fatal(err)
	}
	if info, err = s.Stat(ctx, "uploads/users/alice/g b.png"); err != nil || info.Generation != "01UP" {
		t.Fatalf("stat after put: %+v %v", info, err)
	}
	if err := s.Mark(ctx, "uploads/users/alice/g b.png", "image/png", "01UP2"); err != nil {
		t.Fatalf("mark a key with a space: %v", err)
	}
	if _, err := s.Stat(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat missing: %v", err)
	}
	// rclone keeps the source's mtime as metadata; Mark keeps it and Stat reports it.
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String("uploads/rclone.gif"),
		Body: bytes.NewReader(body), ContentType: aws.String("image/gif"), Metadata: map[string]string{"mtime": "1709287200.25"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Mark(ctx, "uploads/rclone.gif", "image/gif", "01RC"); err != nil {
		t.Fatal(err)
	}
	if info, err = s.Stat(ctx, "uploads/rclone.gif"); err != nil || info.Generation != "01RC" ||
		!info.Modified.Equal(time.Date(2024, 3, 1, 10, 0, 0, 250000000, time.UTC)) {
		t.Fatalf("stat rclone copy: %+v %v", info, err)
	}
	if err := s.Delete(ctx, "uploads/rclone.gif"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, "uploads/rclone.gif"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stat after delete: %v", err)
	}
	if err := s.Delete(ctx, "uploads/rclone.gif"); err != nil {
		t.Fatalf("delete missing: %v", err)
	}
	keys, err := s.ListPage(ctx, "uploads/users/alice/", "", 1)
	if err != nil || !slices.Equal(keys, []string{"uploads/users/alice/f.png"}) {
		t.Fatalf("list page 1: %v %v", keys, err)
	}
	if keys, err = s.ListPage(ctx, "uploads/users/alice/", keys[0], 10); err != nil || !slices.Equal(keys, []string{"uploads/users/alice/g b.png"}) {
		t.Fatalf("list page 2: %v %v", keys, err)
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
