package testenv

import (
	"regexp"
	"strings"
	"testing"
)

// Tests side by side whose names begin alike each get a schema of their own.
func TestSchemaName(t *testing.T) {
	const test = "TestAgreedMeetsAnother/a_person_turns_the_change_down"
	name := regexp.MustCompile(`^t_testagreedmeetsanotherapersont_[a-z0-9]+$`)
	had := map[string]bool{}
	for range 100_000 {
		s := schemaName(test)
		if had[s] || len(s) > 63 || !name.MatchString(s) {
			t.Fatalf("after %d others a schema is called %s", len(had), s)
		}
		had[s] = true
	}
	if s := schemaName("Test/ä b"); !strings.HasPrefix(s, "t_testb_") {
		t.Errorf("a schema is called %s", s)
	}
}
