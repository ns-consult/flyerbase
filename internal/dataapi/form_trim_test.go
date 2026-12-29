package dataapi

import (
	"fmt"
	"testing"
)

// TestFormTrimCutsUpToTheSpace checks which characters trim() cuts off. Firestore's
// cuts off every character up to U+0020 and nothing else, as its emulator answers: no
// other Unicode white space, and the control characters too.
func TestFormTrimCutsUpToTheSpace(t *testing.T) {
	const f, word = "word", "ok"
	imp := formLoadRules(t,
		fmt.Sprintf("match /tcut/{id} { allow create: if request.resource.data.%s.trim() == '%s'; }", f, word),
		fmt.Sprintf("match /tsize/{id} { allow create: if request.resource.data.%s.trim().size() == %d; }", f, len(word)),
		fmt.Sprintf("match /tform/{id} { allow create: if request.resource.data.%s.trim().matches('%s'); }", f, word),
	)
	imp.requireTranslated(t)
	ask := func(coll, val string) bool {
		return imp.ask(t, FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: coll + "/1", Data: map[string]any{f: val}}}})
	}
	for _, tc := range []struct {
		cut   bool
		chars []rune
	}{
		{true, []rune{0x00, 0x01, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x1c, 0x1d, 0x1e, 0x1f, 0x20}},
		{false, []rune{0x7f, 0x85, 0xa0, 0x1680, 0x180e, 0x2000, 0x2003, 0x200b, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff}},
	} {
		for _, c := range tc.chars {
			for _, coll := range []string{"tcut", "tsize", "tform"} {
				for where, val := range map[string]string{"before": string(c) + word, "after": word + string(c), "around": string(c) + word + string(c)} {
					if got := ask(coll, val); got != tc.cut {
						t.Errorf("%s, U+%04X %s the word: got %v, want %v", coll, c, where, got, tc.cut)
					}
				}
			}
		}
	}
	if ask("tcut", " \u00a0"+word+" ") {
		t.Error("a no-break space behind a space was cut off")
	}
}
