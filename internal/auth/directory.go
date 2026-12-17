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

// User is the Auth API's record of one user. It is the data of the latest
// identity event on the user's subject: the log is the source of truth and
// there is no separate user table.
type User struct {
	UID        string         `json:"uid"`
	Anonymous  bool           `json:"anonymous"`
	Providers  []ProviderLink `json:"providers,omitempty"`
	Email      string         `json:"email,omitempty"`
	Roles      []string       `json:"roles,omitempty"`
	Custom     map[string]any `json:"claims,omitempty"`
	Disabled   bool           `json:"disabled,omitempty"`
	CreatedAt  time.Time      `json:"createdAt"`
	UpgradedAt *time.Time     `json:"upgradedAt,omitempty"`
}

// ProviderLink ties a user to one upstream identity.
type ProviderLink struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"sub"`
}

// Errors from the directory.
var (
	ErrNotFound     = errors.New("user not found")
	ErrAlreadyInUse = errors.New("credential already linked to another user")
)

// Directory stores users as identity events in the project environment's
// AUTH stream:
//
//	fb.{p}.{e}.auth.user.{uid}               userCreated, userLinked, userDeleted
//	fb.{p}.{e}.auth.link.{issuer}.{sub}      identityLinked, written once
//
// Link subjects are written with an expected last sequence of 0, so one
// upstream identity can never map to two users, without a lock or a table.
type Directory struct {
	JS      jetstream.JetStream
	Project string
	Env     string
	Source  string
}

// Stream is the identity stream's name.
func (d *Directory) Stream() string { return subject.EnvStream(d.Project, d.Env, "AUTH") }

// Ensure creates the identity stream.
func (d *Directory) Ensure(ctx context.Context, replicas int) error {
	_, err := d.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:       d.Stream(),
		Subjects:   []string{subject.AuthFilter(d.Project, d.Env)},
		Storage:    jetstream.FileStorage,
		Replicas:   replicas,
		Duplicates: 2 * time.Minute,
	})
	return err
}

type linkData struct {
	UID string `json:"uid"`
}

// Get loads a user by id.
func (d *Directory) Get(ctx context.Context, uid string) (*User, error) {
	u, _, err := d.get(ctx, uid)
	return u, err
}

func (d *Directory) get(ctx context.Context, uid string) (*User, uint64, error) {
	ev, seq, err := d.last(ctx, subject.AuthUser(d.Project, d.Env, uid))
	if err != nil {
		return nil, 0, err
	}
	if ev.Type == event.UserDeleted {
		return nil, 0, ErrNotFound
	}
	var u User
	if err := json.Unmarshal(ev.Data, &u); err != nil {
		return nil, 0, err
	}
	return &u, seq, nil
}

// ByProvider finds the user linked to an upstream identity.
func (d *Directory) ByProvider(ctx context.Context, l ProviderLink) (*User, error) {
	ev, _, err := d.last(ctx, subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject))
	if err != nil {
		return nil, err
	}
	var ld linkData
	if err := json.Unmarshal(ev.Data, &ld); err != nil {
		return nil, err
	}
	u, err := d.Get(ctx, ld.UID)
	if errors.Is(err, ErrNotFound) {
		// The link outlived a deleted user; treat as unlinked.
		return nil, ErrNotFound
	}
	return u, err
}

func (d *Directory) last(ctx context.Context, subj string) (*event.Event, uint64, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return nil, 0, err
	}
	m, err := st.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return nil, 0, err
	}
	return &ev, m.Sequence, nil
}

// Create records a new user. With a provider link, the link is claimed
// first, so a race between two first sign-ins creates one user.
func (d *Directory) Create(ctx context.Context, u *User, by event.Origin) error {
	if len(u.Providers) > 0 {
		if err := d.claim(ctx, u.Providers[0], u.UID, by); err != nil {
			return err
		}
	}
	return d.put(ctx, event.UserCreated, u, 0, by)
}

// Link adds an upstream identity to an existing user and clears the
// anonymous flag: the account upgrade.
func (d *Directory) Link(ctx context.Context, uid string, l ProviderLink, email string, by event.Origin) (*User, error) {
	u, seq, err := d.get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if err := d.claim(ctx, l, uid, by); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	u.Providers = append(u.Providers, l)
	if u.Anonymous {
		u.Anonymous, u.UpgradedAt = false, &now
	}
	if u.Email == "" {
		u.Email = email
	}
	return u, d.put(ctx, event.UserLinked, u, seq, by)
}

// SetClaims stores roles and custom claims returned by a blocking hook.
func (d *Directory) SetClaims(ctx context.Context, uid string, roles []string, custom map[string]any, by event.Origin) (*User, error) {
	u, seq, err := d.get(ctx, uid)
	if err != nil {
		return nil, err
	}
	u.Roles, u.Custom = roles, custom
	return u, d.put(ctx, event.UserUpdated, u, seq, by)
}

func (d *Directory) claim(ctx context.Context, l ProviderLink, uid string, by event.Origin) error {
	ev, err := d.event(event.IdentityLinked, uid, by, linkData{UID: uid})
	if err != nil {
		return err
	}
	b, _ := json.Marshal(ev)
	_, err = d.JS.Publish(ctx, subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject), b,
		jetstream.WithExpectLastSequencePerSubject(0), jetstream.WithMsgID(ev.ID))
	if isWrongSeq(err) {
		owner, gerr := d.ByProvider(ctx, l)
		if gerr == nil && owner.UID == uid {
			return nil // already ours: a retried upgrade
		}
		return ErrAlreadyInUse
	}
	return err
}

func (d *Directory) put(ctx context.Context, typ string, u *User, expect uint64, by event.Origin) error {
	ev, err := d.event(typ, u.UID, by, u)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(ev)
	_, err = d.JS.Publish(ctx, subject.AuthUser(d.Project, d.Env, u.UID), b,
		jetstream.WithExpectLastSequencePerSubject(expect), jetstream.WithMsgID(ev.ID))
	if isWrongSeq(err) {
		return fmt.Errorf("auth: concurrent update of user %s, retry", u.UID)
	}
	return err
}

func (d *Directory) event(typ, uid string, by event.Origin, data any) (*event.Event, error) {
	by.Source = d.Source
	return event.New(typ, "users/"+uid, by, data)
}

func isWrongSeq(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == 10164)
}
