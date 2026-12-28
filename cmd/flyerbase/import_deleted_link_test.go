package main

import (
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// Reimport a person whose record and provider account are already up to date.
// If the importer tries to write the same link, the person is deleted just
// before that write reaches the server. A solution that skips the write is
// fine too. In either case the next person must be imported.
func TestImportDeletedPeopleUnchangedDuringLink(t *testing.T) {
	w := newDeletedPeople(t)
	first := exported{"localId": "ana", "displayName": "Ana"}
	w.imported(w.file(first), "-json")
	link := subject.AuthLink(w.project, w.env, importTokens+w.firebase, "ana")
	var once sync.Once
	url := deletedLine(t, w.url, func(subj string) {
		if subj == link {
			once.Do(func() { w.remove("ana") })
		}
	})
	file := w.file(first, exported{"localId": "bea"})
	out, err := w.runAt(url, "import", file, "-firebase-project="+w.firebase, "-json")
	if err != nil {
		t.Fatalf("an unchanged person's deletion stopped the import: %v, %s", err, out)
	}
	s := w.saysDeleted(out)
	if len(s.Created) != 1 || s.Created[0] != "bea" {
		t.Fatalf("expected the next person to be created: %s", out)
	}
}
