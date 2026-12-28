package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Deleted is the data of auth.v1.userDeleted: only the uid and when, so
// the event can stay as the user subject's last message after erasure.
type Deleted struct {
	UID       string    `json:"uid"`
	DeletedAt time.Time `json:"deletedAt"`
}

// Erased is what EraseUser did.
type Erased struct {
	// Deleted is true if this call appended userDeleted.
	Deleted bool
	// Removed counts the identity events secure-deleted: the user's
	// earlier events and every message on its provider link subjects.
	Removed int
	// Upstream counts the users deleted from upstream providers.
	Upstream int
}

// ErrReadersBehind means a durable reader of the identity stream has not
// passed the userDeleted event, so the earlier events cannot go yet.
var ErrReadersBehind = errors.New("auth: a reader of the identity stream has not passed userDeleted")

// EraseUser erases a user's identity for erasure (ADR-0014, section 3). It
// appends auth.v1.userDeleted, then, once every durable reader of the
// identity stream has passed it, secure-deletes the user subject's earlier
// events (email, name, providers, claims) and every message on the user's
// provider link subjects, so the same upstream account signs up again as
// a new user, and the record of where their agents were signed in. Before the scrub, each provider link owned by one of
// upstreams has its upstream user deleted (the Keycloak user), so a
// failure there leaves the links in place for the retry. Running it again
// scrubs what is left. wait bounds the wait for readers.
func (d *Directory) EraseUser(ctx context.Context, uid string, by event.Origin, wait time.Duration, upstreams ...*KeycloakAdmin) (Erased, error) {
	var out Erased
	st, err := d.JS.Stream(ctx, d.Stream())
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	userSubj := subject.AuthUser(d.Project, d.Env, uid)
	// Every provider the user ever had, from all their events.
	var events []jetstream.RawStreamMsg
	links := map[string]bool{}
	var providers []ProviderLink
	for from := uint64(1); ; {
		m, err := st.GetMsg(ctx, from, jetstream.WithGetMsgSubject(userSubj))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			return out, err
		}
		events = append(events, *m)
		var ev event.Event
		var u User
		if json.Unmarshal(m.Data, &ev) == nil && json.Unmarshal(ev.Data, &u) == nil {
			for _, l := range u.Providers {
				s := subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject)
				if !links[s] {
					links[s] = true
					providers = append(providers, l)
				}
			}
		}
		from = m.Sequence + 1
	}
	if len(events) == 0 {
		return out, nil
	}
	last := events[len(events)-1]
	var lastEv event.Event
	if err := json.Unmarshal(last.Data, &lastEv); err != nil {
		return out, err
	}
	deletedSeq := last.Sequence
	if lastEv.Type != event.UserDeleted {
		ev, err := d.event(event.UserDeleted, uid, by, Deleted{UID: uid, DeletedAt: time.Now().UTC()})
		if err != nil {
			return out, err
		}
		b, _ := json.Marshal(ev)
		ack, err := d.JS.Publish(ctx, userSubj, b,
			jetstream.WithExpectLastSequencePerSubject(last.Sequence), jetstream.WithMsgID(ev.ID))
		if isWrongSeq(err) {
			return out, fmt.Errorf("%w of user %s, retry", errConcurrent, uid)
		}
		if err != nil {
			return out, err
		}
		deletedSeq, out.Deleted = ack.Sequence, true
		events = append(events, jetstream.RawStreamMsg{Sequence: deletedSeq})
	}
	if err := waitForReaders(ctx, st, deletedSeq, wait); err != nil {
		return out, err
	}
	for _, l := range providers {
		for _, up := range upstreams {
			if up.Owns(l) {
				if err := up.DeleteUser(ctx, l.Subject); err != nil {
					return out, err
				}
				out.Upstream++
			}
		}
	}
	del := func(seq uint64) error {
		if err := st.SecureDeleteMsg(ctx, seq); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return err
		}
		out.Removed++
		return nil
	}
	for _, m := range events[:len(events)-1] {
		if err := del(m.Sequence); err != nil {
			return out, err
		}
	}
	// Where their agents were signed in, with the names of their machines.
	agents := subject.AuthAgents(d.Project, d.Env, uid)
	for {
		m, err := st.GetLastMsgForSubject(ctx, agents)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			return out, err
		}
		if err := del(m.Sequence); err != nil {
			return out, err
		}
	}
	for l := range links {
		m, err := st.GetLastMsgForSubject(ctx, l)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			return out, err
		}
		var ev event.Event
		var ld linkData
		if json.Unmarshal(m.Data, &ev) != nil || json.Unmarshal(ev.Data, &ld) != nil || ld.UID != uid {
			continue // another user's link
		}
		if err := del(m.Sequence); err != nil { // links are written once
			return out, err
		}
	}
	return out, nil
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
