package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/storage"
)

// Worker runs the requests in a ledger: it plans each one, erases what the
// plan names, and records that it is complete. Run one per environment
// (flyerbase-data -erasure). Every step can run again, so a crash resumes
// from a request's last event.
type Worker struct {
	Ledger Ledger
	Eraser *Eraser
	// Map finds a user's data for requests that name a user.
	Map *Map
	// Messaging, if set, erases a user's device tokens.
	Messaging *messaging.Env
	// Storage, if set, erases the plan's objects and, for a user, the
	// objects in their owner folders.
	Storage *storage.API
	// Identity, if set, erases a user's identity: userDeleted, then the
	// earlier identity events and provider links.
	Identity *auth.Directory
	// Upstreams delete the user from upstream providers (Keycloak realms)
	// before their links are scrubbed.
	Upstreams []*auth.KeycloakAdmin
	// Projection, if set, is vacuumed after documents are erased, so
	// their old row versions are freed.
	Projection *projection.Store
	// StorageWait bounds the wait for storage stream readers (default 1m).
	StorageWait time.Duration
	// Window is the time until completeBy (default Window).
	Window time.Duration
	// Now, if set, replaces time.Now (tests).
	Now func() time.Time
}

// Durable is the worker's consumer on the ledger.
const Durable = "erasure-worker"

var origin = event.Origin{Source: "//flyerbase/erasure", AuthType: event.AuthSystem, AuthID: Principal.ID, Sensitivity: event.Confidential}

// Run follows the ledger until ctx is done.
func (w *Worker) Run(ctx context.Context) error {
	if err := w.Ledger.Ensure(ctx); err != nil {
		return err
	}
	c, err := w.Ledger.JS.CreateOrUpdateConsumer(ctx, w.Ledger.Stream(), jetstream.ConsumerConfig{
		Durable: Durable, AckPolicy: jetstream.AckExplicitPolicy, AckWait: time.Hour, MaxDeliver: -1,
		FilterSubject: w.Ledger.Subject("*"),
	})
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		batch, err := c.Fetch(10, jetstream.FetchMaxWait(5*time.Second))
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		for m := range batch.Messages() {
			id := m.Subject()[strings.LastIndexByte(m.Subject(), '.')+1:]
			if err := w.Process(ctx, id); err != nil {
				w.Eraser.logger().WarnContext(ctx, "erasure: request not finished; will retry", "request", id, "err", err)
				_ = m.NakWithDelay(time.Minute)
				continue
			}
			_ = m.Ack()
		}
	}
	return nil
}

// Process moves request id from wherever it is to complete.
func (w *Worker) Process(ctx context.Context, id string) error {
	st, err := w.Ledger.State(ctx, id)
	if err != nil {
		return err
	}
	switch st.Type {
	case event.ErasureRequested:
		var r Requested
		if err := json.Unmarshal(st.Data, &r); err != nil {
			return err
		}
		pl := plan(r)
		if u := r.Scope.User; u != "" {
			if w.Map == nil {
				return fmt.Errorf("erasure: request %s names a user, and this worker has no personal data map", id)
			}
			d, err := w.Map.User(ctx, u)
			if err != nil {
				return err
			}
			pl.Documents = slices.Compact(slices.Sorted(slices.Values(append(pl.Documents, d.Documents...))))
			pl.User, pl.Objects, pl.Unmapped = u, d.Objects, d.Unmapped
		}
		seq, err := w.Ledger.append(ctx, id, st.Seq, event.ErasurePlanned, origin, pl)
		if err != nil {
			return fmt.Errorf("plan: %w", err)
		}
		return w.run(ctx, id, seq)
	case event.ErasurePlanned:
		return w.run(ctx, id, st.Seq)
	case event.ErasureCompleted:
		return nil
	default:
		return fmt.Errorf("erasure: request %s ends with %q", id, st.Type)
	}
}

