package hosting

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalIgnores(t *testing.T) {
	dir, config := t.TempDir(), filepath.Join(t.TempDir(), "firebase.json")
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"index.html", "drafts/next.html", "about", "about.html", "404.html"} {
		write(filepath.Join(dir, f), "this is "+f)
	}
	// The config itself is in the directory in many projects.
	write(filepath.Join(dir, "firebase.json"), "{}")
	// A file that is left out may be larger than a deploy takes.
	write(filepath.Join(dir, "drafts/film"), "")
	if err := os.Truncate(filepath.Join(dir, "drafts/film"), MaxFile+1); err != nil {
		t.Fatal(err)
	}

	write(config, `{"hosting": {"ignore": ["firebase.json", "drafts/**", "about"],
		"rewrites": [{"source": "/soon", "destination": "/drafts/next.html"}]}}`)
	l, err := NewLocal(dir, config)
	if err != nil || l.Ignored != 4 {
		t.Fatalf("got %+v, %v, want 4 files left out", l, err)
	}
	ask := func(path string, status int, want string) {
		t.Helper()
		w := httptest.NewRecorder()
		l.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != status || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %q, want %d %q", path, w.Code, w.Body, status, want)
		}
	}
	ask("/", 200, "this is index.html")
	ask("/drafts/next", 404, "this is 404.html")
	ask("/drafts/next.html", 404, "this is 404.html")
	ask("/drafts/film", 404, "this is 404.html")
	ask("/firebase.json", 404, "this is 404.html")
	ask("/soon", 404, "this is 404.html")
	ask("/about", 200, "this is about.html") // the next name that a deploy has

	// A change to the list shows at once, as the rest of the config does.
	write(config, `{"hosting": {"ignore": ["404.html"]}}`)
	ask("/drafts/next", 200, "this is drafts/next.html")
	ask("/about", 200, "this is about")
	ask("/none", 404, "not found")
	write(config, `{"hosting": {"ignore": ["!404.html"]}}`)
	ask("/", 500, "a deploy would refuse this site now")
	if _, err := NewLocal(dir, config); err == nil {
		t.Error("a pattern that can't be followed should be an error at the start")
	}
}
