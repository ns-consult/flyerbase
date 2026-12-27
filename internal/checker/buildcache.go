package checker

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// LinkBuildCache starts dir, a Go build cache, off with links to every
// entry of warm, another one, and returns how many. The checker's image
// holds a warm cache of Go's library and of the packages its modules have,
// so a check compiles only the repository's own packages. warm is only
// read: what go compiles it adds to dir.
func LinkBuildCache(warm, dir string) (int, error) {
	n := 0
	err := filepath.WalkDir(warm, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(warm, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		if filepath.Dir(rel) == "." {
			return nil // go's notes on the cache, and no entries of it
		}
		n++
		return os.Symlink(p, to)
	})
	if err != nil {
		return n, err
	}
	// Once a day, by the time in this file, go removes the entries it hasn't
	// used for 5 days. It would take the links for as old as the image.
	return n, os.WriteFile(filepath.Join(dir, "trim.txt"), []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o600)
}

// cacheEntry is the name of an entry in a Go build cache: what an action came to (-a),
// or a file that it made (-d).
var cacheEntry = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{64}-[ad]$`)

// packBuildCache writes what go has added to dir, a build cache, as a tar stream for
// other checks: every entry but the links that LinkBuildCache made.
func packBuildCache(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || !cacheEntry.MatchString(filepath.ToSlash(rel)) {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: dirCache + "/" + filepath.ToSlash(rel), Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// addToBuildCache adds an entry to dir, a build cache. One that is there already is the
// same: its name goes by what is in it, or by what it was made of.
func addToBuildCache(dir, entry string, r io.Reader) error {
	if !cacheEntry.MatchString(entry) {
		return fmt.Errorf("go's build cache has no entry %q", entry)
	}
	p := filepath.Join(dir, filepath.FromSlash(entry))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
