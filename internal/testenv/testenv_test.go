package testenv

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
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

// A program can listen where FreeAddr says, and no system gives that port to
// somebody who asks for any free one: Linux begins at 32768, macOS and Windows
// at 49152, and gVisor at 16000.
func TestFreeAddr(t *testing.T) {
	for range 50 {
		addr := FreeAddr(t)
		host, p, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatal(err)
		}
		if port, err := strconv.Atoi(p); err != nil || host != "127.0.0.1" || port < 1024 || port >= 16000 {
			t.Errorf("FreeAddr is %s, want a port of 127.0.0.1 from 1024 to 15999", addr)
		}
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		// Taken now, so it isn't given again.
		defer func() { _ = l.Close() }()
	}
}

// Two tests that ask at the same time, each in a program of its own, don't get
// the same port before either listens there. When a test ends, its port is free.
func TestFreeAddrIsMarked(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	var port string
	t.Run("one", func(t *testing.T) {
		_, port, _ = net.SplitHostPort(FreeAddr(t))
		if _, ok := mark(port); ok {
			t.Errorf("port %s is given to two tests", port)
		}
	})
	free, ok := mark(port)
	if !ok {
		t.Fatalf("port %s is still taken after its test", port)
	}
	// Left by a test that was killed.
	name := filepath.Join(os.TempDir(), "flyerbase-test-ports", port)
	long := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(name, long, long); err != nil {
		t.Fatal(err)
	}
	if _, ok := mark(port); !ok {
		t.Errorf("port %s is taken for good", port)
	}
	free()
	// Nowhere to write a mark.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "file"))
	if err := os.WriteFile(os.TempDir(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if FreeAddr(t) == "" {
		t.Error("no address without marks")
	}
}
