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

func TestStorageCheck(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	uploads := fmt.Sprintf("check-%d", time.Now().UnixNano())
	config := storage.S3Config{Endpoint: endpoint, AccessKey: key, SecretKey: secret}
	config.Bucket = testenv.S3Bucket(t, "fb-cli-"+uploads, func(b string) error {
		config.Bucket = b
		return storage.NewS3(config).EnsureBucket(ctx)
	})
	s := storage.NewS3(config)
	for _, n := range []string{"a.png", "b.png", "c.png"} {
		if err := s.Put(ctx, uploads+"/"+n, strings.NewReader("png"), 3, "image/png"); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := storageCmd([]string{"import", uploads}, &out, s, js); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := storageCmd([]string{"check"}, &out, s, js); err != nil || !strings.HasPrefix(out.String(), "3 files are as recorded; missing 0,") {
		t.Fatalf("%v\n%s", err, out.String())
	}

	if err := s.Delete(ctx, uploads+"/b.png"); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, uploads+"/d.png", strings.NewReader("png"), 3, "image/png"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := storageCmd([]string{"check", uploads}, &out, s, js); err == nil {
		t.Error("a missing file, and no error")
	}
	if got := out.String(); !strings.Contains(got, "missing       "+uploads+"/b.png, recorded 20") || !strings.Contains(got, "unregistered  "+uploads+"/d.png, in the store since 20") {
		t.Errorf("got\n%s", got)
	}
	out.Reset()
	_ = storageCmd([]string{"check", "-json", uploads, "b"}, &out, s, js)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var f storage.CheckedFile
	var rep storage.CheckReport
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &f) != nil || json.Unmarshal([]byte(lines[1]), &rep) != nil ||
		f.Name != "b.png" || f.Outcome != storage.FileMissing || rep != (storage.CheckReport{Missing: 1}) {
		t.Errorf("JSON:\n%s", out.String())
	}
	if err := storageCmd([]string{"check", "a", "b", "c"}, &out, s, js); err == nil {
		t.Error("three arguments, and no error")
	}
}
