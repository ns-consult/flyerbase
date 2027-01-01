// Package statebackup copies the streams of a project environment that aren't
// a commit log to object storage, and writes them back: accounts with their
// roles and links, flags, hosting releases, schedules, tasks, the push
// registry, the erasure ledger. The commit logs have the archive
// (internal/archive).
//
// A copy is JetStream's own snapshot of the stream, so events keep their
// sequences and consumers their places. Layout:
//
//	{prefix}/{stream}/{time}/part-000001
//	{prefix}/{stream}/{time}/manifest.json
//
// The manifest is written last. Without one a copy is unfinished and nothing
// reads it.
package statebackup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	// DefaultPrefix is where copies go in the bucket.
	DefaultPrefix = "state"
	// DefaultEvery is how often a changed stream is copied.
	DefaultEvery = 5 * time.Minute
	// DefaultKeep is how long a copy stays once there is a newer one. It has
	// to end well inside the 30 days of an erasure (ADR-0014).
	DefaultKeep = 7 * 24 * time.Hour

	// A copy is always of the whole stream, so a big one is copied less often.
	bigStream = 64 << 20
	bigEvery  = time.Hour
	// Copies of the last hour all stay, then the last of each hour, and past
	// a day the last of each day.
	keepAll    = time.Hour
	keepHourly = 24 * time.Hour
	// An unfinished copy older than this is nobody's work in progress.
	abandoned = 6 * time.Hour

	stamp = "20060102T150405.000Z"
)

// partSize bounds the memory a copy takes. A variable for tests.
var partSize = 4 << 20

// Store is the object storage the copies need. storage.S3 satisfies it.
type Store interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	List(ctx context.Context, prefix string) ([]string, error)
	Delete(ctx context.Context, key string) error
}

// Env is one project environment and where its copies are.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Store        Store
	Prefix       string // empty is DefaultPrefix

	// whole is for a file: the commit logs and the sites' files too.
	whole bool
}

func (e Env) prefix() string {
	if e.Prefix == "" {
		return DefaultPrefix
	}
	return e.Prefix
}

// Manifest describes one copy.
type Manifest struct {
	Stream string    `json:"stream"`
	Time   time.Time `json:"time"` // when the copy began: it lacks nothing older
	Bytes  int64     `json:"bytes"`
	Parts  int       `json:"parts"`
	// Seen tells whether the stream has changed since.
	Seen seen `json:"seen"`
	// Config and State are JetStream's, for the restore.
	Config json.RawMessage `json:"config"`
	State  json.RawMessage `json:"state"`

	dir string
}

type seen struct {
	Config   jetstream.StreamConfig `json:"config"`
	Created  time.Time              `json:"created"`
	Messages uint64                 `json:"messages"`
	Bytes    uint64                 `json:"bytes"`
	First    uint64                 `json:"first"`
	Last     uint64                 `json:"last"`
	Deleted  int                    `json:"deleted"`
}

func (s seen) same(o seen) bool {
	a, err1 := json.Marshal(s)
	b, err2 := json.Marshal(o)
	return err1 == nil && err2 == nil && bytes.Equal(a, b)
}

func look(i *jetstream.StreamInfo) seen {
	return seen{Config: i.Config, Created: i.Created.UTC(), Messages: i.State.Msgs, Bytes: i.State.Bytes,
		First: i.State.FirstSeq, Last: i.State.LastSeq, Deleted: i.State.NumDeleted}
}

// covered says whether a stream belongs to the environment and gets a copy.
// Everything does that isn't named here, so a new kind of stream can't be
// forgotten.
func (e Env) covered(c jetstream.StreamConfig) bool {
	if kv, ok := strings.CutPrefix(c.Name, "KV_"); ok {
		// Key-value buckets don't name their environment in their subjects.
		// Left out: token budgets, the database's last use, open Firestore
		// transactions. All of them are about the present only.
		return slices.ContainsFunc([]string{"ROLLOUTS", "RUNS", "SWARMRUNS"}, func(family string) bool {
			return strings.EqualFold(strings.ReplaceAll(kv, "-", "_"), subject.EnvStream(e.Project, e.Env, family))
		})
	}
	if files, ok := strings.CutPrefix(c.Name, "OBJ_"); ok { // what Hosting and Storage keep without a bucket
		return e.whole && (files == subject.EnvStream(e.Project, e.Env, "SITES") || files == subject.EnvStream(e.Project, e.Env, "FILES"))
	}
	root := subject.Root + "." + e.Project + "." + e.Env + "."
	if len(c.Subjects) == 0 || !strings.HasPrefix(c.Subjects[0], root) {
		return false
	}
	switch family, _, _ := strings.Cut(strings.TrimPrefix(c.Subjects[0], root), "."); family {
	case "db": // a commit log, which the archive copies
		return e.whole
	case "dlq": // failed deliveries, kept for two weeks to look at
		return false
	}
	return true
}

