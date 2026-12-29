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
// as soon as the event lands. Taking a channel down is a
// dev.flyerbase.hosting.v1.removed event on the same subject. A move can also
// give a preview an end, from which on it is as one that was taken down.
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

// History is how many pointer moves and removals the stream keeps per channel.
const History = 50

// Live is the channel of a site itself, which can't be removed.
const Live = "live"

var namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// Errors.
var (
	ErrInvalid  = errors.New("invalid release")
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("channel moved concurrently; try again")
	ErrLive     = errors.New("the live channel is the site itself and is never taken down")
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
	if path.Ext(p) == ".webmanifest" {
		return "application/manifest+json" // Go only knows it from the system's list, if there is one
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
	// Expires is when the channel ends by itself, a whole second in UTC. The
	// zero time means never.
	Expires time.Time `json:"expires,omitzero"`
}

// ended says whether the channel's end has come.
func (r Released) ended() bool {
	return !r.Expires.IsZero() && !time.Now().Before(r.Expires)
}

// Removed is the data of a hosting.v1.removed event: a channel that served
// PreviousRelease was taken down.
type Removed struct {
	Site            string `json:"site"`
	Channel         string `json:"channel"`
	PreviousRelease string `json:"previousRelease"`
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

// StreamConfig keeps History moves and removals per channel.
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

// Pointer is one move of a channel, or its removal.
type Pointer struct {
	Released
	// Removed is set when the channel was taken down. Release is empty
	// then, and PreviousRelease is what the channel served.
	Removed  bool         `json:"removed,omitempty"`
	Sequence uint64       `json:"sequence"`
	Event    *event.Event `json:"-"`
}

// gone says whether the channel was taken down or has ended.
func (p *Pointer) gone() bool { return p.Removed || p.ended() }

func decode(data []byte, seq uint64) (*Pointer, error) {
	var ev event.Event
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, err
	}
	p := &Pointer{Removed: ev.Type == event.HostingRemoved, Sequence: seq, Event: &ev}
	if err := json.Unmarshal(ev.Data, &p.Released); err != nil {
		return nil, err
	}
	return p, nil
}

// Current is the release a channel serves. A channel that was taken down or
// has ended is ErrNotFound, like one that never was.
func (e Env) Current(ctx context.Context, site, channel string) (*Pointer, error) {
	p, err := e.last(ctx, site, channel)
	if err != nil {
		return nil, err
	}
	if p.gone() {
		return nil, noChannel(site, channel)
	}
	return p, nil
}

func noChannel(site, channel string) error {
	return fmt.Errorf("%w: channel %s of %s", ErrNotFound, channel, site)
}

// last is the newest event of a channel, a move or its removal.
func (e Env) last(ctx context.Context, site, channel string) (*Pointer, error) {
	st, err := e.JS.Stream(ctx, e.Stream())
	if err != nil {
		return nil, err
	}
	m, err := st.GetLastMsgForSubject(ctx, e.Subject(site, channel))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, noChannel(site, channel)
	}
	if err != nil {
		return nil, err
	}
	return decode(m.Data, m.Sequence)
}

// Release points channel at release, which must be stored. It returns nil
// and no error when the channel already serves it. The channel's end stays as
// it is.
func (e Env) Release(ctx context.Context, site, channel, release string, o event.Origin) (*Pointer, error) {
	return e.move(ctx, site, channel, release, o, "", nil, nil)
}

// ReleaseUntil is Release, but it also sets when the channel ends: at expires,
// or never if that is the zero time. It returns nil and no error when the
// channel already serves release with this end. The channel live is refused an
// end.
func (e Env) ReleaseUntil(ctx context.Context, site, channel, release string, expires time.Time, o event.Origin) (*Pointer, error) {
	if channel == Live && !expires.IsZero() {
		return nil, fmt.Errorf("%s/%s: %w", site, channel, ErrLive)
	}
	return e.move(ctx, site, channel, release, o, "", nil, &expires)
}

// Rollback points channel back at an earlier release; empty means the one
// before the current one. The channel's end stays as it is.
func (e Env) Rollback(ctx context.Context, site, channel, release string, o event.Origin) (*Pointer, error) {
	var cur *Pointer
	if release == "" {
		var err error
		if cur, err = e.Current(ctx, site, channel); err != nil {
			return nil, err
		}
		if release, err = cur.earlier(); err != nil {
			return nil, err
		}
	}
	return e.move(ctx, site, channel, release, o, release, cur, nil)
}

