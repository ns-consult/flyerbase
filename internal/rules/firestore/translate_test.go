package firestore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func translateFile(t *testing.T, name string) (*Result, *rules.RuleSet, string) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	opts := DefaultOptions()
	opts.Source = name
	res, err := Translate(string(src), opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("translated ruleset does not load: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	return res, rs, dir
}

func TestTranslateLoads(t *testing.T) {
	res, _, _ := translateFile(t, "app.rules")
	if os.Getenv("FS_DUMP") != "" {
		t.Log("\n" + res.Schema + "\n" + res.Policies + "\n" + res.Report.Markdown())
	}
}

func TestRegexToLike(t *testing.T) {
	for re, want := range map[string]string{
		".*@example[.]com": `"*@example.com"`,
		`^admin-.*$`:       `"admin-*"`,
		`.*@example\.com`:  `"*@example.com"`,
		"https?://.*":      `"https://*" "http://*"`,
		"[a-z]+":           "",
		"a|b":              "",
	} {
		pats, ok := regexToLike(re)
		got := strings.Join(pats, " ")
		if want == "" {
			if ok {
				t.Errorf("%q: got %s, want untranslatable", re, got)
			}
			continue
		}
		if got != want {
			t.Errorf("%q: got %s, want %s", re, got, want)
		}
	}
}

func TestSyntaxError(t *testing.T) {
	_, err := Translate("service cloud.firestore {\n match /databases/{d}/documents {\n allow read: if (;\n }\n}", DefaultOptions())
	var se *SyntaxError
	if !errors.As(err, &se) || se.Line != 3 {
		t.Fatalf("err = %v", err)
	}
}

func TestReportsWhatDoesNotTranslate(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /a/{id} {
      allow read: if resource.data.name.lower() == 'x';
      allow write: if request.auth != null && resource.data.score > 1.5;
      allow delete: if request.auth.uid == 'x' || getAfter(/databases/$(database)/documents/a/$(id)).data.ok;
    }
  }
}
service firebase.storage {
  match /b/{bucket}/o { allow read; }
}`, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	r := res.Report
	if r.Allows != 3 || r.Translated != 0 || r.Partial != 1 || r.Dropped != 2 {
		t.Errorf("report = %+v", r)
	}
	if len(r.Issues) != 4 {
		t.Errorf("issues:\n%s", r.Markdown())
	}
}

func TestStringSize(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /msgs/{id} {
      allow create: if request.resource.data.text is string && request.resource.data.text.size() <= 5;
    }
    match /names/{name} {
      allow create: if name.size() <= 3;
    }
  }
}`, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Report.Translated != 2 {
		t.Fatal(res.Report.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err, res.Schema, res.Policies)
	}
	eng := rules.New(rs)
	for path, want := range map[string]bool{"names/abc": true, "names/abcd": false} {
		r, rctx, err := res.Manifest.Request(Op{Path: path, Next: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: guest, Action: "create", Resource: r, Context: rctx})
		if err != nil || d.Allow != want {
			t.Errorf("%s: allow %v, want %v (%v)", path, d.Allow, want, err)
		}
	}
	for text, want := range map[string]bool{"héllo": true, "hello!": false} {
		r, rctx, err := res.Manifest.Request(Op{Path: "msgs/m1", Next: map[string]any{"text": text}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: guest, Action: "create", Resource: r, Context: rctx})
		if err != nil || d.Allow != want {
			t.Errorf("%q: allow %v, want %v (%v)", text, d.Allow, want, err)
		}
	}
}

// Matches nested under {document=**} (collection group rules) apply to the
// documents they match at the top level too.
func TestNestedUnderRecursive(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /{document=**} {
      match /users/{uid} {
        allow read: if request.auth.uid == uid;
      }
    }
  }
}`, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	if res.Report.Translated != 1 || len(res.Report.Issues) != 0 {
		t.Fatal(res.Report.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	for who, want := range map[string]bool{"alice": true, "bob": false} {
		r, rctx, err := res.Manifest.Request(Op{Path: "users/alice", Old: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: user(who, nil), Action: "get", Resource: r, Context: rctx})
		if err != nil || d.Allow != want {
			t.Errorf("%s: allow %v, want %v (%v)", who, d.Allow, want, err)
		}
	}
}

func TestKeysEqualAndOptionalRegex(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /r/{id} {
      allow update: if request.resource.data.keys() == resource.data.keys()
        && request.resource.data.url.matches('https?://.*');
    }
  }
}`, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err, res.Policies)
	}
	eng := rules.New(rs)
	old := map[string]any{"url": "http://a"}
	for i, c := range []struct {
		next map[string]any
		want bool
	}{
		{map[string]any{"url": "https://b"}, true},
		{map[string]any{"url": "http://b"}, true},
		{map[string]any{"url": "ftp://b"}, false},
		{map[string]any{"url": "https://b", "extra": 1}, false},
	} {
		r, rctx, _ := res.Manifest.Request(Op{Path: "r/1", Old: old, Next: c.next})
		d, err := eng.Evaluate(t.Context(), rules.Request{Subject: guest, Action: "update", Resource: r, Context: rctx})
		if err != nil || d.Allow != c.want {
			t.Errorf("case %d: allow %v, want %v (%v)", i, d.Allow, c.want, err)
		}
	}
}

// Statements on one line share the line and type their policies' ids are
// made of, and are numbered from the second on.
func TestAllowsOnOneLine(t *testing.T) {
	res, err := Translate(`rules_version = '2';
service cloud.firestore { match /databases/{database}/documents { match /posts/{id} {
  allow get; allow list: if request.auth != null; allow create: if request.resource.data.title is string; allow delete: if request.auth.uid == "root";
  allow update: if false || request.auth != null;
} match /notes/{id} { allow get; allow list; allow delete; } } }`, DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, l := range strings.Split(res.Policies, "\n") {
		if id, ok := strings.CutPrefix(l, `@id("fs-L`); ok {
			ids = append(ids, strings.TrimSuffix(id, `")`))
		}
	}
	want := "3-Posts 3-Posts-2 3-Posts-3 3-Posts-4 4-Posts 5-Notes 5-Notes-2 5-Notes-3"
	if got := strings.Join(ids, " "); got != want {
		t.Errorf("ids %s, want %s", got, want)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := rules.LoadDir(dir); err != nil {
		t.Fatalf("translated ruleset does not load: %v\n%s", err, res.Policies)
	}
}
