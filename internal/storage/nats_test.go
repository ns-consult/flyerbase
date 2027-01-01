package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func natsStore(t *testing.T, maxBytes int64) *NATSStore {
	t.Helper()
	_, js := testenv.NATS(t)
	s, err := NewNATSStore(t.Context(), js, "demo", "dev", 1, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	s.BaseURL = func(context.Context) string { return "" }
	again, err := NewNATSStore(t.Context(), js, "demo", "dev", 1, maxBytes)
	if err != nil || !bytes.Equal(again.Secret(), s.Secret()) {
		t.Fatalf("opened again: %v, another key", err)
	}
	return s
}

func putText(t *testing.T, s *NATSStore, key, text, contentType string) {
	t.Helper()
	if err := s.Put(t.Context(), key, strings.NewReader(text), int64(len(text)), contentType); err != nil {
		t.Fatal(err)
	}
}

func TestNATSStore(t *testing.T) {
	ctx := t.Context()
	s := natsStore(t, 2<<20)
	if _, err := s.Stat(ctx, "up/none"); !errors.Is(err, ErrNotFound) {
		t.Errorf("stat of nothing: %v", err)
	}
	for _, k := range []string{"up/b.txt", "up/a b/ü.txt", "other/x", "up/a b/z*.>"} {
		putText(t, s, k, "text of "+k, "text/plain")
	}
	keys, err := s.ListPage(ctx, "up/", "", 10)
	if want := []string{"up/a b/z*.>", "up/a b/ü.txt", "up/b.txt"}; err != nil || !slices.Equal(keys, want) {
		t.Errorf("list: %q, %v, want %q", keys, err, want)
	}
	if keys, err = s.ListPage(ctx, "up/", "up/a b/ü.txt", 10); err != nil || !slices.Equal(keys, []string{"up/b.txt"}) {
		t.Errorf("the next page: %q, %v", keys, err)
	}
	if err := s.Put(onlyNew(ctx), "up/b.txt", strings.NewReader("x"), 1, "a/b"); !errors.Is(err, ErrTaken) {
		t.Errorf("only if new: %v", err)
	}
	if err := s.Put(ctx, "up/short", strings.NewReader("x"), 2, "a/b"); !errors.Is(err, ErrBadInput) {
		t.Errorf("a short body: %v", err)
	}
	before, err := s.Stat(ctx, "up/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Mark(ctx, "up/b.txt", "text/markdown", "g1"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Stat(ctx, "up/b.txt")
	if err != nil || after.Generation != "g1" || after.ContentType != "text/markdown" || after.MD5Hash != before.MD5Hash || !after.Modified.Equal(before.Modified) {
		t.Errorf("marked: %+v, %v, before %+v", after, err, before)
	}
	if err := s.Copy(ctx, "up/b.txt", "up/c.txt", "text/plain", "g2"); err != nil {
		t.Fatal(err)
	}
	info, err := s.Stat(ctx, "up/c.txt")
	if err != nil || info.Generation != "g2" || info.MD5Hash != before.MD5Hash {
		t.Errorf("the copy: %+v, %v", info, err)
	}
	r, err := s.Open(ctx, "up/c.txt", info, 5, 2)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "of" {
		t.Errorf("a part: %q, %v", b, err)
	}
	_ = r.Close()

	// Nothing stays of what is deleted, not its name either.
	for _, k := range []string{"up/c.txt", "up/b.txt", "up/a b/ü.txt", "up/a b/z*.>", "other/x", "up/never"} {
		if err := s.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	if keys, err = s.ListPage(ctx, "", "", 10); err != nil || len(keys) != 0 {
		t.Errorf("after all are deleted: %q, %v", keys, err)
	}
	i, err := s.stream.Info(ctx)
	if err != nil || i.State.Msgs != 2 { // the key's two
		t.Errorf("%d messages are left, %v", i.State.Msgs, err)
	}
}

func TestNATSStoreFull(t *testing.T) {
	s := natsStore(t, 300<<10)
	big := strings.Repeat("x", 200<<10)
	putText(t, s, "up/a", big, "text/plain")
	err := s.Put(t.Context(), "up/b", strings.NewReader(big), int64(len(big)), "text/plain")
	if !errors.Is(err, ErrFull) || Status(err) != http.StatusInsufficientStorage {
		t.Errorf("without room: %v, %d", err, Status(err))
	}
	if _, err := s.Stat(t.Context(), "up/b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("it is there: %v", err)
	}
	if err := s.Delete(t.Context(), "up/a"); err != nil {
		t.Fatal(err)
	}
	putText(t, s, "up/b", big, "text/plain")
}

// The account may have less room than the store.
func TestNATSStoreAccountFull(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "nats.conf")
	if err := os.WriteFile(conf, []byte("jetstream: {store_dir: \""+t.TempDir()+"\"}\nport: -1\n"+
		"accounts: {A: {users: [{user: a, password: a}], jetstream: {max_file: 1M}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	opts.NoSigs, opts.NoLog = true, true
	srv, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("no NATS")
	}
	nc, err := nats.Connect(srv.ClientURL(), nats.UserInfo("a", "a"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewNATSStore(t.Context(), js, "demo", "dev", 1, 100<<20)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 700<<10)
	putText(t, s, "up/a", big, "text/plain")
	if err := s.Put(t.Context(), "up/b", strings.NewReader(big), int64(len(big)), "text/plain"); !errors.Is(err, ErrFull) {
		t.Errorf("without room in the account: %v", err)
	}
	if b, err := s.store.GetBytes(t.Context(), "up/a"); err != nil || string(b) != big {
		t.Errorf("the other file: %d bytes, %v", len(b), err)
	}
	if i, err := s.stream.Info(t.Context()); err != nil || i.State.Bytes > 800<<10 {
		t.Errorf("parts of the file are left: %d bytes, %v", i.State.Bytes, err)
	}
}

// A file is opened at the app's own address, where nothing in it may run.
func TestNATSStoreAddresses(t *testing.T) {
	s := natsStore(t, 2<<20)
	open := func(key string, ttl time.Duration, change func(string) string) *http.Response {
		at, err := s.SignGet(t.Context(), key, ttl)
		if err != nil {
			t.Fatal(err)
		}
		if change != nil {
			at = change(at)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, at, nil))
		return w.Result()
	}
	for _, tt := range []struct {
		name, stored, served string
		download             bool
	}{
		{"up/a.html", "text/html", "application/octet-stream", true},
		{"up/a.xhtml", "application/xhtml+xml", "application/octet-stream", true},
		{"up/a.js", "text/javascript; charset=utf-8", "application/octet-stream", true},
		{"up/a.odd", "no type", "application/octet-stream", true},
		{"up/a.pdf", "application/pdf", "application/pdf", true},
		{"up/a.svg", "image/svg+xml", "image/svg+xml", false},
		{"up/a.png", "image/png", "image/png", false},
		{"up/a b.txt", "text/plain; charset=utf-8", "text/plain; charset=utf-8", false},
	} {
		putText(t, s, tt.name, "<script>1</script>", tt.stored)
		res := open(tt.name, time.Minute, nil)
		b, _ := io.ReadAll(res.Body)
		h := res.Header
		if res.StatusCode != http.StatusOK || string(b) != "<script>1</script>" || h.Get("Content-Type") != tt.served ||
			strings.HasPrefix(h.Get("Content-Disposition"), "attachment") != tt.download {
			t.Errorf("%s: %s, %q, %v", tt.name, res.Status, b, h)
		}
		if !strings.HasPrefix(h.Get("Content-Security-Policy"), "sandbox; default-src 'none'") || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: a page in it could run: %v", tt.name, h)
		}
	}
	for name, res := range map[string]*http.Response{
		"over":          open("up/a.png", -time.Minute, nil),
		"another's":     open("up/a.png", time.Minute, func(at string) string { return strings.Replace(at, "a.png", "a.pdf", 1) }),
		"without a key": open("up/a.png", time.Minute, func(at string) string { at, _, _ = strings.Cut(at, "?"); return at }),
	} {
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("an address that is %s: %s", name, res.Status)
		}
	}
	if res := open("up/none", time.Minute, nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("of no file: %s", res.Status)
	}
}

// The API works on it as on a bucket, and says which buckets have something for one.
func TestNATSStoreAPI(t *testing.T) {
	f := setup(t)
	s := natsStore(t, 2<<20)
	f.api.Blobs = s
	for _, name := range []string{"users/alice/a.png", "users/alice/b.png"} {
		if code, out := f.put(t, "alice", name, "image/png", []byte("hello")); code != http.StatusCreated {
			t.Fatalf("upload: %d, %v", code, out)
		}
	}
	putText(t, s, "another/users/bob/x.png", "x", "image/png")
	for who, want := range map[string]string{"alice": `{"buckets":["uploads"]}`, "bob": `{"buckets":["another"]}`, "carol": `{"buckets":[]}`} {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.srv.URL+"/v1/buckets", nil)
		req.Header.Set(caller.PayloadHeader, claims(who))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK || strings.TrimSpace(string(b)) != want {
			t.Errorf("buckets of %s: %s %s, want %s", who, res.Status, b, want)
		}
	}
	if code, out := f.delete(t, "alice", "users/alice/a.png"); code != http.StatusOK {
		t.Errorf("delete: %d, %v", code, out)
	}
}
