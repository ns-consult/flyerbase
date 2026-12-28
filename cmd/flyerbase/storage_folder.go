package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// storageAtOnce is how many files of a folder are saved at the same time.
const storageAtOnce = 8

// folderToSave reads the name of a folder in a bucket. It is "" for the whole
// bucket.
func folderToSave(name string) (string, error) {
	folder := strings.TrimSuffix(name, "/")
	if folder == "" && len(name) < 2 {
		return "", nil
	}
	for part := range strings.SplitSeq(folder, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%q isn't the name of a folder", name)
		}
	}
	return folder, nil
}

// remoteFile is a file in the bucket that is to be saved.
type remoteFile struct {
	name     string // in the bucket
	rel      string // in the folder that was asked for
	isFolder bool   // there is also a folder with this name
}

// getAll saves everything in a folder in the directory dir.
func (c *storageClient) getAll(ctx context.Context, w io.Writer, folder, dir string, overwrite bool) error {
	if dir == "" {
		if dir = path.Base(folder); folder == "" {
			dir = c.bucket
		}
		if !filepath.IsLocal(dir) || filepath.Base(dir) != dir {
			return fmt.Errorf("%q can't be the name of a directory on this computer: say what to save it in", dir)
		}
	}
	if err := directoryFor(dir); err != nil {
		return err
	}
	files, err := c.everyFile(ctx, folder)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		_, err := fmt.Fprintln(w, "nothing is there that you may read")
		return err
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	// Whatever links are in it or come there, nothing gets out of a Root.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var (
		mu                    sync.Mutex
		size                  int64
		saved, there, unsaved int
		workers               sync.WaitGroup
		next                  = make(chan remoteFile)
	)
	for range min(storageAtOnce, len(files)) {
		workers.Go(func() {
			for f := range next {
				here := filepath.Join(dir, filepath.FromSlash(f.rel))
				n, same, err := c.saveIn(ctx, root, f, here, overwrite)
				if ctx.Err() != nil && err != nil {
					continue // it was stopped, which says nothing about the file
				}
				mu.Lock()
				var line string
				switch {
				case err != nil:
					unsaved++
					line = onOneLine(f.name) + "\tnot saved: " + onOneLine(withoutToken(err, c.token).Error())
				case same:
					there++
					line = onOneLine(here) + "\tthere already"
				default:
					saved++
					size += n
					line = fmt.Sprintf("%s\t%d bytes", onOneLine(here), n)
				}
				if _, err := io.WriteString(w, line+"\n"); err != nil {
					stop(err)
				}
				mu.Unlock()
			}
		})
	}
	for _, f := range files {
		select {
		case next <- f:
			continue
		case <-ctx.Done():
		}
		break
	}
	close(next)
	workers.Wait()
	if saved+there+unsaved < len(files) || ctx.Err() != nil {
		return fmt.Errorf("stopped after %d of %d files: %w", saved+there+unsaved, len(files), context.Cause(ctx))
	}
	if _, err := fmt.Fprintf(w, "%d saved (%d bytes), %d there already, %d not saved\n", saved, size, there, unsaved); err != nil {
		return err
	}
	if unsaved > 0 {
		return fmt.Errorf("%d of %d files weren't saved", unsaved, len(files))
	}
	return nil
}

// directoryFor is an error if dir can't be a directory, for what is there.
func directoryFor(dir string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(dir); err == nil {
			return fmt.Errorf("%s is a link to something that isn't there", dir)
		}
		return nil // it can be made
	}
	if err == nil && !info.IsDir() {
		return fmt.Errorf("%s is there already and isn't a directory", dir)
	}
	return err
}

// everyFile lists all files in a folder and in the folders in it.
func (c *storageClient) everyFile(ctx context.Context, top string) ([]remoteFile, error) {
	var files []remoteFile
	for folders := []string{top}; len(folders) > 0; {
		folder := folders[len(folders)-1]
		folders = folders[:len(folders)-1]
		inFiles, inFolders, err := c.folder(ctx, folder)
		if err != nil {
			return nil, err
		}
		isFolder := map[string]bool{}
		for _, name := range inFolders {
			isFolder[name] = true
		}
		for _, name := range inFiles {
			rel := name
			if top != "" {
				rel = strings.TrimPrefix(name, top+"/")
			}
			files = append(files, remoteFile{name: name, rel: rel, isFolder: isFolder[name]})
		}
		folders = append(folders, inFolders...)
	}
	return files, nil
}

// folder lists what is directly in one folder, each name once.
func (c *storageClient) folder(ctx context.Context, folder string) (files, folders []string, err error) {
	what, before := folder, folder+"/"
	if folder == "" {
		what, before = c.bucket, ""
	}
	inIt := func(name string) bool {
		last, ok := strings.CutPrefix(name, before)
		return ok && last != "" && last != "." && last != ".." && !strings.Contains(last, "/")
	}
	seenFiles, seenFolders, seenPages := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for q := (url.Values{"folder": {folder}, "pageSize": {"1000"}}); ; {
		page, err := c.page(ctx, q, what)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range page.Files {
			if !inIt(f.Name) {
				return nil, nil, c.stranger()
			}
			if !seenFiles[f.Name] {
				seenFiles[f.Name] = true
				files = append(files, f.Name)
			}
		}
		for _, name := range page.Folders {
			name = strings.TrimSuffix(name, "/")
			if !inIt(name) {
				return nil, nil, c.stranger()
			}
			if !seenFolders[name] {
				seenFolders[name] = true
				folders = append(folders, name)
			}
		}
		switch token := page.NextPageToken; {
		case token == "":
			return files, folders, nil
		case seenPages[token]:
			return nil, nil, c.stranger()
		default:
			seenPages[token] = true
			q.Set("pageToken", token)
		}
	}
}

