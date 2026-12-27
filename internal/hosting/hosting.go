// Package hosting is Flyerbase Hosting (issue #152): static sites served
// from immutable releases, with channels as movable pointers.
//
// A release is a manifest of the site's files, each stored once in object
// storage under its SHA-256, so a file shared by many releases is uploaded
// once. The release id is the manifest's own hash: deploying the same files
// again is the same release. A channel (live, pr-12, ...) points at a
// release; moving it is a dev.flyerbase.hosting.v1.released event on the
// env's hosting stream, one subject per site and channel, so the subject's
// last message is the channel's current release and earlier ones are its
// history. The hosting server follows the stream and serves the new release
// as soon as the event lands.
package hosting

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Blobs is the object store releases live in; *storage.S3 satisfies it.
type Blobs interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Head(ctx context.Context, key string) (int64, string, error)
	Get(ctx context.Context, key string) ([]byte, error)
}

// MaxFile is the largest file a release may hold.
const MaxFile = 32 << 20

// History is how many pointer moves the stream keeps per channel.
const History = 50

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Errors.
var (
	ErrInvalid  = errors.New("invalid release")
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("channel moved concurrently; try again")
)

// ValidName checks a site or channel name.
func ValidName(kind, name string) error {
	if !namePattern.MatchString(name) || len(name) > 63 {
		return fmt.Errorf("%w: %s name %q: use lower case letters, digits and -", ErrInvalid, kind, name)
	}
	return nil
}