// run erases what the plan at planSeq names and records completion.
func (w *Worker) run(ctx context.Context, id string, planSeq uint64) error {
	s, err := w.Ledger.JS.Stream(ctx, w.Ledger.Stream())
	if err != nil {
		return err
	}
	raw, err := s.GetMsg(ctx, planSeq)
	if err != nil {
		return err
	}
	var ev event.Event
	if err := json.Unmarshal(raw.Data, &ev); err != nil {
		return err
	}
	var p Planned
	if err := json.Unmarshal(ev.Data, &p); err != nil {
		return err
	}
	done := Completed{Request: id, Residuals: []string{}}
	var errs []error
	var results []Result
	for _, path := range p.Documents {
		res, err := w.Eraser.Erase(ctx, path)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if res.Erased {
			done.Documents++
		}
		done.Events += res.Removed
		results = append(results, res)
	}
	if len(errs) == 0 {
		n, err := w.Eraser.RewriteArchive(ctx, results)
		if err != nil {
			errs = append(errs, fmt.Errorf("archive: %w", err))
		}
		done.Archived = n
	}
	copied := 0
	if len(errs) == 0 && w.Projection != nil {
		// Copies don't follow the log. Only now can no new one have the documents.
		n, err := w.Projection.EraseFromCopies(ctx, p.Documents)
		if err != nil {
			errs = append(errs, fmt.Errorf("copies: %w", err))
		}
		copied = n
	}
	if (done.Documents > 0 || copied > 0) && w.Projection != nil {
		if _, err := w.Projection.Vacuum(ctx); err != nil {
			errs = append(errs, fmt.Errorf("vacuum: %w", err))
		}
	}
	if p.User != "" && w.Messaging != nil {
		n, err := w.Messaging.EraseUser(ctx, p.User)
		if err != nil {
			errs = append(errs, fmt.Errorf("device tokens: %w", err))
		}
		done.Messaging = n
	}
	if w.Storage != nil {
		n, err := w.eraseObjects(ctx, p)
		if err != nil {
			errs = append(errs, fmt.Errorf("objects: %w", err))
		}
		done.Objects = n
	}
	if p.User != "" && w.Identity != nil {
		r, err := w.Identity.EraseUser(ctx, p.User, origin, w.storageWait(), w.Upstreams...)
		if err != nil {
			errs = append(errs, fmt.Errorf("identity: %w", err))
		}
		done.Identity, done.UpstreamUsers = r.Removed, r.Upstream
	}
	if p.User != "" {
		n, err := w.Eraser.EraseAgentSessions(ctx, p.User)
		if err != nil {
			errs = append(errs, fmt.Errorf("agent sessions: %w", err))
		}
		done.AgentSessions = n
	}
	if err := errors.Join(errs...); err != nil {
		return err // the plan stays; the next try erases again
	}
	now := time.Now
	if w.Now != nil {
		now = w.Now
	}
	window := w.Window
	if window == 0 {
		window = Window
	}
	// Not covered yet; each names a store, never a person.
	if _, ok := w.Eraser.Archive.(archive.RewriteStore); !ok && w.Eraser.Archive != nil {
		done.Residuals = append(done.Residuals, "archive segments (the archive store cannot delete)")
	}
	if w.Projection == nil {
		done.Residuals = append(done.Residuals, "projection dead tuples until VACUUM")
	}
	if len(p.Objects) > 0 && w.Storage == nil {
		done.Residuals = append(done.Residuals, fmt.Sprintf("%d storage objects (#292)", len(p.Objects)))
	}
	if p.User != "" && len(w.Upstreams) == 0 {
		done.Residuals = append(done.Residuals, "the upstream identity provider's user (no Keycloak admin client set)")
	}
	if len(p.Unmapped) > 0 {
		// Collection names, which name no person.
		done.Residuals = append(done.Residuals, "unmapped collections: "+strings.Join(p.Unmapped, ", "))
	}
	done.CompleteBy = now().Add(window).UTC()
	_, err = w.Ledger.append(ctx, id, planSeq, event.ErasureCompleted, origin, done)
	return err
}

// eraseObjects erases the plan's object keys ({bucket}/{name}) and a
// user's owner-folder objects, returning how many objects were deleted.
func (w *Worker) eraseObjects(ctx context.Context, p Planned) (int, error) {
	var objs [][2]string
	for _, k := range p.Objects {
		b, name, ok := strings.Cut(k, "/")
		if !ok || name == "" {
			return 0, fmt.Errorf("object key %q is not {bucket}/{name}", k)
		}
		objs = append(objs, [2]string{b, name})
	}
	if p.User != "" {
		owned, err := w.Storage.Owned(ctx, p.User)
		if err != nil {
			return 0, err
		}
		objs = append(objs, owned...)
	}
	wait := w.storageWait()
	n := 0
	var errs []error
	for _, o := range objs {
		r, err := w.Storage.Erase(ctx, o[0], o[1], wait)
		if err != nil {
			errs = append(errs, err)
		}
		if r.Deleted {
			n++
		}
	}
	return n, errors.Join(errs...)
}

func (w *Worker) storageWait() time.Duration {
	if w.StorageWait == 0 {
		return time.Minute
	}
	return w.StorageWait
}
