package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `flyerbase rules import` takes a file with ranges, and -min-coverage 100 only one in which all of them are translated.
func TestCutTextImport(t *testing.T) {
	dir := t.TempDir()
	file := func(name, cond string) string {
		p := filepath.Join(dir, name)
		src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n    match /a/{id} {\n" +
			"      allow read: if request.auth != null;\n      allow create: if " + cond + ";\n    }\n  }\n}\n"
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(args ...string) (string, error) {
		var out, says bytes.Buffer
		err := rulesCmd(args, &out, &says)
		return out.String() + says.String(), err
	}
	good, partly, wrong := file("good.rules", "id[0:2] == 'aa'"), file("partly.rules", "id[0:2] in ['aa']"), file("wrong.rules", "id[0:2:1] == 'aa'")
	for i, c := range []struct {
		args []string
		fine bool
		word string
	}{
		{[]string{"-min-coverage", "100", good}, true, "2 allow statements: 2 translated, 0 partial, 0 dropped"},
		{[]string{partly}, true, "| 6 | untranslated |"},
		{[]string{"-min-coverage", "50", partly}, true, "2 allow statements: 1 translated"},
		{[]string{"-min-coverage", "100", partly}, false, "| 6 | untranslated |"},
		{[]string{wrong}, false, "line 6"},
	} {
		to := filepath.Join(dir, "out", string(rune('a'+i)))
		out, err := run(append([]string{"import", "-out", to}, c.args...)...)
		if err != nil {
			out += err.Error()
		}
		if (err == nil) != c.fine || !strings.Contains(out, c.word) {
			t.Errorf("flyerbase rules import %q: %v, want it fine: %v, and %q in\n%s", c.args, err, c.fine, c.word, out)
		}
		if !c.fine {
			continue
		}
		if out, err := run("check", to); err != nil {
			t.Errorf("flyerbase rules check of what %q makes: %v\n%s", c.args, err, out)
		}
	}
}
