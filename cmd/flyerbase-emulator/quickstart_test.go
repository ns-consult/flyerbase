package main

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestQuickstart runs docs/quickstart.md's first steps: the emulator with
// no -pg (so its own Postgres) and the quickstart rules, then the Go
// example against it.
func TestQuickstart(t *testing.T) {
	if testing.Short() {
		t.Skip("downloads Postgres")
	}
	if os.Geteuid() == 0 {
		t.Skip("Postgres refuses to run as root")
	}
	// Postgres comes from there. Without a network, as in the pods that check
	// hand-ins, that says nothing about the emulator. CI always has one.
	if err := askMavenCentral(t.Context()); err != nil && os.Getenv("CI") == "" {
		t.Skipf("can't download Postgres: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "flyerbase-emulator")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "-addr", "127.0.0.1:0", "-rules", "../../examples/quickstart/rules", "-types", "notes=Note")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Signal(os.Interrupt); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		defer close(line)
		s := bufio.NewScanner(out)
		if s.Scan() {
			line <- s.Text()
		}
	}()
	var base string
	select {
	case base = <-line:
		if base == "" {
			t.Fatal("the emulator stopped before it was ready: its log above says why")
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("emulator did not start")
	}

	run := exec.Command("go", "run", "../../examples/quickstart/go", "-url", base)
	got, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("quickstart: %v\n%s", err, got)
	}
	for _, want := range []string{"alice has 1 notes", "bob reading it: 403", "bob reads: Buy milk"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("quickstart output lacks %q:\n%s", want, got)
		}
	}
}

// askMavenCentral is an error if nobody answers there. Any answer is one, also
// that it has been asked too often.
func askMavenCentral(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://repo1.maven.org/maven2/", nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}