// saveIn saves one file in root and says how large it is, or that it is there
// already. here is its path for people.
func (c *storageClient) saveIn(ctx context.Context, root *os.Root, f remoteFile, here string, overwrite bool) (n int64, same bool, err error) {
	if f.isFolder {
		return 0, false, errors.New("a folder in the bucket has the same name")
	}
	rel, err := filepath.Localize(f.rel)
	if err != nil {
		return 0, false, errors.New("this can't be the name of a file on this computer")
	}
	parent, name := filepath.Split(rel)
	parent = filepath.Clean(parent)
	in, err := root.OpenRoot(parent)
	var info fs.FileInfo
	if err == nil {
		defer func() { _ = in.Close() }()
		info, err = in.Lstat(name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return 0, false, noDirectory(filepath.Dir(here), err)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		info = nil
	case err != nil:
		return 0, false, cantSave(here, err)
	default:
		if err := replaceable(info, here); err != nil {
			return 0, false, err
		}
		if !info.Mode().IsRegular() {
			if !overwrite {
				return 0, false, errThere(here)
			}
			info = nil // a link, which is never the same
		}
	}

	from, err := c.signed(ctx, f.name)
	if err != nil {
		return 0, false, err
	}
	is := ""
	if info != nil {
		if is, err = md5Of(ctx, in, name); err != nil {
			if !overwrite {
				return 0, false, fmt.Errorf("%s is there already and can't be compared: %w", here, barePath(err))
			}
			info = nil
		}
	}
	res, err := c.open(ctx, from, is)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotModified {
		return 0, true, nil
	}
	if info != nil && !overwrite {
		if res.ContentLength >= 0 && res.ContentLength != info.Size() {
			return 0, false, errThere(here)
		}
		same, err := sameAs(in, name, res.Body)
		if err == nil && !same {
			err = errThere(here)
		}
		return 0, same, err
	}

	if in == nil { // a directory is made only for a file that comes
		if in, err = makeIn(root, parent); err != nil {
			return 0, false, noDirectory(filepath.Dir(here), err)
		}
		defer func() { _ = in.Close() }()
	}
	part, partName, err := newPart(in, ".", here)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = in.Remove(partName) }() // unless it has taken its place
	n, err = save(part, res)
	if closed := part.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return 0, false, err
	}
	if info != nil {
		if same, err := samePart(in, partName, name); err == nil && same {
			return 0, true, nil
		}
	}
	// It can have taken long, and nobody was kept from anything here meanwhile.
	at, err := root.Stat(parent)
	if err != nil {
		return 0, false, noDirectory(filepath.Dir(here), err)
	}
	if was, err := in.Stat("."); err != nil || !os.SameFile(at, was) {
		return 0, false, fmt.Errorf("%s isn't the same directory any more", filepath.Dir(here))
	}
	if info, err := in.Lstat(name); err == nil {
		if err := replaceable(info, here); err != nil {
			return 0, false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	return n, false, takePlace(in, partName, name, here, overwrite)
}

// makeIn opens a directory in root, and makes what isn't there of it. Each
// part is opened before anything is made in it: in gVisor's sandbox of early
// 2026, Root.MkdirAll went on through a link that leads out.
func makeIn(root *os.Root, dir string) (*os.Root, error) {
	for i, c := range dir + string(filepath.Separator) {
		if c != filepath.Separator {
			continue
		}
		in, err := root.OpenRoot(dir[:i])
		if errors.Is(err, fs.ErrNotExist) {
			if err := root.Mkdir(dir[:i], 0o777); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, err
			}
			in, err = root.OpenRoot(dir[:i])
		}
		if err != nil || i == len(dir) {
			return in, err
		}
		if err := in.Close(); err != nil {
			return nil, err
		}
	}
	return nil, fs.ErrInvalid
}

// noDirectory is why a file has no directory to go in.
func noDirectory(dir string, err error) error {
	return fmt.Errorf("it can't go in %s: %w", dir, barePath(err))
}

func cantSave(here string, err error) error {
	return fmt.Errorf("can't save %s: %w", here, barePath(err))
}

// barePath is err without the path that a Root knows a file by.
func barePath(err error) error {
	for {
		if e := (*fs.PathError)(nil); errors.As(err, &e) {
			err = e.Err
		} else if e := (*os.LinkError)(nil); errors.As(err, &e) {
			err = e.Err
		} else {
			return err
		}
	}
}

// contextReader ends with ctx.
type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// md5Of is the MD5 of a file, by which a store knows what is in it.
func md5Of(ctx context.Context, in *os.Root, name string) (string, error) {
	f, err := in.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := md5.New()
	if _, err := io.Copy(h, contextReader{ctx, f}); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// samePart says whether two files have the same content.
func samePart(in *os.Root, part, name string) (bool, error) {
	f, err := in.Open(part)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	return sameAs(in, name, f)
}

// sameAs says whether a file has the same content as what comes from r.
func sameAs(in *os.Root, name string, r io.Reader) (bool, error) {
	f, err := in.Open(name)
	if err != nil {
		return false, barePath(err)
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(sameWriter{f}, r)
	if errors.Is(err, errOther) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("the download broke off: %w", err)
	}
	n, err := f.Read(make([]byte, 1))
	return n == 0 && errors.Is(err, io.EOF), nil
}

var errOther = errors.New("other content")

// sameWriter takes only what comes next in r.
type sameWriter struct{ r io.Reader }

func (w sameWriter) Write(p []byte) (int, error) {
	next := make([]byte, len(p))
	if _, err := io.ReadFull(w.r, next); err != nil || !bytes.Equal(p, next) {
		return 0, errOther
	}
	return len(p), nil
}
