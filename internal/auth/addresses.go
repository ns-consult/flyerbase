package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Addresses knows which users have an email address, by following the
// identity stream. Directory.Find reads everybody for that, which is too much
// for a request that anyone may send. It keeps every address in memory.
type Addresses struct {
	Dir *Directory

	mu    sync.Mutex
	uids  map[string]map[string]bool // address in lower case -> uids
	email map[string]string          // uid -> address in lower case
	seq   uint64                     // the last event taken in
	moved chan struct{}              // closed and replaced when seq grows
}

// addressWait bounds how long Users waits for the newest events.
const addressWait = 5 * time.Second

// NewAddresses starts empty; Run fills it.
func NewAddresses(d *Directory) *Addresses {
	return &Addresses{Dir: d, uids: map[string]map[string]bool{}, email: map[string]string{}, moved: make(chan struct{})}
}

// Run follows the stream until ctx ends.
func (a *Addresses) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := a.follow(ctx); ctx.Err() == nil {
			slog.WarnContext(ctx, "auth: follow the users' addresses", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (a *Addresses) follow(ctx context.Context) error {
	st, err := a.Dir.JS.Stream(ctx, a.Dir.Stream())
	if err != nil {
		return err
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{subject.AuthUsers(a.Dir.Project, a.Dir.Env)},
		DeliverPolicy:  jetstream.DeliverLastPerSubjectPolicy,
	})
	if err != nil {
		return err
	}
	cc, err := cons.Consume(func(m jetstream.Msg) {
		if md, err := m.Metadata(); err == nil {
			a.apply(m.Data(), md.Sequence.Stream)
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

func (a *Addresses) apply(data []byte, seq uint64) {
	var ev event.Event
	var u struct {
		Email string `json:"email"`
	}
	err := json.Unmarshal(data, &ev)
	uid := strings.TrimPrefix(ev.Subject, "users/")
	if err == nil && ev.Type != event.UserDeleted {
		err = json.Unmarshal(ev.Data, &u)
	}
	if err != nil {
		slog.Error("auth: read a user's address", "seq", seq, "err", err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if old := a.email[uid]; old != "" {
		if delete(a.uids[old], uid); len(a.uids[old]) == 0 {
			delete(a.uids, old)
		}
		delete(a.email, uid)
	}
	if email := strings.ToLower(u.Email); email != "" {
		if a.uids[email] == nil {
			a.uids[email] = map[string]bool{}
		}
		a.uids[email][uid], a.email[uid] = true, email
	}
	if seq > a.seq {
		a.seq = seq
		close(a.moved)
		a.moved = make(chan struct{})
	}
}

// Users returns who has the address now, whatever the case of its letters.
func (a *Addresses) Users(ctx context.Context, email string) ([]*User, error) {
	ctx, cancel := context.WithTimeout(ctx, addressWait)
	defer cancel()
	if err := a.catchUp(ctx); err != nil {
		return nil, fmt.Errorf("the users' addresses: %w", err)
	}
	a.mu.Lock()
	var uids []string
	for uid := range a.uids[strings.ToLower(email)] {
		uids = append(uids, uid)
	}
	a.mu.Unlock()
	slices.Sort(uids)
	var out []*User
	for _, uid := range uids {
		u, err := a.Dir.Get(ctx, uid)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.EqualFold(u.Email, email) {
			out = append(out, u)
		}
	}
	return out, nil
}

// catchUp waits until what was written before it was called is taken in.
func (a *Addresses) catchUp(ctx context.Context) error {
	st, err := a.Dir.JS.Stream(ctx, a.Dir.Stream())
	if err != nil {
		return err
	}
	for {
		// Asked again each time: the newest event may be erased meanwhile.
		last, err := st.GetLastMsgForSubject(ctx, subject.AuthUsers(a.Dir.Project, a.Dir.Env))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		a.mu.Lock()
		seq, moved := a.seq, a.moved
		a.mu.Unlock()
		if seq >= last.Sequence {
			return nil
		}
		select {
		case <-moved:
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
