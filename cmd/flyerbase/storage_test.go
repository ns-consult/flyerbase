package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestStorageImport(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	uploads := fmt.Sprintf("uploads-%d", time.Now().UnixNano())
	config := storage.S3Config{Endpoint: endpoint, AccessKey: key, SecretKey: secret}
	config.Bucket = testenv.S3Bucket(t, "fb-cli-"+uploads, func(b string) error {
		config.Bucket = b
		return storage.NewS3(config).EnsureBucket(ctx)
	})
	s := storage.NewS3(config)
	for _, n := range []string{"flyers/a.png", "flyers/b.png", "other/c.png"} {
		if err := s.Put(ctx, uploads+"/"+n, strings.NewReader("png"), 3, "image/png"); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	if err := storageCmd([]string{"import", "-dry-run", uploads, "flyers/"}, &out, s, js); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "would_register flyers/a.png") || !strings.Contains(out.String(), "would register 2") {
		t.Fatalf("dry run:\n%s", out.String())
	}

	out.Reset()
	if err := storageCmd([]string{"-json", "import", uploads, "flyers/"}, &out, s, js); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var rep storage.ImportReport
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rep); err != nil || rep.Registered != 2 || rep.Last != "flyers/b.png" {
		t.Fatalf("report %q: %+v %v", lines[len(lines)-1], rep, err)
	}
	st, err := js.Stream(ctx, "FB_DEMO_DEV_STORAGE")
	if err != nil {
		t.Fatal(err)
	}
	info, _ := st.Info(ctx)
	if info.State.Msgs != 2 {
		t.Fatalf("%d events, want 2", info.State.Msgs)
	}

	out.Reset()
	if err := storageCmd([]string{"import", "-no-event", uploads}, &out, s, js); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "registered 1, known 2, failed 0") {
		t.Fatalf("second run:\n%s", out.String())
	}
	if info, _ = st.Info(ctx); info.State.Msgs != 2 {
		t.Fatalf("-no-event appended: %d", info.State.Msgs)
	}
	if err := storageCmd([]string{"import"}, &out, s, js); err == nil {
		t.Fatal("no bucket accepted")
	}
}
