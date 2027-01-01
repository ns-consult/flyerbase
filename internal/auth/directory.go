package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// User is the Auth API's record of one user. It is the data of the latest
// identity event on the user's subject: the log is the source of truth and
// there is no separate user table.
type User struct {
	UID       string         `json:"uid"`
	Anonymous bool           `json:"anonymous"`
	Providers []ProviderLink `json:"providers,omitempty"`
	Email     string         `json:"email,omitempty"`
	// EmailVerified (Email is known to be theirs) and DisplayName come
	// from an import or an identity provider (see learn).
	EmailVerified bool   `json:"emailVerified,omitempty"`
	DisplayName   string `json:"displayName,omitempty"`
	// EmailFrom and DisplayNameFrom are the provider accounts that those came
	// from, which may change them.
	EmailFrom       *ProviderLink  `json:"emailFrom,omitempty"`
	DisplayNameFrom *ProviderLink  `json:"displayNameFrom,omitempty"`
	Roles           []string       `json:"roles,omitempty"`
	Custom          map[string]any `json:"claims,omitempty"`
	Disabled        bool           `json:"disabled,omitempty"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpgradedAt      *time.Time     `json:"upgradedAt,omitempty"`
	ValidSince      *time.Time     `json:"validSince,omitempty"`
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
	ErrUIDInUse     = errors.New("uid already belongs to another user")
	// ErrUnlinked is an upstream identity that was taken off its user
	// (Directory.Unlink). It signs nobody in until they link it again.
	ErrUnlinked = errors.New("this way to sign in was removed from the account; sign in another way and link it again")
)

// errDeleted is ErrNotFound for somebody who was here and was deleted.
var errDeleted = fmt.Errorf("%w: they were deleted", ErrNotFound)

// Directory stores users as identity events in the project environment's
// AUTH stream:
//
//	fb.{p}.{e}.auth.user.{uid}               userCreated, userLinked, userDeleted
//	fb.{p}.{e}.auth.link.{issuer}.{sub}      identityLinked, written once and again by Unlink
//	fb.{p}.{e}.auth.agents.{uid}             agentsUpdated, only the newest is kept (signins.go)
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
	// Unlinked says that the identity isn't the user's any more. Only they
	// can have it back.
	Unlinked bool `json:"unlinked,omitempty"`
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
	if ld.Unlinked {
		return nil, ErrUnlinked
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

// CreateWithUID records a new user whose uid came from outside, such as a
// Firebase uid kept by an upstream with preserveSubject. The event says that
// they were imported. The user is written
// before its link is claimed: claiming first could leave the link pointing
// at a uid that turns out to be someone else's. It returns the user the
// identity belongs to, which is an existing one when a concurrent first
// sign-in of the same identity won, and ErrUIDInUse when the uid is taken
// by a user without this link.
func (d *Directory) CreateWithUID(ctx context.Context, u *User, by event.Origin) (*User, error) {
	if len(u.Providers) != 1 {
		return nil, errors.New("auth: CreateWithUID needs exactly one provider link")
	}
	l := u.Providers[0]
	if err := d.putImported(ctx, u.UID, u, by); err != nil {
		if !errors.Is(err, errConcurrent) {
			return nil, err
		}
		cur, gerr := d.Get(ctx, u.UID)
		if gerr != nil {
			return nil, gerr
		}
		if !slices.Contains(cur.Providers, l) {
			return nil, fmt.Errorf("%w: %s", ErrUIDInUse, u.UID)
		}
		u = cur // the winner of a race between two first sign-ins
	}
	if err := d.claim(ctx, l, u.UID, by); err != nil {
		return nil, err
	}
	return u, nil
}

// Upgrade clears the anonymous flag, for a user whose upstream upgraded
// the account itself (a Firebase anonymous user who linked a provider).
func (d *Directory) Upgrade(ctx context.Context, uid string, email string, by event.Origin) (*User, error) {
	u, seq, err := d.get(ctx, uid)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	u.Anonymous, u.UpgradedAt = false, &now
	if u.Email == "" {
		u.Email = email
	}
	return u, d.put(ctx, event.UserLinked, u, seq, by)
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

// learn takes over what an identity provider says of the user: an address and
// a name if there is none yet, a new one if the one that is there came from
// the same account at the provider, and that the address is theirs. What came
// from elsewhere stays. link is nil for somebody who has only shown that they
// get mail at the address. It reports whether anything is new.
func (u *User) learn(c *UpstreamClaims, link *ProviderLink) bool {
	was := *u
	if newer(u.Email, c.Email, u.EmailFrom, link) {
		if !strings.EqualFold(u.Email, c.Email) {
			u.EmailVerified = false
			u.Email = c.Email
		}
		u.EmailFrom = link
	}
	// What the provider says is about its own address for them.
	if u.Email != "" && c.EmailVerified && strings.EqualFold(u.Email, c.Email) {
		u.EmailVerified = true
	}
	if newer(u.DisplayName, c.Name, u.DisplayNameFrom, link) {
		u.DisplayName, u.DisplayNameFrom = c.Name, link
	}
	return u.Email != was.Email || u.EmailVerified != was.EmailVerified || u.DisplayName != was.DisplayName ||
		!sameLink(u.EmailFrom, was.EmailFrom) || !sameLink(u.DisplayNameFrom, was.DisplayNameFrom)
}

// newer reports whether said, from the provider account link, takes the place
// of have, which came from the account from (nil if that isn't known). An
// equal one does if it tells where have comes from.
func newer(have, said string, from, link *ProviderLink) bool {
	switch {
	case said == "":
		return false
	case have == "":
		return true
	case from == nil:
		return link != nil && strings.EqualFold(have, said)
	}
	return sameLink(from, link)
}

func sameLink(a, b *ProviderLink) bool {
	return a == b || a != nil && b != nil && *a == *b
}

// Learn stores what learn changes of user u, and returns the user as stored.
func (d *Directory) Learn(ctx context.Context, u *User, c *UpstreamClaims, link *ProviderLink, by event.Origin) (*User, error) {
	if probe := *u; !probe.learn(c, link) {
		return u, nil
	}
	for range 5 {
		cur, seq, err := d.get(ctx, u.UID)
		if err != nil {
			return nil, err
		}
		if !cur.learn(c, link) {
			return cur, nil
		}
		if err := d.put(ctx, event.UserUpdated, cur, seq, by); !errors.Is(err, errConcurrent) {
			return cur, err
		}
	}
	return nil, fmt.Errorf("%w of user %s, retry", errConcurrent, u.UID)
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

// applyHook stores what a blocking hook changes of a user, if it changes them.
func (d *Directory) applyHook(ctx context.Context, uid string, res *HookResponse, by event.Origin) (*User, error) {
	u, seq, err := d.get(ctx, uid)
	if err != nil {
		return nil, err
	}
	was := *u
	if res.applyTo(u); sameUser(&was, u) {
		return u, nil
	}
	return u, d.put(ctx, event.UserUpdated, u, seq, by)
}

// SetDisabled disables or enables a user. Services following the identity
// stream (internal/liveauth) refuse a disabled user's tokens within seconds.
func (d *Directory) SetDisabled(ctx context.Context, uid string, disabled bool, by event.Origin) (*User, error) {
	u, seq, err := d.get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if u.Disabled == disabled {
		return u, nil
	}
	u.Disabled = disabled
	return u, d.put(ctx, event.UserUpdated, u, seq, by)
}

// signOutAttempts is how often SignOut retries when another write updates the
// user's record concurrently.
const signOutAttempts = 20

// SignOut records a new validSince timestamp on uid's record using one
// auth.v1.userUpdated event, keeping every other field byte for byte as stored.
// Only exact user IDs match (never email addresses); unknown or deleted users
// return ErrNotFound.
func (d *Directory) SignOut(ctx context.Context, uid string, now func() time.Time, by event.Origin) (time.Time, error) {
	if uid == "" {
		return time.Time{}, ErrNotFound
	}
	var err error
	for range signOutAttempts {
		u, data, seq, rerr := d.read(ctx, uid)
		if rerr != nil {
			return time.Time{}, rerr
		}
		since := now().UTC()
		if u.ValidSince != nil && !since.After(*u.ValidSince) {
			since = u.ValidSince.Add(time.Nanosecond)
		}
		record := map[string]json.RawMessage{}
		if err := json.Unmarshal(data, &record); err != nil {
			return time.Time{}, err
		}
		if record["validSince"], err = json.Marshal(since); err != nil {
			return time.Time{}, err
		}
		if err = d.putData(ctx, event.UserUpdated, u.UID, record, seq, by); err == nil {
			return since, nil
		}
		if !errors.Is(err, errConcurrent) {
			return time.Time{}, err
		}
	}
	return time.Time{}, err
}

func (d *Directory) claim(ctx context.Context, l ProviderLink, uid string, by event.Origin) error {
	_, err := d.claimNew(ctx, l, uid, by)
	return err
}

// claimNew is claim with the sequence of the event that it wrote, or 0 if the
// link was the user's already.
func (d *Directory) claimNew(ctx context.Context, l ProviderLink, uid string, by event.Origin) (uint64, error) {
	ev, err := d.event(event.IdentityLinked, uid, by, linkData{UID: uid})
	if err != nil {
		return 0, err
	}
	b, _ := json.Marshal(ev)
	subj := subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject)
	ack, err := d.JS.Publish(ctx, subj, b, jetstream.WithExpectLastSequencePerSubject(0), jetstream.WithMsgID(ev.ID))
	if isWrongSeq(err) {
		var was linkData
		if old, seq, lerr := d.last(ctx, subj); lerr == nil && json.Unmarshal(old.Data, &was) == nil && was.Unlinked && was.UID == uid {
			ack, err = d.JS.Publish(ctx, subj, b, jetstream.WithExpectLastSequencePerSubject(seq), jetstream.WithMsgID(ev.ID+"-again"))
		}
	}
	if isWrongSeq(err) {
		owner, gerr := d.ByProvider(ctx, l)
		if gerr == nil && owner.UID == uid {
			return 0, nil // already ours: a retried upgrade
		}
		return 0, ErrAlreadyInUse
	}
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

// Unlink takes an upstream identity off a user, so that it signs nobody in
// any more (ErrUnlinked). It is the user's to link again.
func (d *Directory) Unlink(ctx context.Context, uid string, l ProviderLink, by event.Origin) error {
	subj := subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject)
	held := linkData{UID: uid}
	old, seq, err := d.last(ctx, subj)
	if err == nil {
		err = json.Unmarshal(old.Data, &held)
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if held.UID == uid && !held.Unlinked {
		ev, err := d.event(event.IdentityLinked, uid, by, linkData{UID: uid, Unlinked: true})
		if err != nil {
			return err
		}
		b, _ := json.Marshal(ev)
		if _, err := d.JS.Publish(ctx, subj, b, jetstream.WithExpectLastSequencePerSubject(seq), jetstream.WithMsgID(ev.ID)); err != nil {
			return err
		}
	}
	_, _, err = d.change(ctx, uid, by, func(u *User) (string, any, bool) {
		kept := slices.DeleteFunc(slices.Clone(u.Providers), func(p ProviderLink) bool { return p == l })
		changed := len(kept) < len(u.Providers)
		u.Providers = kept
		return "providers", kept, changed
	}, false)
	return err
}

func (d *Directory) put(ctx context.Context, typ string, u *User, expect uint64, by event.Origin) error {
	return d.putData(ctx, typ, u.UID, u, expect, by)
}

// putData writes a user's record, unless they have had an event after expect.
func (d *Directory) putData(ctx context.Context, typ, uid string, record any, expect uint64, by event.Origin) error {
	return d.putEvent(ctx, typ, uid, record, expect, by, false)
}

// putImported is putData for somebody who had their account elsewhere before.
func (d *Directory) putImported(ctx context.Context, uid string, record any, by event.Origin) error {
	return d.putEvent(ctx, event.UserCreated, uid, record, 0, by, true)
}

func (d *Directory) putEvent(ctx context.Context, typ, uid string, record any, expect uint64, by event.Origin, imported bool) error {
	ev, err := d.event(typ, uid, by, record)
	if err != nil {
		return err
	}
	ev.Imported = imported
	b, _ := json.Marshal(ev)
	_, err = d.JS.Publish(ctx, subject.AuthUser(d.Project, d.Env, uid), b,
		jetstream.WithExpectLastSequencePerSubject(expect), jetstream.WithMsgID(ev.ID))
	if isWrongSeq(err) {
		return fmt.Errorf("%w of user %s, retry", errConcurrent, uid)
	}
	return err
}

var errConcurrent = errors.New("auth: concurrent update")

func (d *Directory) event(typ, uid string, by event.Origin, data any) (*event.Event, error) {
	by.Source = d.Source
	return event.New(typ, "users/"+uid, by, data)
}

func isWrongSeq(err error) bool {
	var apiErr *jetstream.APIError
	return errors.As(err, &apiErr) &&
		(apiErr.ErrorCode == jetstream.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == 10164)
}

// LinkResolver maps an upstream identity to the Flyerbase uid it is linked
// to, for services that accept upstream tokens directly (Firebase ID
// tokens, authn.FirebaseVerifier). Without a link the upstream sub is the
// uid, which is the uid preserveSubject gives that user on first sign-in.
// Links rarely change, so found ones are cached for linkTTL; misses are
// cached for MissTTL (default 10 s) so a first sign-in shows up quickly.
type LinkResolver struct {
	Dir     *Directory
	MissTTL time.Duration
	// Max bounds the cache; it is cleared when full. Default 100,000.
	Max int

	mu    sync.Mutex
	cache map[ProviderLink]linkHit
}

type linkHit struct {
	uid   string
	until time.Time
}

// linkTTL is how long an identity that was taken off a user can still count
// as theirs in a service that takes upstream tokens directly.
const linkTTL = time.Minute

// Resolve returns the Flyerbase uid for issuer and sub.
func (r *LinkResolver) Resolve(ctx context.Context, issuer, sub string) (string, error) {
	l := ProviderLink{Issuer: issuer, Subject: sub}
	ttl := r.MissTTL
	if ttl == 0 {
		ttl = 10 * time.Second
	}
	r.mu.Lock()
	h, ok := r.cache[l]
	r.mu.Unlock()
	if ok && time.Now().Before(h.until) {
		return h.uid, nil
	}
	h = linkHit{uid: sub, until: time.Now().Add(ttl)}
	ev, _, err := r.Dir.last(ctx, subject.AuthLink(r.Dir.Project, r.Dir.Env, issuer, sub))
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return "", err
	default:
		var ld linkData
		if err := json.Unmarshal(ev.Data, &ld); err != nil || ld.UID == "" {
			return "", fmt.Errorf("link %s: bad data", sub)
		}
		if ld.Unlinked {
			return "", ErrUnlinked
		}
		h = linkHit{uid: ld.UID, until: time.Now().Add(linkTTL)}
	}
	limit := r.Max
	if limit == 0 {
		limit = 100_000
	}
	r.mu.Lock()
	if r.cache == nil || len(r.cache) >= limit {
		r.cache = map[ProviderLink]linkHit{}
	}
	r.cache[l] = h
	r.mu.Unlock()
	return h.uid, nil
}