// earlier is the release that a rollback goes back to if none is named.
func (p *Pointer) earlier() (string, error) {
	if p.PreviousRelease == "" {
		return "", fmt.Errorf("%w: %s/%s has no earlier release", ErrNotFound, p.Site, p.Channel)
	}
	return p.PreviousRelease, nil
}

// move points channel at release. from is what the caller took the channel to
// be when it chose the release: if the channel has changed since, the move is
// ErrConflict. nil means what it is when move starts, so that a removal that
// lands while the manifest is read isn't undone. expires is the channel's new
// end; nil leaves the one that it has.
func (e Env) move(ctx context.Context, site, channel, release string, o event.Origin, rollback string, from *Pointer, expires *time.Time) (*Pointer, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	if err := ValidName("channel", channel); err != nil {
		return nil, err
	}
	cur := from
	if cur == nil {
		var err error
		if cur, err = e.last(ctx, site, channel); err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	m, err := e.Manifest(ctx, site, release)
	if err != nil {
		return nil, err
	}
	r := Released{Site: site, Channel: channel, Release: release, Files: len(m.Files), RolledBackTo: rollback}
	if expires != nil {
		r.Expires = *expires
	}
	var lastSeq uint64
	if cur != nil {
		lastSeq = cur.Sequence
		// Its end may have come while the manifest was read.
		gone := cur.gone()
		if gone && from != nil {
			return nil, noChannel(site, channel)
		}
		if !gone && expires == nil {
			r.Expires = cur.Expires
		}
		if !gone && cur.Release == release && cur.Expires.Equal(r.Expires) {
			// Nothing to publish, so nothing would tell of a change since.
			now, err := e.last(ctx, site, channel)
			if err != nil {
				return nil, err
			}
			if now.Sequence != lastSeq {
				return nil, ErrConflict
			}
			return nil, nil
		}
		switch {
		case gone:
		case cur.Release == release:
			// Only the end is new, so a rollback still goes to the release before.
			r.PreviousRelease = cur.PreviousRelease
		default:
			r.PreviousRelease = cur.Release
		}
	}
	ev, seq, err := e.publish(ctx, event.HostingReleased, site, channel, o, r, lastSeq)
	if err != nil {
		return nil, err
	}
	return &Pointer{Released: r, Sequence: seq, Event: ev}, nil
}

// Remove takes a channel down: the hosting servers stop serving it, and
// Channels no longer lists it, until the next Release. The channel live is
// refused. Releases stay stored.
func (e Env) Remove(ctx context.Context, site, channel string, o event.Origin) (*Removed, error) {
	if err := ValidName("site", site); err != nil {
		return nil, err
	}
	if err := ValidName("channel", channel); err != nil {
		return nil, err
	}
	if channel == Live {
		return nil, fmt.Errorf("%s/%s: %w", site, channel, ErrLive)
	}
	cur, err := e.Current(ctx, site, channel)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, noChannel(site, channel)
	}
	if err != nil {
		return nil, err
	}
	r := Removed{Site: site, Channel: channel, PreviousRelease: cur.Release}
	if _, _, err := e.publish(ctx, event.HostingRemoved, site, channel, o, r, cur.Sequence); err != nil {
		return nil, err
	}
	return &r, nil
}

// publish appends an event to a channel's subject if lastSeq is still the
// subject's last sequence, and is ErrConflict otherwise.
func (e Env) publish(ctx context.Context, typ, site, channel string, o event.Origin, data any, lastSeq uint64) (*event.Event, uint64, error) {
	ev, err := event.New(typ, "sites/"+site+"/channels/"+channel, o, data)
	if err != nil {
		return nil, 0, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, 0, err
	}
	msg := nats.NewMsg(e.Subject(site, channel))
	msg.Data = body
	msg.Header.Set(nats.MsgIdHdr, ev.ID)
	msg.Header.Set(jetstream.ExpectedLastSubjSeqHeader, strconv.FormatUint(lastSeq, 10))
	ack, err := e.JS.PublishMsg(ctx, msg)
	var apiErr *jetstream.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence ||
		apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequenceConstant || apiErr.ErrorCode == 10164) {
		return nil, 0, ErrConflict
	}
	if err != nil {
		return nil, 0, err
	}
	return ev, ack.Sequence, nil
}

// History lists a channel's kept moves and removals, oldest first, also of
// a channel that was taken down or has ended.
func (e Env) History(ctx context.Context, site, channel string) ([]Pointer, error) {
	cur, err := e.last(ctx, site, channel)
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

// Channels lists a site's channels with their current release, without those
// that were taken down or have ended.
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
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, nil
}
