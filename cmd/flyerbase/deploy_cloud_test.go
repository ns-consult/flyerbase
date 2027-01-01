package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDeployToTheHostedFlyerbase(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		".flyerbase/key": "k1\n", ".flyerbase/base": "v1\n", "app/index.html": "mine", "app/js/a.js": "a", "app/old.js": "o",
		"app/.env": "SECRET=1", "app/.git/config": "x", "rules/types.json": "{}", "notes.txt": "n",
	} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, text, file)
	}
	var answer cloudAnswer
	status := http.StatusOK
	sent := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/api/app" || r.Header.Get("Authorization") != "Bearer k1" {
			t.Errorf("%s %s %q", r.Method, r.URL, r.Header.Get("Authorization"))
		}
		clear(sent)
		in, err := r.MultipartReader()
		for err == nil {
			p, perr := in.NextPart()
			if err = perr; err == nil {
				b, _ := io.ReadAll(p)
				sent[p.FormName()] = string(b)
			}
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	t.Setenv("FLYERBASE_KEY", "")
	run := func(a cloudAnswer, pull bool) (string, error) {
		t.Helper()
		answer = a
		var out strings.Builder
		err := toCloud(t.Context(), dir, srv.URL, pull, "", "", &out)
		return out.String(), err
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return string(b)
	}

	out, err := run(cloudAnswer{Address: "https://x--beta.example", Beta: true, Base: "v2", Changed: map[string][]byte{"app/new/b.js": []byte("b")}, Removed: []string{"app/old.js"}}, false)
	if err != nil || !strings.Contains(out, "on beta: https://x--beta.example") || !strings.Contains(out, "app/new/b.js") {
		t.Fatalf("%q, %v", out, err)
	}
	if got := slices.Sorted(maps.Keys(sent)); !slices.Equal(got, []string{"app/index.html", "app/js/a.js", "app/old.js", "base", "faults", "parts", "rules/types.json"}) || sent["base"] != "v1" || sent["app/index.html"] != "mine" {
		t.Fatalf("sent %q", sent)
	}
	if read("app/new/b.js") != "b" || read("app/old.js") != "" || read(".flyerbase/base") != "v2\n" {
		t.Fatal("the folder isn't what is online")
	}
	_, err = run(cloudAnswer{Base: "v3", Changed: map[string][]byte{"app/index.html": []byte("<<<<<<< both")}, Conflicts: []string{"app/index.html"}}, false)
	if err == nil || !strings.Contains(err.Error(), "nothing went online") || read("app/index.html") != "<<<<<<< both" || read(".flyerbase/base") != "v3\n" {
		t.Fatalf("%v, %q", err, read("app/index.html"))
	}
	if out, err = run(cloudAnswer{Base: "v3"}, true); err != nil || sent["pull"] != "yes" || !strings.Contains(out, "not online yet") {
		t.Fatalf("%q, %v, %q", out, err, sent)
	}
	// An answer can't write anywhere else, nor what it says before that.
	outside := filepath.Join(t.TempDir(), "there")
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "app", "link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../evil", "app/../../evil", "notes.txt", ".flyerbase/key", "app/.git/hooks/x", "/etc/evil", "app/link/there", "app/link"} {
		if _, err := run(cloudAnswer{Base: "v9", Changed: map[string][]byte{name: []byte("x")}}, false); err == nil || read(".flyerbase/base") != "v3\n" {
			t.Errorf("%s: %v, %q", name, err, read(".flyerbase/base"))
		}
	}
	if _, err := run(cloudAnswer{Base: "v9", Changed: map[string][]byte{"app/link/there": []byte("x")}}, false); err == nil || !strings.Contains(err.Error(), "app/link is a link") {
		t.Errorf("below a link: %v", err)
	}
	if _, err := os.Stat(outside); err == nil || read("notes.txt") != "n" || read(".flyerbase/key") != "k1\n" {
		t.Fatal("it wrote outside the app")
	}
	status = http.StatusBadRequest
	if _, err := run(cloudAnswer{Error: "app/index.html is missing."}, false); err == nil || err.Error() != "app/index.html is missing." {
		t.Fatal(err)
	}
	if err := toCloud(t.Context(), dir, "http://cloud.example", false, "", "", io.Discard); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatal(err)
	}
	if !isCloudFolder(dir) || isCloudFolder(t.TempDir()) {
		t.Fatal("isCloudFolder")
	}
}

// A folder of flyerbase projects join says where it belongs, and its own key goes there.
func TestDeployToAnOpenProject(t *testing.T) {
	dir := t.TempDir()
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got["key"] = r.Header.Get("Authorization")
		for _, f := range []string{"task", "note", "faults"} {
			got[f] = r.FormValue(f)
		}
		_ = json.NewEncoder(w).Encode(cloudAnswer{Address: "https://x", Beta: true, Base: "v2", Done: got["task"]})
	}))
	defer srv.Close()
	for name, text := range map[string]string{".flyerbase/key": "codex.k1", ".flyerbase/url": srv.URL + "\n", "app/index.html": "x", "rules/types.json": "{}"} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		write(t, text, file)
	}
	t.Setenv("FLYERBASE_KEY", "of the hosted one")
	var out strings.Builder
	if err := toCloud(t.Context(), dir, "", false, "filter", "It filters", &out); err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"key": "Bearer codex.k1", "task": "filter", "note": "It filters", "faults": "yes"}; !maps.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if !strings.Contains(out.String(), "done: filter") {
		t.Errorf("says %q", out.String())
	}
}
