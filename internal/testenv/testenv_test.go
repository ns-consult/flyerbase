package testenv

import (
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// ended is a test that notes how it ended instead of ending.
type ended struct {
	testing.TB
	how string
}

func (e *ended) Helper() {}

func (e *ended) Skip(args ...any) {
	e.how = "skipped: " + fmt.Sprint(args...)
	runtime.Goexit()
}

func (e *ended) Fatalf(format string, args ...any) {
	e.how = "failed: " + fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// A test whose service isn't there is skipped on a laptop, and fails in CI.
func TestService(t *testing.T) {
	for _, c := range []struct{ url, noSkip, want string }{
		{"http://there", "", "http://there"},
		{"http://there", "1", "http://there"},
		{"", "", "skipped: FLYERBASE_TEST_X not set"},
		{"", "1", "failed: FLYERBASE_TEST_X not set, and FLYERBASE_TEST_NO_SKIP is: this job doesn't have the service that the test needs"},
	} {
		t.Setenv("FLYERBASE_TEST_X", c.url)
		t.Setenv("FLYERBASE_TEST_NO_SKIP", c.noSkip)
		e, done := &ended{}, make(chan struct{})
		go func() {
			defer close(done)
			e.how = service(e, "FLYERBASE_TEST_X")
		}()
		if <-done; e.how != c.want {
			t.Errorf("at %q, no skip %q: %q, want %q", c.url, c.noSkip, e.how, c.want)
		}
	}
}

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
