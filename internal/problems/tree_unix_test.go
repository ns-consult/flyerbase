//go:build unix

package problems

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// A pipe that the run put in a file's place would hold up whoever opens it.
func TestTreePipe(t *testing.T) {
	t.Parallel()
	work := t.TempDir()
	writeFiles(t, work, map[string]string{"empty.txt": "", "other.txt": "other"})
	git(t, work, "init", "-q")
	git(t, work, "add", "-A")
	before, err := Checker{}.readTree(context.Background(), work)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(work, "empty.txt")
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(name, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan []string, 1)
	go func() { done <- before.changed(work) }()
	select {
	case got := <-done:
		if !slices.Equal(got, []string{"empty.txt"}) {
			t.Errorf("changed %v", got)
		}
	case <-time.After(10 * time.Second):
		// Let the reader go before the test ends.
		if f, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Error("it read the pipe")
	}
}
