package hosting

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var ignoreFiles = []string{
	"index.html", "app.js.map", "js/app.js.map", "drafts/a.html", "drafts/sub/b.html", "x/drafts/c.html",
	"firebase.json", "x/firebase.json", "node_modules/a/i.js", "x/node_modules/i.js", "x/a[1].js", "#a",
}

func ignoring(t *testing.T, list string) (*Ignore, error) {
	t.Helper()
	return ParseIgnore([]byte(`{"hosting": {"ignore": ` + list + `}}`))
}

func TestIgnore(t *testing.T) {
	// What is left out, by pattern. Firebase's own matcher (glob 14, as in
	// firebase-tools 16.0.1) says the same, but for the last group.
	for pattern, want := range map[string][]string{
		"firebase.json":         {"firebase.json"},
		"*.map":                 {"app.js.map"},
		"**/*.map":              {"app.js.map", "js/app.js.map"},
		"drafts/*":              {"drafts/a.html"},
		"drafts/**":             {"drafts/a.html", "drafts/sub/b.html"},
		"./drafts/**":           {"drafts/a.html", "drafts/sub/b.html"},
		"**/drafts/**":          {"drafts/a.html", "drafts/sub/b.html", "x/drafts/c.html"},
		"**/node_modules/**":    {"node_modules/a/i.js", "x/node_modules/i.js"},
		"x/**/i.js":             {"x/node_modules/i.js"},
		"{firebase.json,*.map}": {"app.js.map", "firebase.json"},
		"{js,x/{drafts,no}}/**": {"js/app.js.map", "x/drafts/c.html"},
		"*.@(map|html)":         {"app.js.map", "index.html"},
		"index.html/**":         {"index.html"},
		"[i]*":                  {"index.html"},
		"[!a-h]*":               {"#a", "index.html"},
		"?????.html":            {"index.html"},
		`x/a\[1\].js`:           {"x/a[1].js"},
		"#a":                    {"#a"},
		"INDEX.html":            nil,
		"*":                     {"#a", "app.js.map", "firebase.json", "index.html"},
		"drafts":                {"drafts/a.html", "drafts/sub/b.html"},
		"drafts/":               {"drafts/a.html", "drafts/sub/b.html"},
		"/drafts/**":            {"drafts/a.html", "drafts/sub/b.html"},
		"drafts/**/":            {"drafts/a.html", "drafts/sub/b.html"},
		"**/{drafts,js}":        {"drafts/a.html", "drafts/sub/b.html", "js/app.js.map", "x/drafts/c.html"},
		"index.html/":           nil,
	} {
		quoted, _ := json.Marshal([]string{pattern})
		ig, err := ignoring(t, string(quoted))
		if err != nil {
			t.Errorf("%q: %v", pattern, err)
			continue
		}
		var got []string
		for _, f := range ignoreFiles {
			if ig.match("/" + f) {
				got = append(got, f)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q leaves out %q, want %q", pattern, got, want)
		}
	}
}

func TestIgnoreRefuses(t *testing.T) {
	many, _ := json.Marshal([]string{strings.Repeat("{a,b}", 11)})
	for _, list := range []string{
		`"drafts"`, `[1]`, `{}`, `[""]`, `[null]`, `["/"]`, `["!a"]`, `["!(a).js"]`, `["+(a)"]`, `["*(a)"]`, `["?(a)"]`, `["@(a"]`,
		`["@(a|@(b))"]`, `["@(a/b)"]`, `["{a"]`, `["a}"]`, `["{a}"]`, `["{1..3}"]`, `["../a"]`, `["a//b"]`, `["a/./b"]`,
		`["[a"]`, `["[]"]`, `["[z-a]"]`, `["[[:alpha:]]"]`, `["a\\"]`, `["ok", "!a"]`, string(many),
	} {
		if _, err := ignoring(t, list); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want an ErrInvalid", list, err)
		}
	}
}

func TestIgnoreDefaults(t *testing.T) {
	for _, c := range []struct {
		config string
		want   bool // node_modules and firebase.json stay back
	}{
		{`{"hosting": {"public": "dist"}}`, true},
		{`{"hosting": {"ignore": null}}`, true},
		{`{"hosting": {"ignore": []}}`, false},
		{`{"rewrites": []}`, false}, // a config of our own
	} {
		ig, err := ParseIgnore([]byte(c.config))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"/firebase.json", "/x/node_modules/i.js"} {
			if got := ig.match(p); got != c.want {
				t.Errorf("%s: %s left out: %v, want %v", c.config, p, got, c.want)
			}
		}
		if ig.match("/index.html") {
			t.Errorf("%s leaves out /index.html", c.config)
		}
	}
}

func TestScanIgnoring(t *testing.T) {
	dir := t.TempDir()
	for _, f := range append([]string{".hidden"}, ignoreFiles...) {
		p := filepath.Join(dir, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A file that is left out may be larger than a release takes.
	if err := os.Truncate(filepath.Join(dir, "drafts/a.html"), MaxFile+1); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Scan(dir); err == nil {
		t.Fatal("the large file should be refused if nothing is left out")
	}
	ig, err := ignoring(t, `["drafts/**", "**/.*"]`)
	if err != nil {
		t.Fatal(err)
	}
	m, local, n, err := ScanIgnoring(dir, ig)
	if err != nil || n != 2 || len(m.Files) != len(ignoreFiles)-2 || len(local) != len(m.Files) {
		t.Fatalf("got %d files, %d left out, %v", len(m.Files), n, err)
	}
	if _, ok := m.Files["/drafts/sub/b.html"]; ok {
		t.Fatal("an ignored file is in the release")
	}
	if ig, err = ignoring(t, `["**"]`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ScanIgnoring(dir, ig); err == nil || !strings.Contains(err.Error(), "ignore list") {
		t.Fatalf("with every file left out: %v", err)
	}
}
