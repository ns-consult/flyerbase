package firestoreapi_test

import (
	"fmt"
	"testing"
)

// A listener that is refused doesn't tell whether the document is there, also
// not by the words of the refusal.
func TestRefusedListenerDoesNotTellWhetherTheDocumentIsThere(t *testing.T) {
	covered, uncovered, own := missingDocRandID(), missingDocRandID(), missingDocRandID()
	s := newMissingDocStack(t, missingDocStackOpts{rulesLines: []string{
		fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.open == true; }`, covered),
		fmt.Sprintf(`match /%s/{id} { allow read: if request.auth.uid == id; }`, own),
	}})
	for name, tok := range map[string]string{"guest": "", "user": missingDocUserJWT(missingDocRandID(), nil)} {
		for _, parent := range []string{covered, own, uncovered, covered + "/a/" + uncovered} {
			there, missing := parent+"/"+missingDocRandID(), parent+"/"+missingDocRandID()
			s.serverPut(there, map[string]any{"open": false})
			words := func(path string) string {
				w := s.openGRPC(t, tok)
				defer w.cancel()
				w.addDoc(1, path, nil)
				rs := w.until(missingDocIsCurrentOrRemove(1))
				missingDocAssertDenied(t, name+" "+path, 1, rs)
				return rs[len(rs)-1].GetTargetChange().GetCause().GetMessage()
			}
			if a, b := words(there), words(missing); a != b {
				t.Errorf("%s: a document that is there is refused with %q, one that is missing with %q", name, a, b)
			}
		}
	}
}
