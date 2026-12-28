package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// SeveralError is returned for an email address that more than one user has.
type SeveralError struct {
	Email string
	// UIDs are all who have it, disabled ones too, sorted.
	UIDs []string
}

func (e *SeveralError) Error() string {
	return fmt.Sprintf("%d users have the address %s: %s", len(e.UIDs), e.Email, strings.Join(e.UIDs, ", "))
}

// changeAttempts is how often a change starts anew because somebody else
// wrote to the user meanwhile.
const changeAttempts = 10

// Find returns the user whose id is who or else, whatever the case of its
// letters, whose email address is who. It returns ErrNotFound for nobody and
// a *SeveralError if several users have the address.
func (d *Directory) Find(ctx context.Context, who string) (*User, error) {
	u, _, _, err := d.find(ctx, who)
	return u, err
}

// ReplaceRoles makes roles, each once, the roles of the user that Find finds,
// and keeps the rest of their record, custom claims included. It reports
// false, and writes nothing, if they have exactly these already.
func (d *Directory) ReplaceRoles(ctx context.Context, who string, roles []string, by event.Origin) (*User, bool, error) {
	roles = distinct(roles)
	return d.change(ctx, who, by, func(u *User) (string, any, bool) {
		same := slices.Equal(distinct(u.Roles), roles)
		u.Roles = roles
		return "roles", roles, !same
	}, len(roles) == 0)
}

// Block disables the user that Find finds, or enables them again. It reports
// false, and writes nothing, if they are as wanted already.
func (d *Directory) Block(ctx context.Context, who string, disabled bool, by event.Origin) (*User, bool, error) {
	return d.change(ctx, who, by, func(u *User) (string, any, bool) {
		same := u.Disabled == disabled
		u.Disabled = disabled
		return "disabled", disabled, !same
	}, !disabled)
}

// change sets one field of a user's record, or leaves it out if empty is
// true. The rest is written as it was read, not by way of User, which would
// round large numbers in the claims. If somebody else writes to the user
// between the read and the write, it starts anew.
func (d *Directory) change(ctx context.Context, who string, by event.Origin, set func(*User) (field string, value any, changed bool), empty bool) (*User, bool, error) {
	var err error
	for range changeAttempts {
		var u *User
		var data json.RawMessage
		var seq uint64
		if u, data, seq, err = d.find(ctx, who); err != nil {
			return nil, false, err
		}
		field, value, changed := set(u)
		if !changed {
			return u, false, nil
		}
		record := map[string]json.RawMessage{}
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, false, err
		}
		delete(record, field)
		if !empty {
			if record[field], err = json.Marshal(value); err != nil {
				return nil, false, err
			}
		}
		if err = d.putData(ctx, event.UserUpdated, u.UID, record, seq, by); err == nil {
			return u, true, nil
		}
		if !errors.Is(err, errConcurrent) {
			return nil, false, err
		}
	}
	return nil, false, err
}

// find is Find with the record as it is stored and its sequence.
func (d *Directory) find(ctx context.Context, who string) (*User, json.RawMessage, uint64, error) {
	if who == "" {
		return nil, nil, 0, ErrNotFound
	}
	u, data, seq, err := d.read(ctx, who)
	if !errors.Is(err, ErrNotFound) {
		return u, data, seq, err
	}
	for range changeAttempts {
		uids, err := d.byEmail(ctx, who)
		switch {
		case err != nil:
			return nil, nil, 0, err
		case len(uids) == 0:
			return nil, nil, 0, ErrNotFound
		case len(uids) > 1:
			return nil, nil, 0, &SeveralError{Email: who, UIDs: uids}
		}
		u, data, seq, err := d.read(ctx, uids[0])
		if err == nil && strings.EqualFold(u.Email, who) {
			return u, data, seq, nil
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, 0, err
		}
		// They were deleted, or got another address, since: look again.
	}
	return nil, nil, 0, fmt.Errorf("%w: who has the address %s keeps changing", errConcurrent, who)
}

// read is a user with the record as it is stored and its sequence. For somebody
// who was deleted the error is errDeleted, which is an ErrNotFound too.
func (d *Directory) read(ctx context.Context, uid string) (*User, json.RawMessage, uint64, error) {
	ev, seq, err := d.last(ctx, subject.AuthUser(d.Project, d.Env, uid))
	if err != nil {
		return nil, nil, 0, err
	}
	if ev.Type == event.UserDeleted {
		return nil, nil, 0, errDeleted
	}
	var u User
	if err := json.Unmarshal(ev.Data, &u); err != nil {
		return nil, nil, 0, err
	}
	return &u, ev.Data, seq, nil
}

// byEmail lists the ids of the users who have an address now, sorted. There
// is no index of addresses, so it reads every user's latest event.
func (d *Directory) byEmail(ctx context.Context, email string) ([]string, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return nil, err
	}
	filter := subject.AuthUsers(d.Project, d.Env)
	if _, err := st.GetLastMsgForSubject(ctx, filter); errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter},
		DeliverPolicy:  jetstream.DeliverLastPerSubjectPolicy,
	})
	if err != nil {
		return nil, err
	}
	msgs, err := cons.Messages()
	if err != nil {
		return nil, err
	}
	defer msgs.Stop()
	has := map[string]bool{}
	for {
		m, err := msgs.Next(jetstream.NextContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("read the users: %w", err)
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		var ev event.Event
		if err := json.Unmarshal(m.Data(), &ev); err != nil {
			return nil, fmt.Errorf("event %d: %w", md.Sequence.Stream, err)
		}
		var u struct {
			UID   string `json:"uid"`
			Email string `json:"email"`
		}
		if err := json.Unmarshal(ev.Data, &u); err != nil {
			return nil, fmt.Errorf("event %d: %w", md.Sequence.Stream, err)
		}
		// A user who is written to meanwhile comes twice: the later one counts.
		delete(has, u.UID)
		if ev.Type != event.UserDeleted && strings.EqualFold(u.Email, email) {
			has[u.UID] = true
		}
		if md.NumPending == 0 {
			break
		}
	}
	uids := make([]string, 0, len(has))
	for uid := range has {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	return uids, nil
}

func distinct(roles []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(roles)))
}
