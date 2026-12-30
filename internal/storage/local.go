package storage

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash for integrity, not security
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SignedPath is the path that LocalStore's signed addresses are under.
const SignedPath = "/_files/"

// LocalStore is Blobs on a directory of one process, for flyerbase-emulator.
// It also is what its signed addresses lead to (ServeHTTP).
//
// Each object is one file, which begins with a line of JSON (localHead) and
// goes on with the object's bytes, so that nobody ever sees the bytes of one
// upload with the type of another. The file's name is a hash of the key: a key
// may be longer than a name on the disk, differ from another by case alone or
// be a folder of it. A new file takes the place of the old one all at once.
type LocalStore struct {
	// BaseURL is what signed addresses begin with, e.g. http://127.0.0.1:8090.
	BaseURL func(ctx context.Context) string

	dir    string
	secret []byte

	registering sync.Mutex

	mu   sync.RWMutex // held to change a file and what follows together
	objs map[string]localHead
	keys []string // of objs, in order
}

var (
	_ Blobs             = (*LocalStore)(nil)
	_ Registry          = (*LocalStore)(nil)
	_ Deleter           = (*LocalStore)(nil)
	_ Copier            = (*LocalStore)(nil)
	_ DispositionSigner = (*LocalStore)(nil)
)

type localHead struct {
	Key         string    `json:"key"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
	MD5Hash     string    `json:"md5Hash"`
	Generation  string    `json:"generation,omitempty"`
	Modified    time.Time `json:"modified"`
}

// NewLocalStore opens the store in dir, and makes it if there is none. Only
// one process may have it open.
func NewLocalStore(dir string) (*LocalStore, error) {
	s := &LocalStore{dir: dir, objs: map[string]localHead{}}
	// Uploads that were under way when the last process ended.
	if err := os.RemoveAll(s.temp()); err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	for _, d := range []string{s.objects(), s.temp()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("files: %w", err)
		}
	}
	if err := s.loadSecret(); err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	entries, err := os.ReadDir(s.objects())
	if err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	for _, e := range entries {
		if b, err := hex.DecodeString(e.Name()); err != nil || len(b) != sha256.Size {
			continue // not one of ours
		}
		at := filepath.Join(s.objects(), e.Name())
		f, h, _, err := openLocal(at)
		if err != nil {
			return nil, fmt.Errorf("files: %s: %w", at, err)
		}
		_ = f.Close()
		if s.file(h.Key) != at {
			return nil, fmt.Errorf("files: %s holds another file, %q", at, h.Key)
		}
		s.objs[h.Key] = h
		s.keys = append(s.keys, h.Key)
	}
	slices.Sort(s.keys)
	return s, nil
}

func (s *LocalStore) objects() string { return filepath.Join(s.dir, "objects") }

// temp has what is being written. It is on the same disk, so that a rename does.
func (s *LocalStore) temp() string { return filepath.Join(s.dir, "tmp") }

func (s *LocalStore) file(key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(s.objects(), hex.EncodeToString(sum[:]))
}

// loadSecret reads what addresses are signed with, or makes it. It is kept, so
// that a restart doesn't end them.
func (s *LocalStore) loadSecret() error {
	at := filepath.Join(s.dir, "key")
	b, err := os.ReadFile(at) //nolint:gosec // the operator names the directory
	if err == nil && len(b) == sha256.Size {
		s.secret = b
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b = make([]byte, sha256.Size)
	_, _ = rand.Read(b) // never fails
	tmp, err := s.write(func(w io.Writer) error { _, err := w.Write(b); return err })
	if err != nil {
		return err
	}
	s.secret = b
	return os.Rename(tmp, at)
}

// write makes a file in temp that is on the disk for good, and returns its name.
func (s *LocalStore) write(fill func(io.Writer) error) (name string, err error) {
	f, err := os.CreateTemp(s.temp(), "")
	if err != nil {
		return "", err
	}
	err = fill(f)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// syncObjects makes a rename or a delete last through a power cut, where the
// system can do that for a directory.
func (s *LocalStore) syncObjects() {
	if d, err := os.Open(s.objects()); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// openLocal opens an object's file and returns where its bytes begin.
func openLocal(name string) (f *os.File, h localHead, at int64, err error) {
	f, err = os.Open(name) //nolint:gosec // a hash in the store's directory
	if errors.Is(err, fs.ErrNotExist) {
		return nil, h, 0, ErrNotFound
	}
	if err != nil {
		return nil, h, 0, err
	}
	line, err := bufio.NewReader(f).ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &h)
	}
	if err == nil {
		var st os.FileInfo
		if st, err = f.Stat(); err == nil && st.Size() != int64(len(line))+h.Size {
			err = fmt.Errorf("it has %d bytes, want %d", st.Size(), int64(len(line))+h.Size)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, h, 0, fmt.Errorf("not a file of this store: %w", err)
	}
	return f, h, int64(len(line)), nil
}

// put stores an object. With may it asks, right before the object is there,
// whether it still may be.
func (s *LocalStore) put(h localHead, body io.Reader, may func(old localHead, there bool) error) error {
	ask := func() error {
		old, there := s.objs[h.Key]
		return may(old, there)
	}
	s.mu.RLock()
	err := ask() // before the work
	s.mu.RUnlock()
	if err != nil {
		return err
	}
	line, err := json.Marshal(h)
	if err != nil {
		return err
	}
	tmp, err := s.write(func(w io.Writer) error {
		if _, err := w.Write(append(line, '\n')); err != nil {
			return err
		}
		n, err := io.Copy(w, body)
		if err == nil && n != h.Size {
			err = fmt.Errorf("wrote %d bytes, want %d", n, h.Size)
		}
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = ask(); err == nil {
		err = os.Rename(tmp, s.file(h.Key))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.syncObjects()
	if i, there := slices.BinarySearch(s.keys, h.Key); !there {
		s.keys = slices.Insert(s.keys, i, h.Key)
	}
	s.objs[h.Key] = h
	return nil
}

// free is what a write asks: whether the name has to be free, and is.
func free(ctx context.Context) func(localHead, bool) error {
	return func(_ localHead, there bool) error {
		if there && IsOnlyNew(ctx) {
			return ErrTaken
		}
		return nil
	}
}

// Put implements Blobs.
func (s *LocalStore) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	return s.PutGeneration(ctx, key, body, size, contentType, "")
}

// PutGeneration implements Registry.
func (s *LocalStore) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, contentType, generation string) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return fmt.Errorf("%w: body was %d bytes, Content-Length %d", ErrBadInput, len(b), size)
	}
	sum := md5.Sum(b) //nolint:gosec // see import
	return s.put(localHead{Key: key, Size: size, ContentType: contentType, MD5Hash: base64.StdEncoding.EncodeToString(sum[:]),
		Generation: generation, Modified: time.Now().UTC()}, bytes.NewReader(b), free(ctx))
}

func (s *LocalStore) head(key string) (localHead, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.objs[key]
	if !ok {
		return h, ErrNotFound
	}
	return h, nil
}

// Head implements Blobs.
func (s *LocalStore) Head(_ context.Context, key string) (int64, string, error) {
	h, err := s.head(key)
	return h.Size, h.ContentType, err
}

// Stat implements Registry.
func (s *LocalStore) Stat(_ context.Context, key string) (Info, error) {
	h, err := s.head(key)
	if err != nil {
		return Info{}, err
	}
	return Info{Size: h.Size, ContentType: h.ContentType, MD5Hash: h.MD5Hash, Generation: h.Generation, Modified: h.Modified, Written: h.Modified}, nil
}

// Open implements Opener.
func (s *LocalStore) Open(_ context.Context, key string, info Info, start, length int64) (io.ReadCloser, error) {
	f, h, at, err := openLocal(s.file(key))
	if err != nil {
		return nil, err
	}
	if h.MD5Hash != info.MD5Hash || h.Generation != info.Generation {
		_ = f.Close()
		return nil, errChanged
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, at+start, length), f}, nil
}

// oneRegistration has Register go one at a time, so that of several at once for
// one file the first alone gives it a generation.
func (s *LocalStore) oneRegistration() (done func()) {
	s.registering.Lock()
	return s.registering.Unlock
}

// Mark implements Registry.
func (s *LocalStore) Mark(_ context.Context, key, contentType, generation string) error {
	f, h, at, err := openLocal(s.file(key))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	marked := h
	marked.ContentType, marked.Generation = contentType, generation
	return s.put(marked, io.NewSectionReader(f, at, h.Size), func(now localHead, there bool) error {
		if !there {
			return ErrNotFound
		}
		if now != h {
			return errors.New("the file was replaced meanwhile")
		}
		return nil
	})
}

// Copy implements Copier.
func (s *LocalStore) Copy(ctx context.Context, srcKey, dstKey, contentType, generation string) error {
	f, h, at, err := openLocal(s.file(srcKey))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h.Key, h.ContentType, h.Generation, h.Modified = dstKey, contentType, generation, time.Now().UTC()
	return s.put(h, io.NewSectionReader(f, at, h.Size), free(ctx))
}

// Delete implements Deleter.
func (s *LocalStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.file(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.syncObjects()
	if i, there := slices.BinarySearch(s.keys, key); there {
		s.keys = slices.Delete(s.keys, i, i+1)
	}
	delete(s.objs, key)
	return nil
}

// ListPage implements Registry.
func (s *LocalStore) ListPage(_ context.Context, prefix, startAfter string, limit int) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	from, _ := slices.BinarySearch(s.keys, prefix)
	if i, there := slices.BinarySearch(s.keys, startAfter); there {
		from = max(from, i+1)
	} else {
		from = max(from, i)
	}
	out := []string{}
	for _, k := range s.keys[from:] {
		if len(out) == min(max(limit, 1), 1000) || !strings.HasPrefix(k, prefix) {
			break
		}
		out = append(out, k)
	}
	return out, nil
}

// The parameters of a signed address.
const (
	signedExpires     = "expires"
	signedDisposition = "disposition"
	signedSignature   = "signature"
)

func (s *LocalStore) sign(key, expires, disposition string) string {
	m := hmac.New(sha256.New, s.secret)
	_ = json.NewEncoder(m).Encode([]string{key, expires, disposition})
	return hex.EncodeToString(m.Sum(nil))
}

// SignGet implements Blobs.
func (s *LocalStore) SignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return s.SignGetWithDisposition(ctx, key, ttl, "")
}

// SignGetWithDisposition implements DispositionSigner.
func (s *LocalStore) SignGetWithDisposition(ctx context.Context, key string, ttl time.Duration, contentDisposition string) (string, error) {
	if s.BaseURL == nil {
		return "", errors.New("this store has no address")
	}
	expires := strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	q := url.Values{signedExpires: {expires}, signedSignature: {s.sign(key, expires, contentDisposition)}}
	if contentDisposition != "" {
		q.Set(signedDisposition, contentDisposition)
	}
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return s.BaseURL(ctx) + SignedPath + strings.Join(segs, "/") + "?" + q.Encode(), nil
}

// signed returns the key and the Content-Disposition of a signed address, and
// false if it isn't one or its time is over.
func (s *LocalStore) signed(u *url.URL) (key, disposition string, ok bool) {
	key, ok = strings.CutPrefix(u.Path, SignedPath)
	q, err := url.ParseQuery(u.RawQuery)
	if !ok || err != nil {
		return "", "", false
	}
	want := 2
	if q.Has(signedDisposition) {
		want, disposition = 3, q.Get(signedDisposition)
		if disposition == "" {
			return "", "", false
		}
	}
	if len(q) != want {
		return "", "", false
	}
	for _, vs := range q {
		if len(vs) != 1 {
			return "", "", false
		}
	}
	expires := q.Get(signedExpires)
	if !hmac.Equal([]byte(q.Get(signedSignature)), []byte(s.sign(key, expires, disposition))) {
		return "", "", false
	}
	until, err := strconv.ParseInt(expires, 10, 64)
	return key, disposition, err == nil && time.Now().Before(time.Unix(until, 0))
}

// ServeHTTP opens a file at its signed address, without a token.
func (s *LocalStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		reply(w, http.StatusMethodNotAllowed, map[string]string{"error": "a signed address only opens a file"})
		return
	}
	key, disposition, ok := s.signed(r.URL)
	if !ok {
		fail(w, fmt.Errorf("%w: this address isn't a signed one, or its time is over", ErrDenied))
		return
	}
	f, h, at, err := openLocal(s.file(key))
	if err != nil {
		fail(w, err)
		return
	}
	defer func() { _ = f.Close() }()
	if h.ContentType == "" {
		h.ContentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", h.ContentType)
	if b, err := base64.StdEncoding.DecodeString(h.MD5Hash); err == nil {
		w.Header().Set("ETag", `"`+hex.EncodeToString(b)+`"`)
	}
	// The address is one of the file, whatever is in it by then.
	w.Header().Set("Cache-Control", "private, no-cache")
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	http.ServeContent(w, r, "", h.Modified, io.NewSectionReader(f, at, h.Size))
}
