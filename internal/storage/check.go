package storage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"golang.org/x/sync/errgroup"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// What Check says of a file that isn't as the storage stream has it. The
// first three mean that something is lost, or back that shouldn't be.
const (
	// FileMissing is a file that the stream has and the store hasn't.
	FileMissing = "missing"
	// FileOlder is one whose content in the store is from before the
	// stream's last upload of it.
	FileOlder = "older"
	// FileReturned is one that was deleted, and that the store has.
	FileReturned = "returned"
	// FileNewer is one that was uploaded after the last event about it.
	FileNewer = "newer"
	// FileUnrecorded is one that no event names: its event is lost, or it was
	// registered without one.
	FileUnrecorded = "unrecorded"
	// FileUnregistered was copied into the store and never registered, or lost
	// the mark of it in a copy that didn't keep metadata.
	FileUnregistered = "unregistered"
)

// CheckOptions are the options of Check.
type CheckOptions struct {
	// Bucket and Prefix are where to look. Without a bucket, all that the
	// stream names.
	Bucket, Prefix string
	// OnFile is called for each file that isn't as the stream has it, sorted
	// by name within a bucket.
	OnFile func(CheckedFile)
	// PageSize is how many names are listed at a time. Default 1000.
	PageSize int
}

// CheckedFile is a file that isn't as the stream has it.
type CheckedFile struct {
	Bucket  string `json:"bucket"`
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	// Recorded is when the last event about it was written, if there is one.
	Recorded *time.Time `json:"recorded,omitempty"`
	// Written is when the store wrote the file it has, if it has one.
	Written *time.Time `json:"written,omitempty"`
}

// CheckReport counts the files by what Check found.
type CheckReport struct {
	Same         int `json:"same"` // as the stream has them
	Missing      int `json:"missing"`
	Older        int `json:"older"`
	Returned     int `json:"returned"`
	Newer        int `json:"newer"`
	Unrecorded   int `json:"unrecorded"`
	Unregistered int `json:"unregistered"`
}

// Lost counts the files that are gone, too old, or back after a delete.
func (r CheckReport) Lost() int { return r.Missing + r.Older + r.Returned }

func (r *CheckReport) add(outcome string) {
	switch outcome {
	case "":
		r.Same++
	case FileMissing:
		r.Missing++
	case FileOlder:
		r.Older++
	case FileReturned:
		r.Returned++
	case FileNewer:
		r.Newer++
	case FileUnrecorded:
		r.Unrecorded++
	case FileUnregistered:
		r.Unregistered++
	}
}

// recorded is what the stream's last event says of a file.
type recorded struct {
	generation string
	md5Hash    string
	size       int64
	at         time.Time
	deleted    bool
}

// same reports whether the store's file has the recorded content, as far as
// the store tells.
func (r *recorded) same(info Info) bool {
	return info.Size == r.size && (info.MD5Hash == "" || r.md5Hash == "" || info.MD5Hash == r.md5Hash)
}

// Check compares the files in the store with the last event about each in the
// storage stream. After a loss the two are restored from copies of different
// moments, and neither says so by itself. It changes nothing. A file that
// changes meanwhile is looked at a second time.
func (a *API) Check(ctx context.Context, opts CheckOptions) (CheckReport, error) {
	var rep CheckReport
	reg, ok := a.Blobs.(Registry)
	if !ok {
		return rep, fmt.Errorf("%w: this store cannot list objects", ErrBadInput)
	}
	if opts.Bucket != "" {
		if _, err := subject.Object(a.Project, a.Env, opts.Bucket, "x"); err != nil {
			return rep, fmt.Errorf("%w: %w", ErrBadInput, err)
		}
	}
	s, err := a.JS.Stream(ctx, subject.EnvStream(a.Project, a.Env, "STORAGE"))
	if err != nil {
		return rep, fmt.Errorf("the storage stream: %w", err)
	}
	buckets, err := a.recorded(ctx, s, opts.Bucket, opts.Prefix)
	if err != nil {
		return rep, err
	}
	if opts.Bucket != "" && buckets[opts.Bucket] == nil {
		buckets[opts.Bucket] = map[string]recorded{}
	}
	names := make([]string, 0, len(buckets))
	for b := range buckets {
		names = append(names, b)
	}
	slices.Sort(names)
	for _, b := range names {
		if err := a.checkBucket(ctx, s, reg, b, buckets[b], opts, &rep); err != nil {
			return rep, fmt.Errorf("bucket %s: %w", b, err)
		}
	}
	return rep, nil
}

