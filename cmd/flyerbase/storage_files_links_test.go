package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// With -overwrite a downloaded file takes the place of a link, whatever that points to, and
// what it points to stays as it is. Without the flag the link stays, and the error names both.
func TestStorageGetOverALink(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	data := filesBytes(200)
	name := filesWord("name")
	w.add("a/"+name, data, "text/plain")
	elsewhere := t.TempDir()
	folder, file, nothing := filepath.Join(elsewhere, "folder"), filepath.Join(elsewhere, "file"), filepath.Join(elsewhere, "nothing")
	if err := errors.Join(os.Mkdir(folder, 0o755), os.WriteFile(filepath.Join(folder, "kept"), []byte("kept"), 0o600), os.WriteFile(file, []byte("kept"), 0o600)); err != nil {
		t.Fatal(err)
	}
	in := filesWord("dir")
	if err := os.Mkdir(in, 0o755); err != nil {
		t.Fatal(err)
	}
	for what, target := range map[string]string{"a folder": folder, "a file": file, "nothing": nothing, "a device": os.DevNull} {
		for _, c := range []struct {
			link string
			args []string // after the name of the file
		}{
			{name, nil},                             // under its own name here
			{filepath.Join(in, name), []string{in}}, // and in a directory
		} {
			if err := os.Symlink(target, c.link); err != nil {
				t.Fatal(err)
			}
			w.refused(append([]string{"get", w.bucket, "a/" + name}, c.args...), c.link, "-overwrite")
			if to, err := os.Readlink(c.link); err != nil || to != target {
				t.Errorf("a link to %s points to %q now, %v", what, to, err)
			}
			w.fine(append([]string{"get", "-overwrite", w.bucket, "a/" + name}, c.args...)...)
			if i, err := os.Lstat(c.link); err != nil || !i.Mode().IsRegular() {
				t.Errorf("in the place of a link to %s is %v (%v), want the new file itself", what, i.Mode(), err)
			}
			if b, err := os.ReadFile(c.link); err != nil || !bytes.Equal(b, data) {
				t.Errorf("in the place of a link to %s are %d bytes (%v), want the file's %d", what, len(b), err, len(data))
			}
			if err := os.Remove(c.link); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := filesIn(t, folder); len(got) != 1 || got["kept"] != "kept" {
		t.Errorf("in the folder that a link pointed to there are %q", filesNames(got))
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "kept" {
		t.Errorf("the file that a link pointed to has %q now, %v", b, err)
	}
	if _, err := os.Lstat(nothing); err == nil {
		t.Errorf("there is something now where a link pointed to nothing")
	}

	// A FILE that is a link to a directory is one to save it in, as a directory is.
	into := filesWord("into")
	if err := os.Symlink(folder, into); err != nil {
		t.Fatal(err)
	}
	w.fine("get", w.bucket, "a/"+name, into)
	if got := filesIn(t, folder); len(got) != 2 || got[name] != string(data) {
		t.Errorf("in the folder that FILE points to there are %q, want the new file too", filesNames(got))
	}
}
