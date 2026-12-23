package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// -firestore serves the Firestore-compatible endpoint in front of the
// emulator, so the Firebase SDKs run against it with FIRESTORE_EMULATOR_HOST
// alone, and every Data API call it makes matches the OpenAPI document.
func TestFirestoreFlag(t *testing.T) {
	pg := os.Getenv("FLYERBASE_TEST_PG")
	if pg == "" {
		t.Skip("FLYERBASE_TEST_PG not set")
	}
	bin := filepath.Join(t.TempDir(), "flyerbase-emulator")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	grpcAddr, httpAddr := freeAddr(t), freeAddr(t)
	cmd := exec.Command(bin, "-addr", "127.0.0.1:0", "-pg", pg, "-project", "demo-fs",
		"-rules", "../../internal/firestoreapi/testdata/ruleset", "-types", "cities=Doc",
		"-firestore", grpcAddr, "-firestore-http", httpAddr, "-check-openapi")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		s := bufio.NewScanner(out)
		if s.Scan() {
			line <- s.Text()
		}
	}()
	var base string
	select {
	case base = <-line:
	case <-time.After(60 * time.Second):
		t.Fatal("emulator did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Setenv("FIRESTORE_EMULATOR_HOST", grpcAddr)
	c, err := firestore.NewClient(ctx, "demo-fs")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Doc("cities/SF").Set(ctx, map[string]any{"name": "San Francisco", "pop": 870000}); err != nil {
		t.Fatal(err)
	}
	snap, err := c.Doc("cities/SF").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Data()["name"] != "San Francisco" {
		t.Fatalf("read %v", snap.Data())
	}
	docs, err := c.Collection("cities").Where("pop", ">", 1000).Documents(ctx).GetAll()
	if err != nil || len(docs) != 1 {
		t.Fatalf("query: %d documents, %v", len(docs), err)
	}
	agg, err := c.Collection("cities").NewAggregationQuery().WithCount("n").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if agg["n"] == nil {
		t.Fatalf("count %v", agg)
	}

	// The REST side, as firebase/firestore/lite uses it.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://"+httpAddr+"/v1/projects/demo-fs/databases/(default)/documents/cities/SF", nil)
	req.Header.Set("Authorization", "Bearer owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("REST get: %d", resp.StatusCode)
	}

	resp, err = http.Get(base + "/_emulator/openapi-mismatches")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct{ Mismatches []string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	for _, m := range body.Mismatches {
		t.Errorf("OpenAPI mismatch: %s", m)
	}
}
