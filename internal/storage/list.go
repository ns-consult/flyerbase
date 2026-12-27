package storage

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/ns-consult/flyerbase/internal/caller"
)

const (
	// DefaultPageSize is how many files and folders a page of List has.
	DefaultPageSize = 100
	// MaxPageSize is the most that a caller can ask for.
	MaxPageSize = 1000

	// listKeys is how many keys are asked of the store at a time.
	listKeys = 1000
	// listChecks is how many files are looked at side by side.
	listChecks = 16
	// lastRune sorts after every other character.
	lastRune = "\U0010FFFF"
)

// ListOptions are the options of List.
type ListOptions struct {
	// PageSize is how many files and folders to return together, at most
	// MaxPageSize. Default DefaultPageSize.
	PageSize int
	// PageToken is the NextPageToken of the page before.
	PageToken string
}

// ListedFile is a file as List returns it.
type ListedFile struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
}

// Listing is one page of a folder.
type Listing struct {
	Files   []ListedFile `json:"files"`
	Folders []string     `json:"folders"`
	// NextPageToken gets the next page; empty on the last one.
	NextPageToken string `json:"nextPageToken,omitempty"`
}

func badPageSize(size any) error {
	return fmt.Errorf("%w: pageSize %v: use 1 to %d", ErrBadInput, size, MaxPageSize)
}

// List returns a page of what p may read in a folder of the bucket: the files
// directly in it, and the folders in it that have such a file anywhere below
// them. An empty folder is the bucket itself. Whatever p may not read is left
// out, and nothing in the page or its token says so.
func (a *API) List(ctx context.Context, p caller.Principal, bucket, folder string, opts ListOptions) (_ Listing, err error) {
	ctx, span := tracer.Start(ctx, "storage.list")
	span.SetAttributes(attribute.String("flyerbase.bucket", bucket), attribute.String("flyerbase.folder", folder))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	// From here on a folder's name has a slash at its end, and the bucket's is empty.
	if folder != "" {
		folder = strings.TrimSuffix(folder, "/") + "/"
	}
	if _, err := a.check(bucket, folder+"x"); err != nil {
		return Listing{}, fmt.Errorf("%w: folder %q of bucket %q", ErrBadInput, folder, bucket)
	}
	size := opts.PageSize
	if size == 0 {
		size = DefaultPageSize
	}
	if size < 0 || size > MaxPageSize {
		return Listing{}, badPageSize(size)
	}
	last := ""
	if opts.PageToken != "" {
		if last, err = parsePageToken(bucket, folder, opts.PageToken); err != nil {
			return Listing{}, err
		}
	}
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return Listing{}, fmt.Errorf("%w: this store cannot list objects", ErrBadInput)
	}

	w := walk{a: a, reg: reg, p: p, bucket: bucket, folder: folder, last: last}
	// One more than the page has says whether there is another page.
	if err := w.run(ctx, size+1); err != nil {
		return Listing{}, err
	}
	l := Listing{Files: []ListedFile{}, Folders: []string{}}
	for i, e := range w.found {
		if i == size {
			l.NextPageToken = pageToken(bucket, folder, w.found[i-1].name)
			break
		}
		if name, ok := strings.CutSuffix(e.name, "/"); ok {
			l.Folders = append(l.Folders, folder+name)
		} else {
			l.Files = append(l.Files, e.file)
		}
	}
	return l, nil
}

// pageToken says that a page of the folder ended with the entry last. It
// names nothing but what was on that page, and starts with a checksum, so
// that a token of another folder isn't taken for one of this.
func pageToken(bucket, folder, last string) string {
	return base64.RawURLEncoding.EncodeToString(append(pageTokenSum(bucket, folder, last), last...))
}

const pageTokenSumSize = 12

func pageTokenSum(bucket, folder, last string) []byte {
	sum := sha256.Sum256([]byte(bucket + "\x00" + folder + "\x00" + last))
	return sum[:pageTokenSumSize]
}

func parsePageToken(bucket, folder, token string) (last string, err error) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err == nil && len(b) > pageTokenSumSize {
		last = string(b[pageTokenSumSize:])
		if subtle.ConstantTimeCompare(b[:pageTokenSumSize], pageTokenSum(bucket, folder, last)) == 1 {
			return last, nil
		}
	}
	return "", fmt.Errorf("%w: pageToken isn't one of this folder", ErrBadInput)
}

