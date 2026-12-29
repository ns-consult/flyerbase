// Package liveauth follows the identity stream so that a user's roles and
// disabled flag, and signing them out everywhere, take effect within seconds,
// not when their 15 minute token expires (issues #278, #1216).
//
// The Auth API writes each user's whole record on every change to
// fb.{p}.{e}.auth.user.{uid} (internal/auth, Directory), so the latest
// event per user is the user's current state. A Watcher reads those latest
// events once with an ordered consumer, keeps uid to roles, disabled and the last sign-out in
// memory, and then follows new events. Services put it in
// caller.Authenticator.Live: the token still authenticates, and the
// watcher's entry replaces the roles it carried.
//
// Memory is one small entry per user in the environment. The watcher is
// eventually consistent: a change shows up as soon as the event reaches the
// service, normally well under a second, and later if NATS is unreachable.
// Until the first read is done, and for users it has no record of (all of
// them while the identity stream does not exist yet), tokens are taken as
// issued.
package liveauth

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Watcher keeps every user's current roles, disabled flag and last sign-out in memory.
// It implements caller.LiveDirectory.
type Watcher struct {
	JS      jetstream.JetStream
	Project string
	Env     string
	Logger  *slog.Logger
	// Retry is how long to wait before reading the stream again after an
	// error, such as an identity stream that does not exist yet. Default 2 s.
	Retry time.Duration

	mu     sync.RWMutex
	users  map[string]caller.LiveUser
	ended  map[string][]string // by user, the sign-ins of their agents that ended
	subs   map[int]func(uid string)
	nextID int

	readyOnce sync.Once
	ready     chan struct{}
	initOnce  sync.Once
}

func (w *Watcher) init() {
	w.initOnce.Do(func() {
		w.users = map[string]caller.LiveUser{}
		w.ended = map[string][]string{}
		w.subs = map[int]func(string){}
		w.ready = make(chan struct{})
	})
}

// Lookup returns the user's current state.
func (w *Watcher) Lookup(uid string) (caller.LiveUser, bool) {
	w.init()
	w.mu.RLock()
	defer w.mu.RUnlock()
	u, ok := w.users[uid]
	return u, ok
}

// SignInEnded says that a sign-in of one of the user's own agents ended.
func (w *Watcher) SignInEnded(uid, signIn string) bool {
	w.init()
	w.mu.RLock()
	defer w.mu.RUnlock()
	return slices.Contains(w.ended[uid], signIn)
}

// Subscribe calls fn with a user's id whenever that user's roles, disabled
// or deleted state changes, they are signed out everywhere, or a sign-in of one of their agents ends. fn runs on the watcher's goroutine and must not
// block. The returned func stops the calls.
func (w *Watcher) Subscribe(fn func(uid string)) (cancel func()) {
	w.init()
	w.mu.Lock()
	id := w.nextID
	w.nextID++
	w.subs[id] = fn
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		delete(w.subs, id)
		w.mu.Unlock()
	}
}

// Ready is closed once the watcher has read every user's latest event that
// was in the stream when it started.
func (w *Watcher) Ready() <-chan struct{} {
	w.init()
	return w.ready
}

// WaitReady waits for Ready, at most timeout. It reports whether the
// watcher became ready; a service that goes on without it takes tokens as
// issued until it is.
func (w *Watcher) WaitReady(ctx context.Context, timeout time.Duration) bool {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-w.Ready():
		return true
	case <-t.C:
	case <-ctx.Done():
	}
	return false
}

