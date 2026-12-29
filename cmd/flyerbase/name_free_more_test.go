package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// put -new says that the name is taken when it is, and only then: any other
// refusal is told as it is without -new.
func TestNameFreeCLISaysWhy(t *testing.T) {
	w := newFilesWorld(t)
	file := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(file, []byte("report "+filesWord("r")), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "reports/" + filesWord("doc-") + ".pdf"
	taken := func(err error) bool {
		s := strings.ToLower(strings.ReplaceAll(err.Error(), name, "NAME"))
		return strings.Contains(s, "exist") || strings.Contains(s, "already") || strings.Contains(s, "taken")
	}
	w.fine("put", "-new", w.bucket, name, file)
	if _, err := w.ask("put", "-new", w.bucket, name, file); err == nil || !taken(err) || !strings.Contains(err.Error(), name) {
		t.Errorf("put -new on a taken name: %v, want an error that names %s and says that it is taken", err, name)
	}
	// The flag can be switched off, and then it is as if it weren't there.
	w.requests()
	w.fine("put", "-new=false", w.bucket, name, file)
	for _, r := range w.requests() {
		if vs := r.Header.Values("If-None-Match"); len(vs) != 0 {
			t.Errorf("put -new=false sends If-None-Match %q", vs)
		}
	}
	for status, body := range map[int]string{
		http.StatusForbidden:             `{"error":"permission denied"}`,
		http.StatusRequestEntityTooLarge: `{"error":"too large: 9 bytes, limit 5"}`,
		http.StatusBadRequest:            `{"error":"bad request: no such place"}`,
		http.StatusInternalServerError:   `{"error":"internal error"}`,
	} {
		w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPut {
				return false
			}
			filesAnswer(rw, status, body)
			return true
		})
		with, errNew := w.ask("put", "-new", w.bucket, name, file)
		without, err := w.ask("put", w.bucket, name, file)
		if errNew == nil || err == nil || errNew.Error() != err.Error() || with != without || taken(errNew) {
			t.Errorf("put -new, answered with %d: %v, and without -new: %v, want the same", status, errNew, err)
		}
	}
	w.instead(nil)
	if !strings.Contains(storageUsage, "-new") {
		t.Errorf("the usage of flyerbase storage doesn't name -new")
	}
}
