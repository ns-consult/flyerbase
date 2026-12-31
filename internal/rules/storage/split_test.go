package storage

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// The parts are what Google's own rules runtime, the one in the Storage emulator, gives.
func TestSplitAsFirebase(t *testing.T) {
	for _, c := range []struct {
		text, sep string
		want      []string
	}{
		{"a.b", `[.]`, []string{"a", "b"}},
		{"a.", `[.]`, []string{"a"}},
		{"a..", `[.]`, []string{"a"}},
		{"a..b", `[.]`, []string{"a", "", "b"}},
		{".", `[.]`, []string{}},
		{".a", `[.]`, []string{"", "a"}},
		{"...", `[.]`, []string{}},
		{"", `[.]`, []string{}},
		{"a", `[.]`, []string{"a"}},
		{"--", `-`, []string{}},
		{"-a-", `-`, []string{"", "a"}},
		{"a/b/", `/`, []string{"a", "b"}},
		{"", `/`, []string{}},
		{"", `x*`, []string{}},
		{"a.", ``, []string{"", "a", "."}},
		{"jö", ``, []string{"", "j", "ö"}},
		{"--", ``, []string{"", "-", "-"}},
		{"", ``, []string{}},
		{"axb", `x*`, []string{"", "a", "", "b"}},
		{"xxa", `x*`, []string{"", "", "a"}},
		{"bax", `x*`, []string{"", "b", "a"}},
		{"x", `x*`, []string{}},
		{"aXbX", `X|`, []string{"", "a", "", "b"}},
		{"aXbX", `|`, []string{"", "a", "X", "b", "X"}},
		{"a-b", `-?`, []string{"", "a", "", "b"}},
		{"a..b", `[.]*`, []string{"", "a", "", "b"}},
		{"aab", `(a)`, []string{"", "", "b"}},
		{"a b  ", `\s+`, []string{"a", "b"}},
		{"axb", `(x|)`, []string{"", "a", "", "b"}},
		{"a.b", `^a`, []string{"", ".b"}},
		{"a..b", `\.+`, []string{"a", "b"}},
		{"xxa", `x+?`, []string{"", "", "a"}},
		{"ab", `a*?`, []string{"", "a", "b"}},
		{"aab", `(ab|a|)`, []string{}},
	} {
		got, err := splitText(c.text, c.sep)
		if err != nil {
			t.Errorf("%q split at %q: %v", c.text, c.sep, err)
			continue
		}
		parts := []string{}
		for _, p := range got.([]any) {
			parts = append(parts, p.(string))
		}
		if !slices.Equal(parts, c.want) {
			t.Errorf("%q split at %q = %q, want %q", c.text, c.sep, parts, c.want)
		}
	}
	// Firebase cuts an emoji in two here, which no text can be.
	if got, err := splitText("a😀", ""); err == nil {
		t.Errorf("an emoji was split into %q", got)
	}
	if got, err := splitText("a😀.b", "[.]"); err != nil || len(got.([]any)) != 2 {
		t.Errorf("a text with an emoji: %q, %v", got, err)
	}
}

func TestLetterCaseAsFirebase(t *testing.T) {
	for _, c := range []struct{ text, lower, upper string }{
		{"aZ az AZ@[`{", "az az az@[`{", "AZ AZ AZ@[`{"},
		{"Café", "café", "CAFé"}, {"ÉCOLE", "École", "ÉCOLE"}, {"Straße", "straße", "STRAßE"}, {"ẞ", "ẞ", "ẞ"},
		{"İıſ\u212a", "İıſ\u212a", "İıſ\u212a"}, {"ΑΣας", "ΑΣας", "ΑΣας"}, {"Привет", "Привет", "Привет"}, {"ǅ", "ǅ", "ǅ"}, {"", "", ""},
	} {
		if got, _ := lowerText(c.text); got != c.lower {
			t.Errorf("lower() of %q = %q, want %q", c.text, got, c.lower)
		}
		if got, _ := upperText(c.text); got != c.upper {
			t.Errorf("upper() of %q = %q, want %q", c.text, got, c.upper)
		}
	}
}

// importOne gives a function that says whether the caller's claim v passes the condition.
func importOne(t *testing.T, condition string) (pass func(v string) bool, report string) {
	t.Helper()
	f, err := firestore.Parse("rules_version = '2';\nservice firebase.storage { match /b/{bucket}/o { match /{file} { allow get: if " + condition + "; } } }\n")
	if err != nil {
		t.Fatal(err)
	}
	res, err := TranslateFile(f, firestore.Options{Source: "storage.rules"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	m, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return func(v string) bool {
		return len(m.Matches(Request{Bucket: "b", Name: v, Auth: map[string]any{"uid": "u", "token": map[string]any{"v": v}}, Time: time.Now()})) > 0
	}, res.Report.Markdown()
}

// A part that is missing lets nobody in, whatever is asked of it. A name with a
// dot at its end has no part behind the dot.
func TestAnEmptyPartAtTheEndIsMissing(t *testing.T) {
	for condition, want := range map[string]string{
		"file.split('[.]')[1] != 'exe'":                       "a.b a..b .a",
		"!(file.split('[.]')[1] == 'exe')":                    "a.b a..b .a",
		"file.split('[.]')[1] == ''":                          "a..b",
		"file.split('[.]').size() == 2":                       "a.b .a",
		"file.split('[.]').size() == 1":                       "a a.",
		"file.split('[.]').size() == 0":                       ".",
		"request.auth.token.v.lower().split('[.]')[1] == 'b'": "a.b a.B",
	} {
		pass, report := importOne(t, condition)
		var got []string
		for _, name := range []string{"a", "a.", "a.b", "a.B", "a.exe", "a..b", ".a", "."} {
			if pass(name) {
				got = append(got, name)
			}
		}
		// a.B is another name for all but the last condition.
		if !strings.Contains(condition, "lower") {
			got = slices.DeleteFunc(got, func(n string) bool { return n == "a.B" || n == "a.exe" })
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s lets in %q, want %q\n%s", condition, got, want, report)
		}
	}
}

// Where a separator that fits the empty text fits depends on the text around it, so it is left out and named.
func TestSplitAtAPlaceIsReported(t *testing.T) {
	for sep, translated := range map[string]bool{
		`^`: false, `$`: false, `\\b`: false, `(?m)^`: false, `x*$`: false, `(^|x)`: false, `\\B`: false,
		`^a`: true, `b$`: true, `\\bb`: true, `x*`: true, `x|y`: true, `(x|)`: true, `x{0,2}`: true, `(x*)+`: true,
	} {
		pass, report := importOne(t, "file.split('"+sep+"').size() >= 0")
		if pass("ab") != translated || strings.Contains(report, "split()") == translated {
			t.Errorf("split at %s: translated %v, want %v\n%s", sep, pass("ab"), translated, report)
		}
	}
}