// Run follows the identity stream until ctx ends.
func (w *Watcher) Run(ctx context.Context) error {
	w.init()
	retry := w.Retry
	if retry == 0 {
		retry = 2 * time.Second
	}
	for {
		err := w.follow(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			// The Auth API creates it; until then there are no users.
			w.logger().DebugContext(ctx, "liveauth: no identity stream yet", "err", err)
		} else {
			w.logger().WarnContext(ctx, "liveauth: following the identity stream", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}

func (w *Watcher) follow(ctx context.Context) error {
	name := subject.EnvStream(w.Project, w.Env, "AUTH")
	filters := []string{subject.AuthUsers(w.Project, w.Env), subject.AuthAgentsAll(w.Project, w.Env)}
	st, err := w.JS.Stream(ctx, name)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		w.markReady() // no stream, no users yet: tokens stand as issued
	}
	if err != nil {
		return err
	}
	// The newest event now: the first read is done once the watcher
	// has applied it. Latest-per-subject delivery is in sequence order, and
	// this message is the latest of its subject or has a newer one.
	var target uint64
	for _, filter := range filters {
		m, err := st.GetLastMsgForSubject(ctx, filter)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		target = max(target, m.Sequence)
	}
	if target == 0 {
		w.markReady()
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: filters,
		DeliverPolicy:  jetstream.DeliverLastPerSubjectPolicy,
	})
	if err != nil {
		return err
	}
	cc, err := cons.Consume(func(m jetstream.Msg) {
		w.apply(m.Data())
		if md, err := m.Metadata(); err == nil && md.Sequence.Stream >= target {
			w.markReady()
		}
	})
	if err != nil {
		return err
	}
	defer cc.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-cc.Closed():
		return errors.New("consumer closed")
	}
}

func (w *Watcher) markReady() { w.readyOnce.Do(func() { close(w.ready) }) }

// record is the part of a user event the watcher reads (auth.User).
type record struct {
	UID        string    `json:"uid"`
	Roles      []string  `json:"roles"`
	Disabled   bool      `json:"disabled"`
	ValidSince time.Time `json:"validSince"`
}

func (w *Watcher) apply(b []byte) {
	var ev event.Event
	if err := json.Unmarshal(b, &ev); err != nil {
		return
	}
	uid, ok := strings.CutPrefix(ev.Subject, "users/")
	if !ok || uid == "" {
		return
	}
	if ev.Type == event.AgentsUpdated {
		w.applyAgents(uid, ev.Data)
		return
	}
	var u caller.LiveUser
	if ev.Type == event.UserDeleted {
		u.Deleted = true
	} else {
		var r record
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			return
		}
		u.Roles, u.Disabled, u.ValidSince = r.Roles, r.Disabled, r.ValidSince
	}
	w.mu.Lock()
	old, had := w.users[uid]
	w.users[uid] = u
	w.unlockAndTell(uid, !had || !same(old, u))
}

// applyAgents keeps which sign-ins of a user's agents ended.
func (w *Watcher) applyAgents(uid string, data []byte) {
	var r struct {
		Agents []struct {
			ID      string    `json:"id"`
			EndedAt time.Time `json:"endedAt"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return
	}
	var ended []string
	for _, a := range r.Agents {
		if !a.EndedAt.IsZero() {
			ended = append(ended, a.ID)
		}
	}
	w.mu.Lock()
	changed := !slices.Equal(w.ended[uid], ended)
	if len(ended) == 0 {
		delete(w.ended, uid)
	} else {
		w.ended[uid] = ended
	}
	w.unlockAndTell(uid, changed)
}

// unlockAndTell unlocks mu and, if the user changed, calls who subscribed.
func (w *Watcher) unlockAndTell(uid string, changed bool) {
	var fns []func(string)
	if changed {
		for _, fn := range w.subs {
			fns = append(fns, fn)
		}
	}
	w.mu.Unlock()
	for _, fn := range fns {
		fn(uid)
	}
}

func same(a, b caller.LiveUser) bool {
	return a.Disabled == b.Disabled && a.Deleted == b.Deleted && a.ValidSince.Equal(b.ValidSince) && slices.Equal(a.Roles, b.Roles)
}

func (w *Watcher) logger() *slog.Logger {
	if w.Logger != nil {
		return w.Logger
	}
	return slog.Default()
}

// Start runs a watcher in the background and waits up to wait for its first
// read, so a service that starts serving has every user's current state.
// It logs and goes on if the identity stream is not readable yet.
func Start(ctx context.Context, js jetstream.JetStream, project, env string, wait time.Duration) *Watcher {
	w := &Watcher{JS: js, Project: project, Env: env}
	go func() { _ = w.Run(ctx) }()
	if !w.WaitReady(ctx, wait) {
		w.logger().WarnContext(ctx, "liveauth: identity stream not read yet; tokens are taken as issued until it is", "project", project, "env", env)
	}
	return w
}
