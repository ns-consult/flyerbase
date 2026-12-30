package dataapi

import (
	"net/http"
	"testing"
)

// TestFractionsGetAfterTypes checks that getAfter() tells a whole number
// saved as a double from an int, as Firestore does for the document a write
// leaves behind. 5 saved as a double is a float, not an int.
func TestFractionsGetAfterTypes(t *testing.T) {
	h := newFractionsHarness(t, `    match /docs/{id} {
      allow create: if getAfter(/databases/$(database)/documents/docs/$(id)).data.x is float;
    }`)
	h.requireFullTranslation()

	st, said := h.batchCreate("", "docs/dbl", `{"x":5}`, map[string]string{"x": "double"})
	if st != http.StatusOK {
		t.Errorf("create 5 saved as double, getAfter is float: HTTP %d %s, want 200", st, said)
	}
	st, said = h.batchCreate("", "docs/integer", `{"x":5}`, nil)
	if st != http.StatusForbidden {
		t.Errorf("create 5 saved as int, getAfter is float: HTTP %d %s, want 403", st, said)
	}

	h.use(`    match /docs/{id} {
      allow create: if getAfter(/databases/$(database)/documents/docs/$(id)).data.x is int;
    }`)
	h.requireFullTranslation()

	st, said = h.batchCreate("", "docs/dbl2", `{"x":5}`, map[string]string{"x": "double"})
	if st != http.StatusForbidden {
		t.Errorf("create 5 saved as double, getAfter is int: HTTP %d %s, want 403", st, said)
	}
	st, said = h.batchCreate("", "docs/int2", `{"x":5}`, nil)
	if st != http.StatusOK {
		t.Errorf("create 5 saved as int, getAfter is int: HTTP %d %s, want 200", st, said)
	}
}
