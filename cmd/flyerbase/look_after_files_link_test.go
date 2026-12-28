package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A link at the destination name counts as something that is there, and with
// -overwrite the link itself is replaced rather than what it points to, also
// when its target is a directory or a device.
func TestLookAfterFilesGetOverLink(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)

	fresh := filesBytes(128)
	name := filesWord("file") + ".png"
	w.add("docs/"+name, fresh, "image/png")

	targetDir := filepath.Join(t.TempDir(), "dir")
	if err := os.Mkdir(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filesWrite(t, filepath.Join(targetDir, "kept"), []byte("kept"))

	// Without FILE, a symlink with the file's basename in the current directory.
	if err := os.Symlink(targetDir, name); err != nil {
		t.Fatal(err)
	}
	w.refused([]string{"get", w.bucket, "docs/" + name}, name, "-overwrite")
	if to, err := os.Readlink(name); err != nil || to != targetDir {
		t.Errorf("without -overwrite the link %s changed: %q, %v", name, to, err)
	}
	w.fine("get", "-overwrite", w.bucket, "docs/"+name)
	if i, err := os.Lstat(name); err != nil {
		t.Errorf("with -overwrite %s: %v", name, err)
	} else if !i.Mode().IsRegular() {
		t.Errorf("with -overwrite %s is %v, want the new file itself", name, i.Mode())
	}
	if b, err := os.ReadFile(name); err != nil || !bytes.Equal(b, fresh) {
		t.Errorf("with -overwrite %s has %d bytes (%v), want %d", name, len(b), err, len(fresh))
	}
	if got := filesIn(t, targetDir); len(got) != 1 || got["kept"] != "kept" {
		t.Errorf("what the link pointed to changed: %q", got)
	}

	// With FILE naming a symlink to a device.
	devLink := filesWord("devlink")
	if err := os.Symlink(os.DevNull, devLink); err != nil {
		t.Fatal(err)
	}
	w.refused([]string{"get", w.bucket, "docs/" + name, devLink}, devLink, "-overwrite")
	if to, err := os.Readlink(devLink); err != nil || to != os.DevNull {
		t.Errorf("without -overwrite the link %s changed: %q, %v", devLink, to, err)
	}
	w.fine("get", "-overwrite", w.bucket, "docs/"+name, devLink)
	if i, err := os.Lstat(devLink); err != nil {
		t.Errorf("with -overwrite %s: %v", devLink, err)
	} else if !i.Mode().IsRegular() {
		t.Errorf("with -overwrite %s is %v, want the new file itself", devLink, i.Mode())
	}
	if b, err := os.ReadFile(devLink); err != nil || !bytes.Equal(b, fresh) {
		t.Errorf("with -overwrite %s has %d bytes (%v), want %d", devLink, len(b), err, len(fresh))
	}
}
