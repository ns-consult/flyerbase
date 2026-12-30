// Package hibernate stops an idle env's projection database and starts it
// again on demand (#184).
//
// The commit log is the source of truth and Postgres only a projection of it
// (ADR-0004, ADR-0009), so an idle env can stop its database pods and keep
// the volumes: writes still land in the log, and the materializer catches up
// when the database is back. Services that need the database stamp activity
// in a KV bucket with a Tracker; the Controller hibernates the Cluster once
// nothing has stamped it for Idle and wakes it as soon as something has.
package hibernate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/subject"
)

// ActivityKey is the KV key that holds the last activity, as Unix
// nanoseconds.
const ActivityKey = "activity"

// Bucket is the KV bucket of an env: FB_{PROJECT}_{ENV}_HIBERNATE.
func Bucket(project, env string) string { return subject.EnvStream(project, env, "HIBERNATE") }

// Ensure creates or updates the env's bucket. Only the latest activity
// matters, so it keeps one value per key.
func Ensure(ctx context.Context, js jetstream.JetStream, project, env string, replicas int) (jetstream.KeyValue, error) {
	return js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: Bucket(project, env), History: 1, Replicas: max(replicas, 1),
		Description: "Projection database activity, for hibernation",
	})
}

// A Tracker stamps activity. Touch is cheap: it writes at most once per
// Every, so it can run on every request.
type Tracker struct {
	KV jetstream.KeyValue
	// Every is the least time between writes; 0 means 15 s.
	Every time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	written time.Time
}

// Touch records activity now, unless it did within Every. A failed write
// is logged and retried on the next Touch.
func (t *Tracker) Touch(ctx context.Context) {
	now := t.now()
	every := t.Every
	if every == 0 {
		every = 15 * time.Second
	}
	t.mu.Lock()
	if !t.written.IsZero() && now.Sub(t.written) < every {
		t.mu.Unlock()
		return
	}
	t.written = now
	t.mu.Unlock()
	if _, err := t.KV.Put(ctx, ActivityKey, []byte(strconv.FormatInt(now.UnixNano(), 10))); err != nil {
		slog.WarnContext(ctx, "hibernate: stamp activity", "err", err)
		t.mu.Lock()
		t.written = time.Time{}
		t.mu.Unlock()
	}
}

func (t *Tracker) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// LastActivity reads the last stamped activity; ok is false when nothing
// has been stamped yet.
func LastActivity(ctx context.Context, kv jetstream.KeyValue) (at time.Time, ok bool, err error) {
	e, err := kv.Get(ctx, ActivityKey)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	n, err := strconv.ParseInt(string(e.Value()), 10, 64)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("hibernate: bad activity %q: %w", e.Value(), err)
	}
	return time.Unix(0, n), true, nil
}

// A Cluster is the database that hibernates.
type Cluster interface {
	// Hibernating reports whether hibernation is requested.
	Hibernating(ctx context.Context) (bool, error)
	// SetHibernating requests hibernation on or off.
	SetHibernating(ctx context.Context, on bool) error
}

// The Controller hibernates the Cluster after Idle without activity and
// wakes it on activity. It keeps no state: the activity stamp and the
// Cluster's own request are the state, so any number of restarts is safe.
type Controller struct {
	KV      jetstream.KeyValue
	Cluster Cluster
	// Idle is how long without activity before hibernating.
	Idle time.Duration
	// Interval between checks; 0 means 15 s.
	Interval time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	started time.Time
}

// Decision is what a Step did.
type Decision string

// Decisions.
const (
	Kept      Decision = "kept"
	Hibernate Decision = "hibernate"
	Wake      Decision = "wake"
)

// Step checks once and changes the Cluster if it should.
func (c *Controller) Step(ctx context.Context) (Decision, error) {
	now := c.now()
	if c.started.IsZero() {
		c.started = now
	}
	on, err := c.Cluster.Hibernating(ctx)
	if err != nil {
		return Kept, err
	}
	last, ok, err := LastActivity(ctx, c.KV)
	if err != nil {
		return Kept, err
	}
	if !on {
		// A running env gets a full Idle from this controller's start,
		// whatever it stamped before.
		last = maxTime(last, c.started)
	} else if !ok {
		// Hibernating with nothing stamped: stay so.
		last = time.Time{}
	}
	idle := now.Sub(last) >= c.Idle
	switch {
	case idle && !on:
		if err := c.Cluster.SetHibernating(ctx, true); err != nil {
			return Kept, err
		}
		slog.InfoContext(ctx, "hibernate: idle, hibernating the database", "last_activity", last, "idle", c.Idle)
		return Hibernate, nil
	case !idle && on:
		if err := c.Cluster.SetHibernating(ctx, false); err != nil {
			return Kept, err
		}
		slog.InfoContext(ctx, "hibernate: activity, waking the database", "last_activity", last)
		return Wake, nil
	}
	return Kept, nil
}

// Run calls Step every Interval until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	every := c.Interval
	if every == 0 {
		every = 15 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if _, err := c.Step(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "hibernate: step", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Middleware touches t on every API request (paths under /v1/), so traffic
// to h wakes a hibernated database. Health and metrics don't count.
func Middleware(t *Tracker, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			t.Touch(r.Context())
		}
		h.ServeHTTP(w, r)
	})
}
