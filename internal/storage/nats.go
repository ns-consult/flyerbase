package storage

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // GCS-style md5Hash for integrity, not security
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// NATSStore is Blobs in an object store of the environment's own NATS account, for an
// app with few files and no bucket: they go where its event log goes, and along with it
// into an export. It also is what its signed addresses lead to (ServeHTTP).
//
// One process writes at a time. Another one sees what it did within a second or two.
type NATSStore struct {
	signer
	store  jetstream.ObjectStore
	stream jetstream.Stream
	name   string
	max    int64

	writing     sync.Mutex // held for each change
	registering sync.Mutex
	reading     chan struct{}

	mu     sync.Mutex
	keys   []string // in order
	listed time.Time
}

var (
	_ Blobs             = (*NATSStore)(nil)
	_ Registry          = (*NATSStore)(nil)
	_ Deleter           = (*NATSStore)(nil)
	_ Copier            = (*NATSStore)(nil)
	_ DispositionSigner = (*NATSStore)(nil)
	_ Opener            = (*NATSStore)(nil)
)

// The metadata of an object there.
const (
	natsType       = "content-type"
	natsMD5        = "md5"
	natsGeneration = "generation"
	natsModified   = "modified"
	// natsSecret is the object with what addresses are signed with. A file's key has a
	// slash in it.
	natsSecret = ".key"
	// What NATS answers if the account's room, or the server's, is used up.
	noAccountRoom, noServerRoom jetstream.ErrorCode = 10002, 10047
	// keysFor is how long a list of names is good for.
	keysFor = time.Second
)

// FilesStore is the name of the object store with an environment's files.
func FilesStore(project, env string) string { return subject.EnvStream(project, env, "FILES") }

// NewNATSStore opens the environment's store, which it makes if there is none. The files
// have room for maxBytes together, as far as the account has. That is for this store to keep:
// NATS would set the room aside on the server, where it is gone for the other environments.
func NewNATSStore(ctx context.Context, js jetstream.JetStream, project, env string, replicas int, maxBytes int64) (*NATSStore, error) {
	s := &NATSStore{name: FilesStore(project, env), max: maxBytes, reading: make(chan struct{}, 4)}
	var err error
	if s.store, err = js.CreateOrUpdateObjectStore(ctx, jetstream.ObjectStoreConfig{Bucket: s.name, Replicas: max(replicas, 1),
		Storage: jetstream.FileStorage, Description: "Files that people put into the app"}); err != nil {
		return nil, err
	}
	if s.stream, err = js.Stream(ctx, "OBJ_"+s.name); err != nil {
		return nil, err
	}
	s.secret, err = s.store.GetBytes(ctx, natsSecret)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		b := make([]byte, sha256.Size)
		_, _ = rand.Read(b) // never fails
		if _, err = s.store.PutBytes(ctx, natsSecret, b); err != nil {
			return nil, err
		}
		s.secret, err = s.store.GetBytes(ctx, natsSecret)
	}
	if err == nil && len(s.secret) != sha256.Size {
		err = errors.New("the key that addresses are signed with is broken")
	}
	return s, err
}

// Secret is the store's own key. It lasts as long as the store does.
func (s *NATSStore) Secret() []byte { return s.secret }

func (s *NATSStore) info(ctx context.Context, key string) (*jetstream.ObjectInfo, error) {
	i, err := s.store.GetInfo(ctx, key)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return nil, ErrNotFound
	}
	return i, err
}

// room refuses what wouldn't fit. What is replaced goes only after the new one is there.
func (s *NATSStore) room(ctx context.Context, size int64) error {
	if s.max <= 0 {
		return nil
	}
	i, err := s.stream.Info(ctx)
	if err != nil {
		return err
	}
	// Each piece and each name take some bytes more.
	if int64(i.State.Bytes)+size+size/100+4096 > s.max { //nolint:gosec // less than max
		return ErrFull
	}
	return nil
}

func (s *NATSStore) changed() {
	s.mu.Lock()
	s.keys, s.listed = nil, time.Time{}
	s.mu.Unlock()
}

