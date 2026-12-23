package storage

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// ErasePrincipal is who erasure deletes objects as.
var ErasePrincipal = caller.Principal{AuthType: event.AuthSystem, ID: "flyerbase-erasure"}

// ErrReadersBehind means a durable reader of the storage stream has not
// passed an object's last event, so its earlier events cannot go yet.
var ErrReadersBehind = errors.New("storage: a reader of the storage stream has not passed the object's last event")

// Erased is what Erase did to one object.
type Erased struct {
	// Deleted is true if the bytes were there and are now gone.
	Deleted bool
	// Removed counts the earlier object events secure-deleted.
	Removed int
}

// Erase removes an object for good, for erasure (ADR-0014): without
// rules, it deletes the bytes and appends object.v1.deleted like Delete,
// then, once every durable reader of the storage stream has passed that
// event, secure-deletes the object's earlier events, which name what was
// uploaded and by whom. The deleted event stays as the subject's last
// message. Erasing a missing object only scrubs its events. wait bounds
// the wait for readers.
func (a *API) Erase(ctx context.Context, bucket, name string, wait time.Duration) (Erased, error) {
	natsSubj, err := a.check(bucket, name)
	if err != nil {
		return Erased{}, err
	}
	s, err := a.JS.Stream(ctx, subject.EnvStream(a.Project, a.Env, "STORAGE"))
	noStream := errors.Is(err, jetstream.ErrStreamNotFound)
	if err != nil && !noStream {
		return Erased{}, err
	}
	var out Erased
	var info Info
	if reg, ok := a.Blobs.(Registry); ok {
		info, err = reg.Stat(ctx, key(bucket, name))
	} else {
		info.Size, info.ContentType, err = a.Blobs.Head(ctx, key(bucket, name))
	}
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return Erased{}, err
	default:
		del, ok := a.Blobs.(Deleter)
		if !ok {
			return Erased{}, fmt.Errorf("%w: this store cannot delete objects", ErrBadInput)
		}
		ctype := info.ContentType
		if ctype == "" {
			ctype = mime.TypeByExtension(path.Ext(name))
		}
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		if !noStream {
			ev, err := a.newObjectEvent(ctx, ErasePrincipal, event.ObjectDeleted, bucket, name, "")
			if err != nil {
				return Erased{}, err
			}
			if _, err := a.publish(ctx, natsSubj, ev, event.ObjectData{Bucket: bucket, Name: name, Size: info.Size,
				ContentType: ctype, MD5Hash: info.MD5Hash, Generation: info.Generation}); err != nil {
				return Erased{}, err
			}
		}
		if err := del.Delete(ctx, key(bucket, name)); err != nil {
			return Erased{}, fmt.Errorf("store: %w", err)
		}
		out.Deleted = true
	}
	if noStream {
		return out, nil
	}
	last, err := s.GetLastMsgForSubject(ctx, natsSubj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if err := waitForReaders(ctx, s, last.Sequence, wait); err != nil {
		return out, err
	}
	for from := uint64(1); ; {
		m, err := s.GetMsg(ctx, from, jetstream.WithGetMsgSubject(natsSubj))
		if errors.Is(err, jetstream.ErrMsgNotFound) || (err == nil && m.Sequence >= last.Sequence) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if err := s.SecureDeleteMsg(ctx, m.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return out, err
		}
		out.Removed++
		from = m.Sequence + 1
	}
}

func waitForReaders(ctx context.Context, s jetstream.Stream, seq uint64, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		behind := ""
		cl := s.ListConsumers(ctx)
		for ci := range cl.Info() {
			if ci.Config.Durable != "" && (ci.NumPending > 0 || ci.NumAckPending > 0) && ci.AckFloor.Stream < seq {
				behind = ci.Name
			}
		}
		if err := cl.Err(); err != nil {
			return fmt.Errorf("list consumers: %w", err)
		}
		if behind == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w: consumer %s", ErrReadersBehind, behind)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Owned lists the objects in uid's owner folders ({folder}/{uid}/...), as
// bucket and name pairs: every such object with a storage event (already
// deleted ones too, whose events still need scrubbing), and every object
// under those owner prefixes in the store of each bucket found that way, so
// objects registered without an event are found too.
func (a *API) Owned(ctx context.Context, uid string) ([][2]string, error) {
	if uid == "" || strings.Contains(uid, "/") {
		return nil, fmt.Errorf("%w: uid %q", ErrBadInput, uid)
	}
	s, err := a.JS.Stream(ctx, subject.EnvStream(a.Project, a.Env, "STORAGE"))
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	owners := a.OwnerFolders
	if len(owners) == 0 {
		owners = []string{"users"}
	}
	var out [][2]string
	seen := map[string]bool{}
	add := func(bucket, name string) {
		if k := key(bucket, name); !seen[k] {
			seen[k] = true
			out = append(out, [2]string{bucket, name})
		}
	}
	buckets := map[string]bool{}
	for _, f := range owners {
		// fb.{p}.{e}.bucket.{bucket}.obj.{segment}...
		filter := fmt.Sprintf("%s.%s.%s.bucket.*.obj.%s.%s.>", subject.Root, a.Project, a.Env, subject.Escape(f), subject.Escape(uid))
		info, err := s.Info(ctx, jetstream.WithSubjectFilter(filter))
		if err != nil {
			return nil, err
		}
		for subj := range info.State.Subjects {
			toks := strings.Split(subj, ".")
			segs := make([]string, 0, len(toks)-6)
			for _, t := range toks[6:] {
				seg, err := subject.Unescape(t)
				if err != nil {
					return nil, err
				}
				segs = append(segs, seg)
			}
			buckets[toks[4]] = true
			add(toks[4], strings.Join(segs, "/"))
		}
	}
	lister, ok := a.Blobs.(Registry)
	if !ok {
		return out, nil
	}
	for b := range buckets {
		for _, f := range owners {
			prefix := key(b, f+"/"+uid+"/")
			for after := ""; ; {
				page, err := lister.ListPage(ctx, prefix, after, 1000)
				if err != nil {
					return nil, err
				}
				for _, k := range page {
					add(b, strings.TrimPrefix(k, b+"/"))
				}
				if len(page) < 1000 {
					break
				}
				after = page[len(page)-1]
			}
		}
	}
	return out, nil
}
