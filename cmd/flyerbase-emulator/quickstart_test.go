package main

import (
	"bufio"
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
