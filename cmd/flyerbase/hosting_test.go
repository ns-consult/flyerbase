package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/hosting"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type memBlobs struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (b *memBlobs) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objs[key] = raw
	return nil
}

func (b *memBlobs) Head(_ context.Context, key string) (int64, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.objs[key]
	if !ok {
		return 0, "", storage.ErrNotFound
	}
	return int64(len(raw)), "", nil
}

func (b *memBlobs) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.objs[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return raw, nil
}

func TestHostingCLI(t *testing.T) {
	nc, _ := testenv.NATS(t)
	url := nc.ConnectedUrl()
	blobs := &memBlobs{objs: map[string][]byte{}}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := hostingCmd(append(args, "-nats", url), &out, blobs); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("index.html", "one")
	cfg := filepath.Join(t.TempDir(), "firebase.json")
	if err := os.WriteFile(cfg, []byte(`{"hosting": {"public": "dist", "rewrites": [{"source": "**", "destination": "/index.html"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	out := run("deploy", "www", dir, "-config", cfg)
	if !strings.Contains(out, "1 files, 1 new") || !strings.Contains(out, "www/live now serves release") {
		t.Fatalf("deploy: %q", out)
	}
	var r1 hosting.Released
	if err := json.Unmarshal([]byte(run("deploy", "www", dir, "-config", cfg, "-json")), &r1); err != nil || r1.Release == "" {
		t.Fatalf("redeploy: %+v %v", r1, err)
	}
	write("index.html", "two")
	var r2 hosting.Released
	if err := json.Unmarshal([]byte(run("deploy", "www", dir, "-json")), &r2); err != nil || r2.PreviousRelease != r1.Release {
		t.Fatalf("deploy two: %+v %v", r2, err)
	}
	if out := run("release", "www", "pr-3", r1.Release); !strings.Contains(out, "www/pr-3 now serves release "+r1.Release) {
		t.Fatalf("release: %q", out)
	}
	if out := run("rollback", "www", "live"); !strings.Contains(out, "now serves release "+r1.Release) {
		t.Fatalf("rollback: %q", out)
	}
	out = run("channels", "www")
	if !strings.Contains(out, "live") || !strings.Contains(out, "pr-3") || strings.Count(out, "\n") != 3 {
		t.Fatalf("channels: %q", out)
	}
	if out := run("history", "www", "live"); strings.Count(out, "\n") != 4 || !strings.Contains(out, "(rollback)") {
		t.Fatalf("history: %q", out)
	}
	if out := run("deploy", "www", dir, "-no-release"); !strings.Contains(out, "0 new") || strings.Contains(out, "now serves") {
		t.Fatalf("upload only: %q", out)
	}

	// The files that a firebase.json ignores stay here, and a config that can't
	// be followed deploys nothing.
	if err := os.Mkdir(filepath.Join(dir, "drafts"), 0o700); err != nil {
		t.Fatal(err)
	}
	write("drafts/next.html", "not yet")
	if err := os.WriteFile(cfg, []byte(`{"hosting": {"ignore": ["drafts/**"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run("deploy", "www", dir, "-config", cfg); !strings.Contains(out, "ignore list: 1 files\n") || !strings.Contains(out, ": 1 files, 0 new") {
		t.Fatalf("deploy with an ignore list: %q", out)
	}
	for k, v := range blobs.objs {
		if strings.Contains(string(v), "not yet") || strings.Contains(string(v), "drafts") {
			t.Fatalf("an ignored file is in %s", k)
		}
	}
	if err := os.WriteFile(cfg, []byte(`{"hosting": {"ignore": ["!drafts/**"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before := len(blobs.objs)
	if err := hostingCmd([]string{"deploy", "www", dir, "-config", cfg, "-nats", url}, io.Discard, blobs); err == nil || len(blobs.objs) != before {
		t.Fatalf("an ignore pattern that isn't followed should stop the deploy: %v", err)
	}
	if err := hostingCmd([]string{"deploy", "www"}, io.Discard, blobs); err == nil {
		t.Fatal("missing dir should fail")
	}
}
