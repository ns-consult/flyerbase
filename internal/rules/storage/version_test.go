package storage

import (
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Firebase refuses every listing in a file that isn't of version 2, whatever its rules say.
func TestListingNeedsVersion2(t *testing.T) {
	const body = `service firebase.storage {
  match /b/{bucket}/o {
    match /read/{f} { allow read; }
    match /list/{f} { allow list: if true; }
    match /both/{f} { allow get, list, delete; }
    match /no/{f} { allow list: if false; }
    match /get/{f} { allow get; }
  }
}
`
	for version, listings := range map[string]bool{"": false, "rules_version = '1'; ": false, "rules_version = '2'; ": true} {
		f, err := firestore.Parse(version + body)
		if err != nil {
			t.Fatal(err)
		}
		res, err := TranslateFile(f, firestore.Options{Source: "storage.rules"})
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(res.Policies, `Action::"get"`); n != 3 {
			t.Errorf("%q: %d policies allow get, want 3", version, n)
		}
		if n := strings.Count(res.Policies, `Action::"delete"`); n != 1 {
			t.Errorf("%q: %d policies allow delete, want 1", version, n)
		}
		lists, lines := 0, []int(nil)
		if listings {
			lists = 3
		} else {
			lines = []int{3, 4, 5}
		}
		if n := strings.Count(res.Policies, `Action::"list"`); n != lists {
			t.Errorf("%q: %d policies allow list, want %d", version, n, lists)
		}
		if r := res.Report; r.Allows != 5 || r.Translated != 5 {
			t.Errorf("%q: %+v", version, r)
		}
		var said []int
		for _, is := range res.Report.Issues {
			said = append(said, is.Line)
			if !strings.Contains(is.Msg, "rules_version") {
				t.Errorf("%q: line %d says %q", version, is.Line, is.Msg)
			}
		}
		if len(said) != len(lines) {
			t.Errorf("%q: the report names the lines %v, want %v", version, said, lines)
			continue
		}
		for i := range said {
			if said[i] != lines[i] {
				t.Errorf("%q: the report names the lines %v, want %v", version, said, lines)
				break
			}
		}
	}
}
