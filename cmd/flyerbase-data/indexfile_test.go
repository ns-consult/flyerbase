package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A changed index file is read without a restart, and one that can't be read leaves the
// last list in use.
func TestWatchIndexes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "indexes.json")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	list := func(field string) string {
		return `{"indexes":[{"collectionGroup":"p","fields":[{"fieldPath":"s"},{"fieldPath":"` + field + `"}]}]}`
	}
	if _, err := watchIndexes(t.Context(), file, time.Millisecond); err == nil {
		t.Error("a file that isn't there")
	}
	write("{")
	if _, err := watchIndexes(t.Context(), file, time.Millisecond); err == nil {
		t.Error("a file that isn't JSON")
	}
	write(list("a"))
	conf, err := watchIndexes(t.Context(), file, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	declared := declaredIndexes(conf)
	is := func(want string) bool {
		ixs := declared()
		return len(ixs) == 1 && ixs[0].Fields[1].Field == want
	}
	if !is("a") {
		t.Fatalf("%v", declared())
	}
	write("{")
	time.Sleep(50 * time.Millisecond)
	if !is("a") {
		t.Errorf("after a broken file: %v", declared())
	}
	write(list("b"))
	for end := time.Now().Add(5 * time.Second); !is("b"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the new file isn't in use: %v", declared())
		}
	}
	if declaredIndexes(nil) != nil {
		t.Error("without a file there is a list")
	}
}
