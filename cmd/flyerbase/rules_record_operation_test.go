package main

import (
	"regexp"
	"strings"
	"testing"
)

// An empty JSON key is not a write operation. Validate the entire file before
// asking the emulator about even the first, valid case.
func TestRecordFirestoreMissingOperation(t *testing.T) {
	e := newRecordEmulator(t)
	cases := "{\"id\":\"first\",\"get\":\"books/a\"}\n# malformed next case\n" +
		`{"id":"second","writes":[{"":"books/b","data":{"title":"Test"}}]}` + "\n"
	file, out, rules := recordFiles(t, cases, "service cloud.firestore {}")
	err := recordRun(t, "-cases", file, "-out", out, "-emulator", e.url, rules)
	if err == nil || !regexp.MustCompile(`(^|[^0-9])3([^0-9]|$)`).MatchString(strings.ReplaceAll(err.Error(), file, "")) {
		t.Errorf("want an error naming line 3 for a missing operation, got %v", err)
	}
	if e.requests != 0 {
		t.Errorf("expected no requests for an invalid file, got %d", e.requests)
	}
}