// File is one file of a release.
type File struct {
	Hash        string `json:"sha256"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
}

// Manifest is a release: its files by URL path, such as /index.html.
type Manifest struct {
	Files map[string]File `json:"files"`
	// Config is the site's redirects, rewrites and headers.
	Config *Config `json:"config,omitempty"`
}

// ID is the release id, a hash of the manifest.
func (m *Manifest) ID() string {
	raw, _ := json.Marshal(m) // map keys marshal sorted
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// Scan builds the manifest of a directory tree. Hidden files and
// directories (a leading dot) are left out.
func Scan(dir string) (*Manifest, map[string]string, error) {
	m, local, _, err := ScanIgnoring(dir, nil)
	return m, local, err
}

// ScanIgnoring is Scan without the files that ig names, and says how many
// those were.
func ScanIgnoring(dir string, ig *Ignore) (*Manifest, map[string]string, int, error) {
	ignored := 0
	m := &Manifest{Files: map[string]File{}}
	local := map[string]string{} // URL path -> file on disk
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") && p != dir {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		urlPath := "/" + filepath.ToSlash(rel)
		if ig.match(urlPath) {
			ignored++
			return nil
		}
		raw, err := readLimited(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		m.Files[urlPath] = File{Hash: hex.EncodeToString(sum[:]), Size: int64(len(raw)), ContentType: contentType(urlPath)}
		local[urlPath] = p
		return nil
	})
	if err != nil {
		return nil, nil, 0, err
	}
	if len(m.Files) == 0 {
		if ignored > 0 {
			return nil, nil, ignored, fmt.Errorf("%w: the config's ignore list names every file in %s", ErrInvalid, dir)
		}
		return nil, nil, 0, fmt.Errorf("%w: %s has no files", ErrInvalid, dir)
	}
	return m, local, ignored, nil
}

func readLimited(p string) ([]byte, error) {
	raw, err := os.ReadFile(p) //nolint:gosec // the deploy reads the directory it was given
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxFile {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrInvalid, p, MaxFile)
	}
	return raw, nil
}

func contentType(p string) string {
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// Released is the data of a hosting.v1.released event: a channel now
// serves release.
type Released struct {
	Site            string `json:"site"`
	Channel         string `json:"channel"`
	Release         string `json:"release"`
	PreviousRelease string `json:"previousRelease,omitempty"`
	Files           int    `json:"files"`
	// RolledBackTo is set when the move restored an earlier release.
	RolledBackTo string `json:"rolledBackTo,omitempty"`
}

// Env is one project env's sites.
type Env struct {
	JS           jetstream.JetStream
	Blobs        Blobs
	Project, Env string
	Replicas     int
	// Prefix is the key prefix of hosting objects in the bucket. The
	// default, _hosting, is not a valid Storage API bucket name, so the
	// Storage API can never read or write release objects.
	Prefix string
}

func (e Env) prefix() string {
	if e.Prefix == "" {
		return "_hosting"
	}
	return e.Prefix
}

// BlobKey is where a file's bytes live.
func (e Env) BlobKey(site, hash string) string {
	return fmt.Sprintf("%s/sites/%s/blobs/%s", e.prefix(), site, hash)
}

// ManifestKey is where a release's manifest lives.
func (e Env) ManifestKey(site, release string) string {
	return fmt.Sprintf("%s/sites/%s/releases/%s.json", e.prefix(), site, release)
}

// Stream is the stream name.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "HOSTING") }

// Subject is where a channel's pointer moves are published.
func (e Env) Subject(site, channel string) string {
	return fmt.Sprintf("%s.%s.%s.hosting.%s.%s", subject.Root, e.Project, e.Env, site, channel)
}

// StreamConfig keeps History moves per channel.
func (e Env) StreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:              e.Stream(),
		Subjects:          []string{e.Subject("*", "*")},
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		MaxMsgsPerSubject: History,
	}
}

// Ensure creates or updates the stream.
func (e Env) Ensure(ctx context.Context) error {
	_, err := e.JS.CreateOrUpdateStream(ctx, e.StreamConfig())
	return err
}

// Create creates the stream if it is missing and leaves an existing one.
func (e Env) Create(ctx context.Context) error {
	_, err := e.JS.CreateStream(ctx, e.StreamConfig())
	if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
		return nil
	}
	return err
}

// Upload stores a release: every file whose hash is not stored yet, then
// the manifest. It returns the release id and how many files it uploaded.
// local maps each URL path to the file on disk, as Scan returns it.
func (e Env) Upload(ctx context.Context, site string, m *Manifest, local map[string]string) (string, int, error) {
	if err := ValidName("site", site); err != nil {
		return "", 0, err
	}
	if _, err := m.Config.compile(); err != nil {
		return "", 0, err
	}
	uploaded := 0
	done := map[string]bool{}
	for _, p := range slices.Sorted(maps.Keys(m.Files)) {
		f := m.Files[p]
		if done[f.Hash] {
			continue
		}
		done[f.Hash] = true
		key := e.BlobKey(site, f.Hash)
		if _, _, err := e.Blobs.Head(ctx, key); err == nil {
			continue
		} else if !errors.Is(err, storage.ErrNotFound) {
			return "", uploaded, err
		}
		raw, err := readLimited(local[p])
		if err != nil {
			return "", uploaded, err
		}
		if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != f.Hash {
			return "", uploaded, fmt.Errorf("%w: %s changed while deploying", ErrInvalid, local[p])
		}
		if err := e.Blobs.Put(ctx, key, bytes.NewReader(raw), int64(len(raw)), f.ContentType); err != nil {
			return "", uploaded, err
		}
		uploaded++
	}
	id := m.ID()
	raw, _ := json.Marshal(m)
	if err := e.Blobs.Put(ctx, e.ManifestKey(site, id), bytes.NewReader(raw), int64(len(raw)), "application/json"); err != nil {
		return "", uploaded, err
	}
	return id, uploaded, nil
}

// Manifest reads a stored release.
func (e Env) Manifest(ctx context.Context, site, release string) (*Manifest, error) {
	raw, err := e.Blobs.Get(ctx, e.ManifestKey(site, release))
	if errors.Is(err, storage.ErrNotFound) {
		return nil, fmt.Errorf("%w: release %s of %s", ErrNotFound, release, site)
	}
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Pointer is one move of a channel.
type Pointer struct {
	Released
	Sequence uint64       `json:"sequence"`
	Event    *event.Event `json:"-"`
}

func decode(data []byte, seq uint64) (*Pointer, error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	p := &Pointer{Sequence: seq, Event: &ev}
	if err := json.Unmarshal(ev.Data, &p.Released); err != nil {
		return nil, err
	}
	return p, nil
}

// Current is the release a channel serves.
func (e Env) Current(ctx context.Context, site, channel string) (*Pointer, error) {
	st, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	m, err := st.GetLastMsgForSubject(ctx, e.Subject(site, channel))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, fmt.Errorf("%w: channel %s of %s", ErrNotFound, channel, site)
	}
	if err != nil {
		return nil, err
	}
	return decode(m.Data, m.Sequence)
}

// Release points channel at release, which must be stored. It returns nil
// and no error when the channel already serves it.
func (e Env) Release(ctx context.Context, site, channel, release string, o event.Origin) (*Pointer, error) {
	return e.move(ctx, site, channel, release, o, "")
}

// Rollback points channel back at an earlier release; empty means the one
// before the current one.
func (e Env) Rollback(ctx context.Context, site, channel, release string, o event.Origin) (*Pointer, error) {
	if release == "" {
		cur, err := e.Current(ctx, site, channel)
		if err != nil {
			return nil, err
		}
		if cur.PreviousRelease == "" {
			return nil, fmt.Errorf("%w: %s/%s has no earlier release", ErrNotFound, site, channel)
		}
		release = cur.PreviousRelease
	}
	return e.move(ctx, site, channel, release, o, release)
}

func (e Env) move(ctx context.Context, site, channel, release string, o event.Origin, rollback string) (*Pointer, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	if err := ValidName("channel", channel); err != nil {
		return nil, err
	}
	m, err := e.Manifest(ctx, site, release)
	if err != nil {
		return nil, err
	}
	r := Released{Site: site, Channel: channel, Release: release, Files: len(m.Files), RolledBackTo: rollback}
	var lastSeq uint64
	cur, err := e.Current(ctx, site, channel)
	switch {
	case err == nil:
		if cur.Release == release {
			return nil, nil
		}
		r.PreviousRelease, lastSeq = cur.Release, cur.Sequence
	case !errors.Is(err, ErrNotFound):
		return nil, err
	}
	ev, err := event.New(event.HostingReleased, "sites/"+site+"/channels/"+channel, o, r)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	msg := nats.NewMsg(e.Subject(site, channel))
	msg.Data = body
	msg.Header.Set(nats.MsgIdHdr, ev.ID)
	msg.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(lastSeq, 10))
	ack, err := e.JS.PublishMsg(ctx, msg)
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
		apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant || apiErr.ErrorCode == 10164) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	return &Pointer{Released: r, Sequence: ack.Sequence, Event: ev}, nil
}

// History lists a channel's kept moves, oldest first.
func (e Env) History(ctx context.Context, site, channel string) ([]Pointer, error) {
	cur, err := e.Current(ctx, site, channel)
	if err != nil {
		return nil, err
	}
	c, err := e.JS.OrderedConsumer(ctx, e.Stream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{e.Subject(site, channel)}, DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		return nil, err
	}
	var out []Pointer
	for {
		m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			return nil, err
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		p, err := decode(m.Data(), md.Sequence.Stream)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
		if md.Sequence.Stream >= cur.Sequence {
			return out, nil
		}
	}
}

// Channels lists a site's channels with their current release.
func (e Env) Channels(ctx context.Context, site string) ([]Pointer, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	st, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(e.Subject(site, "*")))
	if err != nil {
		return nil, err
	}
	prefix := e.Subject(site, "")
	var out []Pointer
	for _, subj := range slices.Sorted(maps.Keys(info.State.Subjects)) {
		p, err := e.Current(ctx, site, strings.TrimPrefix(subj, prefix))
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, nil
}
