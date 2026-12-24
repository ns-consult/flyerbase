package problems

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// tree is what the files of a checkout hold, by path.
type tree map[string]treeFile

// treeFile is a regular file's size and hash, or a symlink's target.
type treeFile struct {
	size int64
	sum  [sha256.Size]byte
	link string
}

// readTree reads the files of work that git tracks, and also those at
// extra, which the checker wrote and git may not know: the locked tests and
// the hidden ones. The hand-in's code can change any of them while the tests
// run, such as a golden file that its output doesn't match, though its patch
// may not.
func (c Checker) readTree(ctx context.Context, work string, extra ...string) (tree, error) {
	tracked, err := c.git(ctx, work, nil, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	t := tree{}
	for _, p := range append(splitZ(tracked), extra...) {
		fi, err := os.Lstat(filepath.Join(work, filepath.FromSlash(p)))
		if err != nil {
			return nil, err
		}
		if fi.IsDir() { // a submodule, which a checkout leaves empty
			continue
		}
		if t[p], err = readTreeFile(filepath.Join(work, filepath.FromSlash(p)), fi); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func readTreeFile(name string, fi os.FileInfo) (treeFile, error) {
	if fi.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(name)
		return treeFile{link: link}, err
	}
	f, err := os.Open(name)
	if err != nil {
		return treeFile{}, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return treeFile{}, err
	}
	return treeFile{size: n, sum: [sha256.Size]byte(h.Sum(nil))}, nil
}

// changed lists, sorted, the files in work that are gone or don't hold what
// they did. Files that are new don't count: tests may leave some behind.
func (t tree) changed(work string) []string {
	var out []string
	for p, was := range t {
		name := filepath.Join(work, filepath.FromSlash(p))
		fi, err := os.Lstat(name)
		regular := err == nil && fi.Mode().IsRegular()
		link := err == nil && fi.Mode()&os.ModeSymlink != 0
		// Its kind and size first, so that nothing the run put there, such
		// as a pipe or a huge file, is read.
		if (was.link != "" && link) || (was.link == "" && regular && fi.Size() == was.size) {
			if now, err := readTreeFile(name, fi); err == nil && now == was {
				continue
			}
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
