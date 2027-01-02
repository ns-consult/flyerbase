package flyerbase_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// emulator starts flyerbase-emulator (FLYERBASE_EMULATOR, or built from
// the repo) with every Data API exchange checked against the OpenAPI
// document, and returns its URL. It needs FLYERBASE_TEST_PG.
func emulator(t *testing.T, extra ...string) string {
	t.Helper()
	pg := os.Getenv("FLYERBASE_TEST_PG")
	if pg == "" {
		t.Skip("FLYERBASE_TEST_PG not set")
	}
	_, file, _, _ := runtime.Caller(0)
	repo := filepath.Join(filepath.Dir(file), "../../..")
	bin := os.Getenv("FLYERBASE_EMULATOR")
	if bin == "" {
		bin = filepath.Join(t.TempDir(), "flyerbase-emulator")
		build := exec.Command("go", "build", "-o", bin, "./cmd/flyerbase-emulator")
		build.Dir = repo
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build emulator: %v\n%s", err, out)
		}
	}
	cmd := exec.Command(bin, "-addr", "127.0.0.1:0", "-pg", pg,
		"-rules", filepath.Join(repo, "internal/rules/testdata/ruleset"), "-types", "posts=Post", "-check-openapi")
	cmd.Args = append(cmd.Args, extra...)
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
	select {
	case u := <-line:
		t.Cleanup(func() { checkOpenAPI(t, u) })
		return u
	case <-time.After(60 * time.Second):
		t.Fatal("emulator did not start")
	}
	return ""
}

// checkOpenAPI fails the test if any exchange did not match the OpenAPI
// document.
func checkOpenAPI(t *testing.T, url string) {
	resp, err := http.Get(url + "/_emulator/openapi-mismatches")
	if err != nil {
		t.Error(err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct{ Mismatches []string }
	_ = json.NewDecoder(resp.Body).Decode(&body)
	for _, m := range body.Mismatches {
		t.Errorf("OpenAPI mismatch: %s", m)
	}
}

// token is a bare claims payload, which the emulator accepts.
func token(sub string) flyerbase.TokenSource {
	return flyerbase.StaticToken(base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + sub + `"}`)))
}

func post(owner string) flyerbase.Data {
	return flyerbase.Data{"owner": owner, "visibility": "private", "published": false, "readers": []any{}, "title": "t"}
}

func TestDocuments(t *testing.T) {
	url := emulator(t)
	ctx := context.Background()
	alice := flyerbase.New(url, token("alice"))
	bob := flyerbase.New(url, token("bob"))

	ref := alice.Doc("posts/d1")
	if ref.ID() != "d1" {
		t.Fatal(ref.ID())
	}
	w, err := ref.Create(ctx, post("alice"))
	if err != nil || w.Path != "posts/d1" || w.Version == 0 || w.EventID == "" {
		t.Fatalf("create %+v %v", w, err)
	}
	if _, err := ref.Create(ctx, post("alice")); !errors.Is(err, flyerbase.ErrConflict) {
		t.Fatalf("second create: %v", err)
	}
	snap, err := ref.Get(ctx, flyerbase.MinVersion(w.Version))
	if err != nil || !snap.Exists || snap.Version != w.Version || snap.Data["owner"] != "alice" {
		t.Fatalf("get %+v %v", snap, err)
	}
	var p struct{ Owner, Title string }
	if err := snap.DataTo(&p); err != nil || p.Owner != "alice" {
		t.Fatalf("DataTo %+v %v", p, err)
	}

	u, err := ref.Update(ctx, flyerbase.Data{"title": "new"}, flyerbase.IfVersion(w.Version))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ref.Update(ctx, flyerbase.Data{"title": "stale"}, flyerbase.IfVersion(w.Version))
	var fe *flyerbase.Error
	if !errors.Is(err, flyerbase.ErrConflict) || !errors.As(err, &fe) {
		t.Fatalf("stale update: %v", err)
	}
	if snap, _ := ref.Get(ctx, flyerbase.MinVersion(u.Version)); snap.Data["title"] != "new" {
		t.Fatalf("after update %+v", snap)
	}
	// A dotted path changes one field of a map and keeps the rest.
	if _, err = ref.Update(ctx, flyerbase.Data{"body": flyerbase.Data{"a": "x", "b": "y"}}); err != nil {
		t.Fatal(err)
	}
	if u, err = ref.Update(ctx, flyerbase.Data{"body.a": "z"}); err != nil {
		t.Fatal(err)
	}
	if snap, _ := ref.Get(ctx, flyerbase.MinVersion(u.Version)); !reflect.DeepEqual(snap.Data["body"], map[string]any{"a": "z", "b": "y"}) {
		t.Fatalf("after an update inside a map %+v", snap.Data)
	}
	s, err := ref.Set(ctx, post("alice"), flyerbase.IfVersion(u.Version))
	if err != nil || s.Version <= u.Version {
		t.Fatalf("set %+v %v", s, err)
	}

	if _, err := bob.Doc("posts/d1").Get(ctx); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Fatalf("bob read: %v", err)
	}
	if _, err := flyerbase.New(url, nil).Doc("posts/d1").Get(ctx); err == nil {
		t.Fatal("anonymous read allowed")
	}

	d, err := ref.Delete(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap, err := ref.Get(ctx, flyerbase.MinVersion(d.Version)); err != nil || snap.Exists {
		t.Fatalf("after delete %+v %v", snap, err)
	}
	if _, err := alice.Doc("posts/missing").Update(ctx, flyerbase.Data{"title": "x"}); !errors.Is(err, flyerbase.ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}
}