func (e Env) isLog(c jetstream.StreamConfig) bool {
	return len(c.Subjects) > 0 && strings.HasPrefix(c.Subjects[0], subject.Root+"."+e.Project+"."+e.Env+".db.")
}

// streams returns the environment's streams that get a copy, by name.
func (e Env) streams(ctx context.Context) ([]*jetstream.StreamInfo, error) {
	var out []*jetstream.StreamInfo
	l := e.JS.ListStreams(ctx)
	for i := range l.Info() {
		if e.covered(i.Config) {
			out = append(out, i)
		}
	}
	if err := l.Err(); err != nil {
		return nil, fmt.Errorf("list streams: %w", err)
	}
	slices.SortFunc(out, func(a, b *jetstream.StreamInfo) int { return strings.Compare(a.Config.Name, b.Config.Name) })
	return out, nil
}

// copyStream makes one copy.
func (e Env) copyStream(ctx context.Context, i *jetstream.StreamInfo) (*Manifest, error) {
	now := time.Now().UTC()
	m := &Manifest{Stream: i.Config.Name, Time: now, Seen: look(i)}
	m.dir = path.Join(e.prefix(), m.Stream, now.Format(stamp))
	buf := make([]byte, 0, partSize+chunkSize)
	put := func() error {
		m.Parts++
		m.Bytes += int64(len(buf))
		err := e.Store.Put(ctx, m.part(m.Parts), bytes.NewReader(buf), int64(len(buf)), "application/octet-stream")
		buf = buf[:0]
		return err
	}
	var err error
	m.Config, m.State, err = snapshot(ctx, e.JS.Conn(), m.Stream, func(b []byte) error {
		if buf = append(buf, b...); len(buf) >= partSize {
			return put()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(buf) > 0 {
		if err := put(); err != nil {
			return nil, err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return m, e.Store.Put(ctx, path.Join(m.dir, "manifest.json"), bytes.NewReader(b), int64(len(b)), "application/json")
}

func (m *Manifest) part(n int) string { return path.Join(m.dir, fmt.Sprintf("part-%06d", n)) }

// entry is one copy as the listing shows it.
type entry struct {
	stream   string
	time     time.Time
	dir      string
	keys     []string
	finished bool
}

// list returns every copy, by stream and then by time.
func (e Env) list(ctx context.Context) ([]entry, error) {
	keys, err := e.Store.List(ctx, e.prefix()+"/")
	if err != nil {
		return nil, fmt.Errorf("list copies: %w", err)
	}
	slices.Sort(keys)
	var out []entry
	for _, k := range keys {
		parts := strings.Split(strings.TrimPrefix(k, e.prefix()+"/"), "/")
		if len(parts) != 3 {
			continue
		}
		t, err := time.Parse(stamp, parts[1])
		if err != nil {
			continue
		}
		dir := path.Dir(k)
		if n := len(out); n == 0 || out[n-1].dir != dir {
			out = append(out, entry{stream: parts[0], time: t, dir: dir})
		}
		c := &out[len(out)-1]
		c.keys = append(c.keys, k)
		c.finished = c.finished || parts[2] == "manifest.json"
	}
	return out, nil
}

func (e Env) manifest(ctx context.Context, c entry) (*Manifest, error) {
	key := path.Join(c.dir, "manifest.json")
	b, err := e.Store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", key, err)
	}
	m := &Manifest{dir: c.dir}
	if err := json.Unmarshal(b, m); err != nil {
		return nil, fmt.Errorf("read %s: %w", key, err)
	}
	if m.Stream != c.stream {
		return nil, fmt.Errorf("%s is a copy of %q", key, m.Stream)
	}
	return m, nil
}

// Latest returns the newest finished copy of each stream from at or before
// then, and of any time if then is zero.
func (e Env) Latest(ctx context.Context, then time.Time) ([]*Manifest, error) {
	all, err := e.list(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Manifest
	for i, c := range all {
		usable := func(c entry) bool { return c.finished && (then.IsZero() || !c.time.After(then)) }
		if !usable(c) || slices.ContainsFunc(all[i+1:], func(o entry) bool { return o.stream == c.stream && usable(o) }) {
			continue
		}
		m, err := e.manifest(ctx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// expired returns the copies to delete at now.
func expired(all []entry, keep time.Duration, now time.Time) []entry {
	var out []entry
	for i, c := range all {
		age := now.Sub(c.time)
		if !c.finished {
			if age > abandoned {
				out = append(out, c)
			}
			continue
		}
		// The next finished copy of the same stream, which is newer.
		j := i + 1
		for j < len(all) && all[j].stream == c.stream && !all[j].finished {
			j++
		}
		if j == len(all) || all[j].stream != c.stream {
			continue // the newest stays, however old it is
		}
		// A copy stands for the time until the next one, so it is that one's
		// age that counts.
		sameSlot := func(d time.Duration) bool { return all[j].time.Truncate(d).Equal(c.time.Truncate(d)) }
		if now.Sub(all[j].time) > keep || age > keepAll && sameSlot(time.Hour) || age > keepHourly && sameSlot(keepHourly) {
			out = append(out, c)
		}
	}
	return out
}

var meter = otel.Meter("github.com/ns-consult/flyerbase/statebackup")

// Worker keeps the copies fresh.
type Worker struct {
	Env
	Every time.Duration // 0 is DefaultEvery
	Keep  time.Duration // 0 is DefaultKeep

	mu    sync.Mutex
	last  map[string]*Manifest
	fresh map[string]time.Time // when each stream's copy last had all there was
}

// Check says what is wrong with the settings.
func (w *Worker) Check() error {
	if w.Every < 0 || w.Keep != 0 && w.Keep < keepHourly {
		return fmt.Errorf("state backup: copies every %s that stay %s: they have to stay %s or longer", w.Every, w.Keep, keepHourly)
	}
	return nil
}

// Run copies what has changed, every Every, until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.Check(); err != nil {
		return err
	}
	every, keep := cmp.Or(w.Every, DefaultEvery), cmp.Or(w.Keep, DefaultKeep)
	age, err := meter.Float64ObservableGauge("flyerbase.state_backup.age", metric.WithUnit("s"),
		metric.WithDescription("Time since the stream's copy in object storage last held all of it"))
	if err != nil {
		return err
	}
	reg, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		for s, t := range w.fresh {
			o.ObserveFloat64(age, time.Since(t).Seconds(), metric.WithAttributes(attribute.String("stream", s)))
		}
		return nil
	}, age)
	if err != nil {
		return err
	}
	defer func() { _ = reg.Unregister() }()

	var pruned time.Time
	for {
		if n, err := w.Once(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "state backup", "copied", n, "err", err)
		} else if n > 0 {
			slog.InfoContext(ctx, "state backup", "copied", n)
		}
		if time.Since(pruned) > time.Hour {
			if err := w.prune(ctx, keep); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "state backup: delete old copies", "err", err)
			} else {
				pruned = time.Now()
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

// Once copies each stream that has changed since its last copy and returns
// how many. One that fails doesn't keep the others from theirs.
func (w *Worker) Once(ctx context.Context) (int, error) {
	if w.last == nil {
		ms, err := w.Latest(ctx, time.Time{})
		if err != nil {
			return 0, err
		}
		w.last = map[string]*Manifest{}
		w.mu.Lock()
		w.fresh = map[string]time.Time{}
		for _, m := range ms {
			w.last[m.Stream] = m
		}
		w.mu.Unlock()
	}
	now := time.Now()
	infos, err := w.streams(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	n := 0
	exists := map[string]bool{}
	for _, i := range infos {
		name := i.Config.Name
		exists[name] = true
		last := w.last[name]
		if last != nil {
			w.freshAt(name, last.Time, false)
		} else {
			w.freshAt(name, i.Created, false)
		}
		if last != nil && last.Seen.same(look(i)) {
			w.freshAt(name, now, true)
			continue
		}
		if last != nil && i.State.Bytes > bigStream && now.Sub(last.Time) < bigEvery {
			continue
		}
		// A new, empty stream over a copy that has something is what a loss
		// looks like. Its copy would become the newest, and the one to restore.
		if last != nil && last.Seen.Last > i.State.LastSeq {
			errs = append(errs, fmt.Errorf("%s ends at %d and its copy of %s at %d: not copied. Restore it (flyerbase state restore), or delete the copies under %s",
				name, i.State.LastSeq, last.Time.Format(time.RFC3339), last.Seen.Last, path.Join(w.prefix(), name)))
			continue
		}
		m, err := w.copyStream(ctx, i)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		w.last[name] = m
		w.freshAt(name, m.Time, true)
		n++
	}
	w.mu.Lock()
	for s := range w.fresh {
		if !exists[s] {
			delete(w.fresh, s)
		}
	}
	w.mu.Unlock()
	return n, errors.Join(errs...)
}

// freshAt notes when a stream's copy had all of it; without force only if
// nothing is known yet.
func (w *Worker) freshAt(stream string, t time.Time, force bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.fresh[stream]; force || !ok {
		w.fresh[stream] = t
	}
}

func (w *Worker) prune(ctx context.Context, keep time.Duration) error {
	all, err := w.list(ctx)
	if err != nil {
		return err
	}
	for _, c := range expired(all, keep, time.Now()) {
		// The manifest goes first, so that what is left is no copy.
		slices.SortFunc(c.keys, func(a, b string) int {
			return strings.Compare(path.Base(a), path.Base(b)) // manifest.json < part-
		})
		for _, k := range c.keys {
			if err := w.Store.Delete(ctx, k); err != nil {
				return fmt.Errorf("delete %s: %w", k, err)
			}
		}
	}
	return nil
}

// ErrNotEmpty means that a stream to restore has events in it.
var ErrNotEmpty = errors.New("the stream already holds events")

// RestoreOptions says how to write a copy back.
type RestoreOptions struct {
	Replicas int  // 0 keeps the copy's
	Replace  bool // delete a stream that holds events
}

// Restore makes a stream from its copy. An empty stream in its place, as a
// service makes when it starts, is deleted. One that holds just what the copy
// does stays, so a restore that was cut short can run again.
func (e Env) Restore(ctx context.Context, m *Manifest, o RestoreOptions) error {
	s, err := e.JS.Stream(ctx, m.Stream)
	switch {
	case errors.Is(err, jetstream.ErrStreamNotFound):
	case err != nil:
		return err
	case !o.Replace:
		if now := look(s.CachedInfo()); now.Last > 0 {
			var was jetstream.StreamState
			if err := json.Unmarshal(m.State, &was); err != nil {
				return err
			}
			if now.First == was.FirstSeq && now.Last == was.LastSeq && now.Messages == was.Msgs {
				return nil
			}
			return fmt.Errorf("%s: %w", m.Stream, ErrNotEmpty)
		}
	}
	config := m.Config
	if o.Replicas > 0 {
		var c map[string]json.RawMessage
		if err := json.Unmarshal(config, &c); err != nil {
			return err
		}
		c["num_replicas"] = fmt.Appendf(nil, "%d", o.Replicas)
		if config, err = json.Marshal(c); err != nil {
			return err
		}
	}
	// Read a first part before anything is deleted.
	n := 0
	read := func() ([]byte, error) {
		if n == m.Parts {
			return nil, nil
		}
		n++
		b, err := e.Store.Get(ctx, m.part(n))
		if err == nil && len(b) == 0 {
			err = errors.New("it is empty")
		}
		if err != nil {
			return nil, fmt.Errorf("part %d of %d: %w", n, m.Parts, err)
		}
		return b, nil
	}
	first, err := read()
	if err != nil {
		return fmt.Errorf("%s: %w", m.Stream, err)
	}
	if s != nil {
		if err := e.JS.DeleteStream(ctx, m.Stream); err != nil {
			return fmt.Errorf("delete %s: %w", m.Stream, err)
		}
	}
	err = restore(ctx, e.JS.Conn(), m.Stream, config, m.State, func() ([]byte, error) {
		if b := first; b != nil {
			first = nil
			return b, nil
		}
		return read()
	})
	if err != nil {
		return fmt.Errorf("restore %s: %w", m.Stream, err)
	}
	return nil
}
