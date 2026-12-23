package firestore

import (
	"errors"
	"os"
	"path/filepath"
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
		"[a-z]+":           "",
		"a|b":              "",
	} {
		got, ok := regexToLike(re)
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
      allow read: if resource.data.name.size() < 20;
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
