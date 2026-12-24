package testenv

import (
	"fmt"
	"runtime"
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