// recorded reads the last event about each file, by bucket and name.
func (a *API) recorded(ctx context.Context, s jetstream.Stream, bucket, prefix string) (map[string]map[string]recorded, error) {
	out := map[string]map[string]recorded{}
	of := bucket
	if of == "" {
		of = "*"
	}
	filter := fmt.Sprintf("%s.%s.%s.bucket.%s.obj.>", subject.Root, a.Project, a.Env, of)
	c, err := s.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter}, DeliverPolicy: jetstream.DeliverLastPerSubjectPolicy})
	if err != nil {
		return nil, fmt.Errorf("read the storage stream: %w", err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the storage stream: %w", err)
	}
	if info.NumPending == 0 {
		return out, nil
	}
	msgs, err := c.Messages()
	if err != nil {
		return nil, fmt.Errorf("read the storage stream: %w", err)
	}
	defer msgs.Stop()
	for {
		m, err := msgs.Next(jetstream.NextContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("read the storage stream: %w", err)
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		d, rec, err := readRecorded(m.Data(), md.Timestamp)
		if err != nil {
			return nil, fmt.Errorf("event %d: %w", md.Sequence.Stream, err)
		}
		if strings.HasPrefix(d.Name, prefix) {
			if out[d.Bucket] == nil {
				out[d.Bucket] = map[string]recorded{}
			}
			out[d.Bucket][d.Name] = rec
		}
		if md.NumPending == 0 {
			return out, nil
		}
	}
}

func readRecorded(msg []byte, stored time.Time) (event.ObjectData, recorded, error) {
	var d event.ObjectData
	var ev event.Event
	if err := json.Unmarshal(msg, &ev); err != nil {
		return d, recorded{}, err
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return d, recorded{}, err
	}
	at := ev.Time
	if at.IsZero() { // stored is the time of the restore after one
		at = stored
	}
	return d, recorded{generation: d.Generation, md5Hash: d.MD5Hash, size: d.Size, at: at.UTC(), deleted: ev.Type == event.ObjectDeleted}, nil
}

// checkBucket compares one bucket, page by page, with what is recorded.
func (a *API) checkBucket(ctx context.Context, s jetstream.Stream, reg Registry, bucket string, recs map[string]recorded, opts CheckOptions, rep *CheckReport) error {
	size := opts.PageSize
	if size <= 0 {
		size = 1000
	}
	base := key(bucket, "")
	var odd []CheckedFile
	var mu sync.Mutex
	look := func(ctx context.Context, name string, rec *recorded) error {
		f, err := a.checkFile(ctx, s, reg, bucket, name, rec)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if f == nil {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		rep.add(f.Outcome)
		if f.Outcome != "" {
			odd = append(odd, *f)
		}
		return nil
	}
	seen := make(map[string]bool, len(recs))
	for after := ""; ; {
		keys, err := reg.ListPage(ctx, base+opts.Prefix, after, size)
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for _, k := range keys {
			name := strings.TrimPrefix(k, base)
			var rec *recorded
			if r, ok := recs[name]; ok {
				rec, seen[name] = &r, true
			}
			g.Go(func() error { return look(gctx, name, rec) })
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if len(keys) < size {
			break
		}
		after = keys[len(keys)-1]
	}
	// What the store didn't list: right for a deleted file, else it is gone.
	for name, rec := range recs {
		if seen[name] || rec.deleted {
			continue
		}
		if err := look(ctx, name, &rec); err != nil {
			return err
		}
	}
	slices.SortFunc(odd, func(x, y CheckedFile) int { return cmp.Compare(x.Name, y.Name) })
	if opts.OnFile != nil {
		for _, f := range odd {
			opts.OnFile(f)
		}
	}
	return nil
}

// checkFile says how one file differs, with an empty outcome if it doesn't,
// and nil if there is no such file any more.
func (a *API) checkFile(ctx context.Context, s jetstream.Stream, reg Registry, bucket, name string, rec *recorded) (*CheckedFile, error) {
	for again := false; ; again = true {
		info, err := reg.Stat(ctx, key(bucket, name))
		there := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		f := &CheckedFile{Bucket: bucket, Name: name, Outcome: differs(rec, info, there)}
		if rec != nil {
			f.Recorded = &rec.at
		}
		if there {
			f.Written = &info.Written
		}
		switch {
		case !there && (rec == nil || rec.deleted):
			return nil, nil
		case f.Outcome == "" || again:
			return f, nil
		}
		// It may have been uploaded or deleted since its event was read.
		subj, err := a.check(bucket, name)
		if err != nil { // a key that no upload can have made, so no event has it
			return f, nil //nolint:nilerr // the outcome says it
		}
		m, err := s.GetLastMsgForSubject(ctx, subj)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			rec = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		_, r, err := readRecorded(m.Data, m.Time)
		if err != nil {
			return nil, err
		}
		rec = &r
	}
}

// differs compares a file with its last event. A generation is the ID of the
// event that made it, and those sort by time.
func differs(rec *recorded, info Info, there bool) string {
	switch {
	case !there && rec != nil && !rec.deleted:
		return FileMissing
	case !there:
		return ""
	case rec == nil && info.Generation == "":
		return FileUnregistered
	case rec == nil:
		return FileUnrecorded
	case info.Generation > rec.generation && rec.generation != "":
		return FileNewer
	case rec.deleted:
		return FileReturned
	case info.Generation == "" && rec.generation != "" && rec.same(info):
		return FileUnregistered
	case info.Generation < rec.generation:
		return FileOlder
	}
	return ""
}