// walk goes through the keys of a folder and collects its entries. An entry's
// name is that of a file directly in the folder, or that of a folder in it
// with a slash at its end, both without the names of the folders above.
type walk struct {
	a              *API
	reg            Registry
	p              caller.Principal
	bucket, folder string
	// last is the newest entry that was found, on this page or the one before.
	last  string
	found []listEntry
}

type listEntry struct {
	name string
	file ListedFile // of a file
}

// entryOf is the entry that a key belongs to, by the key's name in the folder.
func entryOf(name string) string {
	if i := strings.IndexByte(name, '/'); i >= 0 {
		return name[:i+1]
	}
	return name
}

func isFolder(entry string) bool { return strings.HasSuffix(entry, "/") }

// run collects the next want entries after last, or all that there are.
func (w *walk) run(ctx context.Context, want int) error {
	prefix := key(w.bucket, w.folder)
	after := ""
	if w.last != "" {
		after = prefix + w.last
	}
	var below string // the folder whose files are being looked at
	var checks int   // how many of them at a time
	for {
		// The keys of a folder that was found are skipped at once. The few
		// that sort even after that are passed over below.
		if end := prefix + w.last + lastRune; isFolder(w.last) && strings.HasPrefix(after, prefix+w.last) && end > after {
			after = end
		}
		keys, err := w.reg.ListPage(ctx, prefix, after, listKeys)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		if len(keys) == 0 { // a store may return fewer than it was asked for before the end
			return nil
		}
		after = keys[len(keys)-1]
		for i := range keys {
			keys[i] = strings.TrimPrefix(keys[i], prefix)
		}
		for len(keys) > 0 {
			entry := entryOf(keys[0])
			if isFolder(entry) && entry == w.last {
				keys = keys[1:]
				continue
			}
			// Files are looked at as many at a time as the page still needs. In
			// a folder one that p may read is enough, and it is mostly the first.
			most := min(want-len(w.found), listChecks)
			if isFolder(entry) {
				if entry != below {
					below, checks = entry, 1
				}
				most, checks = checks, min(2*checks, listChecks)
			}
			n := 1
			for n < min(most, len(keys)) && isFolder(entryOf(keys[n])) == isFolder(entry) && (!isFolder(entry) || entryOf(keys[n]) == entry) {
				n++
			}
			files, err := w.readable(ctx, keys[:n])
			if err != nil {
				return err
			}
			keys = keys[n:]
			if isFolder(entry) && len(files) > 0 {
				files = files[:1]
				files[0].name = entry
			}
			if len(files) > 0 {
				w.found = append(w.found, files...)
				w.last = files[len(files)-1].name
			}
			if len(w.found) >= want {
				return nil
			}
		}
	}
}

// readable returns those of the files, by their names in the folder, that p
// may read, in the same order.
func (w *walk) readable(ctx context.Context, names []string) ([]listEntry, error) {
	files, errs := make([]*ListedFile, len(names)), make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() { files[i], errs[i] = w.a.readable(ctx, w.p, w.bucket, w.folder+name) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var out []listEntry
	for i, f := range files {
		if f != nil {
			out = append(out, listEntry{name: names[i], file: *f})
		}
	}
	return out, nil
}

// readable returns the file if a download of it would be allowed, and nil if
// it wouldn't or there is no such file. It asks the rules what SignedURL does.
func (a *API) readable(ctx context.Context, p caller.Principal, bucket, name string) (*ListedFile, error) {
	if _, err := a.check(bucket, name); err != nil {
		return nil, nil //nolint:nilerr // a key that no upload can have made, which nobody can download
	}
	size, ctype, err := a.Blobs.Head(ctx, key(bucket, name))
	if errors.Is(err, ErrNotFound) {
		return nil, nil // deleted since it was listed
	}
	if err != nil {
		return nil, fmt.Errorf("stat: %w", err)
	}
	if _, err := a.authorize(ctx, p, "readObject", name, size, ctype); errors.Is(err, ErrDenied) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("rules: %w", err)
	}
	return &ListedFile{Name: name, Size: size, ContentType: ctype}, nil
}
