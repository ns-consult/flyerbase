package checker

import (
	"io/fs"
	"os"
	"path/filepath"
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