// put stores an object. The caller holds writing.
func (s *NATSStore) put(ctx context.Context, key string, b []byte, meta map[string]string) error {
	if IsOnlyNew(ctx) {
		if _, err := s.info(ctx, key); err == nil {
			return ErrTaken
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if err := s.room(ctx, int64(len(b))); err != nil {
		return err
	}
	defer s.changed()
	_, err := s.store.Put(ctx, jetstream.ObjectMeta{Name: key, Metadata: meta}, bytes.NewReader(b))
	var api *jetstream.APIError
	if errors.As(err, &api) && slices.Contains([]jetstream.ErrorCode{noAccountRoom, noServerRoom}, api.ErrorCode) {
		return ErrFull
	}
	return err
}

// Put implements Blobs.
func (s *NATSStore) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	return s.PutGeneration(ctx, key, body, size, contentType, "")
}

// PutGeneration implements Registry.
func (s *NATSStore) PutGeneration(ctx context.Context, key string, body io.Reader, size int64, contentType, generation string) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return fmt.Errorf("%w: body was %d bytes, Content-Length %d", ErrBadInput, len(b), size)
	}
	sum := md5.Sum(b) //nolint:gosec // see import
	s.writing.Lock()
	defer s.writing.Unlock()
	return s.put(ctx, key, b, map[string]string{natsType: contentType, natsGeneration: generation,
		natsMD5: base64.StdEncoding.EncodeToString(sum[:]), natsModified: now()})
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func infoOf(i *jetstream.ObjectInfo) Info {
	at, err := time.Parse(time.RFC3339Nano, i.Metadata[natsModified])
	if err != nil {
		at = i.ModTime
	}
	return Info{Size: int64(i.Size), ContentType: i.Metadata[natsType], MD5Hash: i.Metadata[natsMD5], //nolint:gosec // at most what Put took
		Generation: i.Metadata[natsGeneration], Modified: at, Written: at}
}

// Head implements Blobs.
func (s *NATSStore) Head(ctx context.Context, key string) (int64, string, error) {
	i, err := s.Stat(ctx, key)
	return i.Size, i.ContentType, err
}

// Stat implements Registry.
func (s *NATSStore) Stat(ctx context.Context, key string) (Info, error) {
	i, err := s.info(ctx, key)
	if err != nil {
		return Info{}, err
	}
	return infoOf(i), nil
}

// read gets an object whole. Few are read at once: each is in memory meanwhile.
func (s *NATSStore) read(ctx context.Context, key string) (Info, []byte, error) {
	select {
	case s.reading <- struct{}{}:
		defer func() { <-s.reading }()
	case <-ctx.Done():
		return Info{}, nil, ctx.Err()
	}
	for try := 0; ; try++ {
		i, b, err := s.readOnce(ctx, key)
		// Another one may have taken its place while this one was read.
		if err == nil || errors.Is(err, ErrNotFound) || ctx.Err() != nil || try == 2 {
			return i, b, err
		}
	}
}

func (s *NATSStore) readOnce(ctx context.Context, key string) (Info, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := s.store.Get(ctx, key)
	if errors.Is(err, jetstream.ErrObjectNotFound) {
		return Info{}, nil, ErrNotFound
	}
	if err != nil {
		return Info{}, nil, err
	}
	defer func() { _ = r.Close() }()
	i, err := r.Info()
	if err != nil {
		return Info{}, nil, err
	}
	b, err := io.ReadAll(r)
	if err == nil && uint64(len(b)) != i.Size {
		err = fmt.Errorf("read %d bytes, want %d", len(b), i.Size)
	}
	return infoOf(i), b, err
}

// Open implements Opener.
func (s *NATSStore) Open(ctx context.Context, key string, info Info, start, length int64) (io.ReadCloser, error) {
	i, b, err := s.read(ctx, key)
	if err != nil {
		return nil, err
	}
	if i.MD5Hash != info.MD5Hash || i.Generation != info.Generation {
		return nil, errChanged
	}
	return io.NopCloser(io.NewSectionReader(bytes.NewReader(b), start, length)), nil
}

