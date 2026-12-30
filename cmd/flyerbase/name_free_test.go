package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNameFreeCLIStoragePutNew checks `flyerbase storage put -new`:
// it sends If-None-Match: *, succeeds when the name is free, fails with a clear
// message when the name is taken without overwriting, leaves `put` without -new
// unchanged, and refuses -new on other storage commands.
func TestNameFreeCLIStoragePutNew(t *testing.T) {
	w := newFilesWorld(t)
	dir := t.TempDir()
	f1 := filepath.Join(dir, "report.pdf")
	f2 := filepath.Join(dir, "report2.pdf")
	v1 := []byte("first-report-" + filesWord("a"))
	v2 := []byte("second-report-" + filesWord("b"))
	if err := os.WriteFile(f1, v1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, v2, 0o600); err != nil {
		t.Fatal(err)
	}

	name := "reports/" + filesWord("doc-") + ".pdf"

	// 1. put -new on a free name succeeds and sends If-None-Match: *.
	out := w.fine("put", "-new", w.bucket, name, f1)
	if !strings.Contains(out, name) {
		t.Errorf("put -new stdout = %q, want object name %q", out, name)
	}
	reqs := w.requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("If-None-Match") != "*" {
		t.Fatalf("put -new did not send If-None-Match: * header")
	}
	if got := w.store.atMust(t, w.bucket+"/"+name); !bytes.Equal(got.data, v1) {
		t.Fatalf("stored bytes after put -new = %q, want %q", got.data, v1)
	}

	// 2. put -new on a taken name fails with a message saying it exists/is taken, leaves file untouched.
	var stderr bytes.Buffer
	err := storageCmd([]string{"put", "-new", "-url", w.url, "-token-file", w.tokenFile(t), w.bucket, name, f2}, &stderr, nil, nil)
	if err == nil {
		t.Fatalf("put -new on taken name succeeded, want error")
	}
	if stderr.Len() != 0 {
		t.Errorf("put -new on taken name printed to stdout: %q", stderr.String())
	}
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "exist") && !strings.Contains(low, "already") && !strings.Contains(low, "taken") && !strings.Contains(low, "412") && !strings.Contains(low, "free") {
		t.Errorf("put -new error did not say the name is taken: %v", err)
	}
	if got := w.store.atMust(t, w.bucket+"/"+name); !bytes.Equal(got.data, v1) {
		t.Errorf("taken file overwritten after put -new failure: got %q, want %q", got.data, v1)
	}

	// 3. put with -new at the end of args also works on a free name.
	name2 := "reports/" + filesWord("end-") + ".pdf"
	w.fine("put", w.bucket, name2, f1, "-new")
	reqs = w.requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("If-None-Match") != "*" {
		t.Errorf("put ... -new did not send If-None-Match: *")
	}

	// 4. put WITHOUT -new sends no If-None-Match and overwrites as before.
	w.requests()
	w.fine("put", w.bucket, name, f2)
	reqs = w.requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("If-None-Match") != "" {
		t.Errorf("put without -new sent If-None-Match=%q", reqs[len(reqs)-1].Header.Get("If-None-Match"))
	}
	if got := w.store.atMust(t, w.bucket+"/"+name); !bytes.Equal(got.data, v2) {
		t.Errorf("put without -new did not overwrite: got %q, want %q", got.data, v2)
	}

	// 5. -new is refused on other storage subcommands.
	for _, args := range [][]string{
		{"list", "-new", w.bucket},
		{"get", "-new", w.bucket, name},
		{"delete", "-new", w.bucket, name},
		{"import", "-new", w.bucket},
	} {
		var buf bytes.Buffer
		if err := storageCmd(args, &buf, nil, nil); err == nil {
			t.Errorf("storage %v accepted -new, want error", args)
		}
	}

	// 6. Direct 412 from API (e.g. from a server returning 412) is surfaced cleanly by put -new.
	name3 := "reports/" + filesWord("srv412-") + ".pdf"
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
			filesAnswer(rw, http.StatusPreconditionFailed, `{"error":"object already exists"}`)
			return true
		}
		return false
	})
	var out412 bytes.Buffer
	if err := storageCmd([]string{"put", "-new", "-url", w.url, "-token-file", w.tokenFile(t), w.bucket, name3, f1}, &out412, nil, nil); err == nil {
		t.Fatalf("put -new against 412 answer succeeded, want error")
	}
}

func (s *filesStore) atMust(t *testing.T, key string) filesObject {
	t.Helper()
	o, ok := s.at(key)
	if !ok {
		t.Fatalf("expected object %q in store", key)
	}
	return o
}

func (w *filesWorld) tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(p, []byte(w.token), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