// oneRegistration has Register go one at a time, as LocalStore's does.
func (s *NATSStore) oneRegistration() (done func()) {
	s.registering.Lock()
	return s.registering.Unlock
}

// Mark implements Registry.
func (s *NATSStore) Mark(ctx context.Context, key, contentType, generation string) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	i, err := s.info(ctx, key)
	if err != nil {
		return err
	}
	i.Metadata[natsType], i.Metadata[natsGeneration] = contentType, generation
	return s.store.UpdateMeta(ctx, key, i.ObjectMeta)
}

// Copy implements Copier.
func (s *NATSStore) Copy(ctx context.Context, srcKey, dstKey, contentType, generation string) error {
	i, b, err := s.read(ctx, srcKey)
	if err != nil {
		return err
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	return s.put(ctx, dstKey, b, map[string]string{natsType: contentType, natsGeneration: generation, natsMD5: i.MD5Hash, natsModified: now()})
}

// Delete implements Deleter.
func (s *NATSStore) Delete(ctx context.Context, key string) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	defer s.changed()
	if err := s.store.Delete(ctx, key); err != nil && !errors.Is(err, jetstream.ErrObjectNotFound) {
		return err
	}
	// NATS keeps the name of what was deleted. Nothing of a file is to stay.
	return s.stream.Purge(ctx, jetstream.WithPurgeSubject(s.subjects()+base64.URLEncoding.EncodeToString([]byte(key))))
}

// subjects is what the subjects with the objects' names begin with.
func (s *NATSStore) subjects() string { return "$O." + s.name + ".M." }

func (s *NATSStore) all(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys != nil && time.Since(s.listed) < keysFor {
		return s.keys, nil
	}
	asked := time.Now()
	i, err := s.stream.Info(ctx, jetstream.WithSubjectFilter(s.subjects()+">"))
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(i.State.Subjects))
	for at := range i.State.Subjects {
		b, err := base64.URLEncoding.DecodeString(strings.TrimPrefix(at, s.subjects()))
		if err == nil && strings.Contains(string(b), "/") {
			keys = append(keys, string(b))
		}
	}
	slices.Sort(keys)
	s.keys, s.listed = keys, asked
	return keys, nil
}

// ListPage implements Registry.
func (s *NATSStore) ListPage(ctx context.Context, prefix, startAfter string, limit int) ([]string, error) {
	keys, err := s.all(ctx)
	if err != nil {
		return nil, err
	}
	return pageOf(keys, prefix, startAfter, limit), nil
}

// inline are the types that a browser shows by itself. Anything else is downloaded.
func inline(contentType string) bool {
	t, _, err := mime.ParseMediaType(contentType)
	kind, _, _ := strings.Cut(t, "/")
	return err == nil && (slices.Contains([]string{"image", "audio", "video"}, kind) || t == "text/plain")
}

// ServeHTTP opens a file at its signed address, without a token. That is an address of the
// app itself, and anybody may have put the file there, so no browser runs anything in it.
func (s *NATSStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
	i, b, err := s.read(r.Context(), key)
	if err != nil {
		fail(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Type", "application/octet-stream")
	if inline(i.ContentType) {
		h.Set("Content-Type", i.ContentType)
	} else if disposition == "" {
		disposition = formatContentDisposition(key[strings.LastIndexByte(key, '/')+1:])
		if t, _, err := mime.ParseMediaType(i.ContentType); err == nil && !strings.Contains(t, "script") && !strings.Contains(t, "html") && !strings.Contains(t, "xml") {
			h.Set("Content-Type", i.ContentType)
		}
	}
	if disposition != "" {
		h.Set("Content-Disposition", disposition)
	}
	if sum, err := base64.StdEncoding.DecodeString(i.MD5Hash); err == nil && len(sum) > 0 {
		h.Set("ETag", `"`+hex.EncodeToString(sum)+`"`)
	}
	// The address is one of the file, whatever is in it by then.
	h.Set("Cache-Control", "private, no-cache")
	http.ServeContent(w, r, "", i.Modified, bytes.NewReader(b))
}
