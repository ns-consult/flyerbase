package auth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Errors of the calls with which a server looks after users.
var (
	// ErrEmailInUse is an address that another user has.
	ErrEmailInUse = errors.New("the address already belongs to another user")
	// ErrStaleClaims is a change to claims that aren't as the caller read them.
	ErrStaleClaims = errors.New("the claims have changed since they were read")
	// ErrNotLinked is a provider account that the user doesn't have.
	ErrNotLinked = errors.New("the user doesn't have this provider account")
	// ErrPasswordPending is a user who is there, and whose password isn't good
	// yet since the realm failed at the last step.
	ErrPasswordPending = errors.New("the user is there, but can't sign in with the password yet; give it again with accounts:update")
)

// NewUser is somebody whom a server creates before they ever sign in.
type NewUser struct {
	UID           string                     `json:"uid"`
	Email         string                     `json:"email"`
	EmailVerified bool                       `json:"emailVerified"`
	DisplayName   string                     `json:"displayName"`
	Password      string                     `json:"password"`
	Roles         []string                   `json:"roles"`
	Claims        map[string]json.RawMessage `json:"claims"`
	Disabled      bool                       `json:"disabled"`
}

// UserChange is what a server changes of a user. What is nil stays as it is.
type UserChange struct {
	UID           string  `json:"uid"`
	Email         *string `json:"email"`
	EmailVerified *bool   `json:"emailVerified"`
	DisplayName   *string `json:"displayName"`
	Password      *string `json:"password"`
}

// ClaimsChange sets and removes single claims of a user.
type ClaimsChange struct {
	UID    string                     `json:"uid"`
	Set    map[string]json.RawMessage `json:"set"`
	Remove []string                   `json:"remove"`
	// If has claims as the caller read them, null for one that wasn't there.
	// Nothing is written if one of them is different now.
	If map[string]json.RawMessage `json:"if"`
}

const (
	// maxName is how long a display name can be, in bytes.
	maxName = 1024
	// maxClaims is how large all of a user's claims can get, in bytes. It is
	// what accounts:setClaims takes.
	maxClaims = 64 << 10
	// abandoned is how old a claim to an address has to be, without a user to
	// go with it, for its maker to have failed.
	abandoned = 5 * time.Minute
)

var errNoUID = fmt.Errorf("%w: a uid has 1 to 128 characters and no /", ErrBadRequest)

func needAdmin(caller *Claims) error {
	if !isAdmin(caller) {
		return fmt.Errorf("%w: looking after users needs a workload with the %s role", ErrForbidden, AdminRole)
	}
	return nil
}

// CreateUser makes a user before they sign in, like Firebase's createUser.
// Blocking hooks don't run, as there: the caller is trusted. What can be
// refused comes first and the user's record last, so that a failure leaves no
// user. The account in the realm is switched off until then.
func (s *Service) CreateUser(ctx context.Context, caller *Claims, n NewUser) (string, error) {
	if err := needAdmin(caller); err != nil {
		return "", err
	}
	if n.UID == "" {
		n.UID = event.NewID()
	}
	var err error
	switch {
	case !validUID(n.UID):
		return "", errNoUID
	case len(n.DisplayName) > maxName:
		return "", fmt.Errorf("%w: displayName has more than %d bytes", ErrBadRequest, maxName)
	case n.Email == "" && (n.EmailVerified || n.Password != ""):
		return "", fmt.Errorf("%w: a password or a verified address needs an email", ErrBadRequest)
	case n.Password != "" && s.Passwords == nil:
		return "", errNoPasswords
	}
	if n.Password != "" {
		if err := checkPassword(n.Password); err != nil {
			return "", err
		}
	}
	by := s.origin(caller.AuthType(), caller.Subject)
	if _, _, err := s.Dir.last(ctx, subject.AuthUser(s.Project, s.Env, n.UID)); err == nil {
		return "", fmt.Errorf("%w: %s", ErrUIDInUse, n.UID)
	} else if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	u := &User{UID: n.UID, DisplayName: n.DisplayName, EmailVerified: n.EmailVerified, Roles: n.Roles,
		Disabled: n.Disabled, CreatedAt: time.Now().UTC()}
	if len(n.Claims) > 0 {
		u.Custom = map[string]any{}
		for name, v := range n.Claims {
			u.Custom[name] = v // as it came: large numbers aren't rounded
		}
	}
	var undo undoing
	if n.Email != "" {
		if u.Email, err = oneAddress(n.Email); err != nil {
			return "", err
		}
		if err := s.takeAddress(ctx, u.UID, u.Email, by, &undo); err != nil {
			return "", err
		}
		u.Providers = append(u.Providers, addressLink(u.Email))
	}
	id := ""
	if n.Password != "" {
		if id, err = s.newAccount(ctx, u, n.Password, by, &undo); err != nil {
			undo.run(ctx)
			return "", err
		}
	}
	if err := s.Dir.put(ctx, event.UserCreated, u, 0, by); err != nil {
		undo.run(ctx)
		if errors.Is(err, errConcurrent) {
			err = fmt.Errorf("%w: %s", ErrUIDInUse, u.UID)
		}
		return "", err
	}
	if id != "" {
		if err := s.Passwords.kc.enable(ctx, id); err != nil {
			return u.UID, fmt.Errorf("%w: %w", ErrPasswordPending, err)
		}
	}
	return u.UID, nil
}

// UpdateUser changes a user's address, name or password in one identity event,
// like Firebase's updateUser. If it fails halfway, the same call again does
// the rest.
func (s *Service) UpdateUser(ctx context.Context, caller *Claims, ch UserChange) error {
	if err := needAdmin(caller); err != nil {
		return err
	}
	switch {
	case !validUID(ch.UID):
		return errNoUID
	case ch.Email == nil && ch.EmailVerified == nil && ch.DisplayName == nil && ch.Password == nil:
		return fmt.Errorf("%w: nothing to change", ErrBadRequest)
	case ch.DisplayName != nil && len(*ch.DisplayName) > maxName:
		return fmt.Errorf("%w: displayName has more than %d bytes", ErrBadRequest, maxName)
	case ch.Password != nil && s.Passwords == nil:
		return errNoPasswords
	}
	if ch.Password != nil {
		if err := checkPassword(*ch.Password); err != nil {
			return err
		}
	}
	u, err := s.Dir.Get(ctx, ch.UID)
	if err != nil {
		return err
	}
	next := *u
	next.Providers = slices.Clone(u.Providers)
	if ch.Email != nil {
		if next.Email, err = oneAddress(*ch.Email); err != nil {
			return err
		}
		if !strings.EqualFold(next.Email, u.Email) {
			next.EmailVerified = false // nobody has said so of the new one
		}
	}
	if ch.EmailVerified != nil {
		next.EmailVerified = *ch.EmailVerified
	}
	if next.Email == "" && (next.EmailVerified || ch.Password != nil) {
		return fmt.Errorf("%w: the user has no address", ErrBadRequest)
	}
	by := s.origin(caller.AuthType(), caller.Subject)
	var undo undoing
	added := []ProviderLink{}
	if ch.Email != nil {
		if err := s.takeAddress(ctx, u.UID, next.Email, by, &undo); err != nil {
			return err
		}
		added = append(added, addressLink(next.Email))
	}
	id, created, err := s.updateAccount(ctx, u, &next, ch.Password, by, &undo)
	if err != nil {
		undo.run(ctx)
		return err
	}
	if created {
		added = append(added, ProviderLink{Issuer: s.Passwords.kc.Issuer, Subject: id})
	}
	// An address that they no longer have.
	old := func(l ProviderLink) bool {
		return ch.Email != nil && l.Issuer == addressIssuer && l != addressLink(next.Email)
	}
	err = s.Dir.amend(ctx, u.UID, by, func(cur *User) bool {
		was := *cur
		if ch.Email != nil {
			cur.Email, cur.EmailFrom = next.Email, nil
			if cur.Anonymous {
				now := time.Now().UTC()
				cur.Anonymous, cur.UpgradedAt = false, &now
			}
		}
		if ch.Email != nil || ch.EmailVerified != nil {
			cur.EmailVerified = next.EmailVerified
		}
		if ch.DisplayName != nil {
			cur.DisplayName, cur.DisplayNameFrom = *ch.DisplayName, nil
		}
		if ch.Password != nil {
			since := s.Issuer.now().UTC()
			if cur.ValidSince != nil && !since.After(*cur.ValidSince) {
				since = cur.ValidSince.Add(time.Nanosecond)
			}
			cur.ValidSince = &since
		}
		cur.Providers = slices.DeleteFunc(slices.Clone(cur.Providers), old)
		for _, l := range added {
			if !slices.Contains(cur.Providers, l) {
				cur.Providers = append(cur.Providers, l)
			}
		}
		return !sameUser(&was, cur)
	})
	if err != nil {
		undo.run(ctx)
		return err
	}
	if ch.Email != nil {
		if err := s.Dir.releaseThose(ctx, u.UID, old); err != nil {
			return fmt.Errorf("the address is changed, but the old one is still taken: %w", err)
		}
	}
	if ch.Password == nil {
		return nil
	}
	s.Passwords.forgetHash(ctx, id)
	if err := s.Passwords.kc.enable(ctx, id); err != nil {
		return fmt.Errorf("%w: %w", ErrPasswordPending, err)
	}
	if err := s.Passwords.kc.logout(ctx, id); err != nil {
		slog.WarnContext(ctx, "auth: end the realm's sessions after a new password", "uid", u.UID, "err", err)
	}
	return nil
}

// updateAccount brings the user's account in the realm to what next says, and
// makes one if there is a password for somebody who has none.
func (s *Service) updateAccount(ctx context.Context, u, next *User, password *string, by event.Origin, undo *undoing) (id string, created bool, err error) {
	if s.Passwords == nil {
		return "", false, nil
	}
	kc := s.Passwords.kc
	id, err = s.Passwords.account(u)
	if err != nil {
		if password == nil {
			return "", false, nil
		}
		id, err = s.newAccount(ctx, next, *password, by, undo)
		return id, true, err
	}
	if next.Email != u.Email || next.EmailVerified != u.EmailVerified {
		back, err := kc.setAddress(ctx, id, next.Email, next.EmailVerified)
		if err != nil {
			return "", false, err
		}
		undo.add(back)
	}
	if password != nil {
		if err := kc.setPassword(ctx, id, *password); err != nil {
			return "", false, err
		}
	}
	return id, false, nil
}

// newAccount makes an account with a password in the realm, links it to the
// user and adds the link to u. It is switched off, so that nobody signs in
// with it before the user's record is there.
func (s *Service) newAccount(ctx context.Context, u *User, password string, by event.Origin, undo *undoing) (string, error) {
	kc := s.Passwords.kc
	id, err := kc.create(ctx, u)
	if errors.Is(err, ErrEmailInUse) {
		// It may be what is left of a try that was cut short: switched off, and
		// nobody's here.
		var left kcUser
		if left, err = kc.userByLogin(ctx, kc.nameOf(u)); err == nil && left == nil {
			left, err = kc.userByLogin(ctx, u.Email)
		}
		if err != nil {
			return "", err
		}
		if left == nil || left.enabled() {
			return "", ErrEmailInUse
		}
		_, err = s.Dir.ByProvider(ctx, ProviderLink{Issuer: kc.Issuer, Subject: left.id()})
		if err == nil || errors.Is(err, ErrUnlinked) {
			return "", ErrEmailInUse
		}
		if !errors.Is(err, ErrNotFound) {
			return "", err
		}
		if err = kc.DeleteUser(ctx, left.id()); err != nil {
			return "", err
		}
		id, err = kc.create(ctx, u)
	}
	if err != nil {
		return "", err
	}
	undo.add(func(ctx context.Context) error { return kc.DeleteUser(ctx, id) })
	if err := kc.setPassword(ctx, id, password); err != nil {
		return "", err
	}
	link := ProviderLink{Issuer: kc.Issuer, Subject: id}
	seq, err := s.Dir.claimNew(ctx, link, u.UID, by)
	if err != nil {
		return "", err
	}
	undo.add(func(ctx context.Context) error { return s.Dir.unlink(ctx, []uint64{seq}) })
	u.Providers = append(u.Providers, link)
	return id, nil
}

// takeAddress gives an address to a user, or says that somebody has it. The
// claim to it decides between two who ask at once.
func (s *Service) takeAddress(ctx context.Context, uid, email string, by event.Origin, undo *undoing) error {
	uids, err := s.having(ctx, email)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(uids, func(other string) bool { return other != uid }) {
		return ErrEmailInUse
	}
	l := addressLink(email)
	seq, err := s.Dir.claimNew(ctx, l, uid, by)
	if errors.Is(err, ErrAlreadyInUse) {
		var freed bool
		if freed, err = s.Dir.releaseAbandoned(ctx, l); err == nil && !freed {
			return ErrEmailInUse
		}
		if err == nil {
			seq, err = s.Dir.claimNew(ctx, l, uid, by)
		}
		if errors.Is(err, ErrAlreadyInUse) {
			return ErrEmailInUse
		}
	}
	if err != nil {
		return err
	}
	if seq != 0 {
		undo.add(func(ctx context.Context) error { return s.Dir.unlink(ctx, []uint64{seq}) })
	}
	return nil
}

// having lists who has an address now.
func (s *Service) having(ctx context.Context, email string) ([]string, error) {
	if s.EmailLinks == nil {
		return s.Dir.byEmail(ctx, email)
	}
	users, err := s.EmailLinks.Addresses.Users(ctx, email)
	uids := make([]string, len(users))
	for i, u := range users {
		uids[i] = u.UID
	}
	return uids, err
}

// byAddress finds the user to whom an upstream identity that nobody has used
// yet belongs, since its provider vouches for the address that a server gave
// the user, or that they proved to have with an email link. It is nil for
// nobody.
//
// Users from elsewhere, such as an import, aren't found by their address.
func (s *Service) byAddress(ctx context.Context, c *UpstreamClaims) (*User, error) {
	if c.Email == "" || !c.EmailVerified {
		return nil, nil
	}
	u, err := s.Dir.ByProvider(ctx, addressLink(c.Email))
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnlinked) || err == nil && !strings.EqualFold(u.Email, c.Email) {
		return nil, nil
	}
	return u, err
}

// join links an upstream identity to the user that byAddress found. If nobody
// had shown that the address is theirs, whoever got in before may be somebody
// else, so that ends.
func (s *Service) join(ctx context.Context, u *User, link ProviderLink, c *UpstreamClaims) (*User, error) {
	if u.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	if !u.EmailVerified {
		if err := s.takeOver(ctx, u); err != nil {
			return nil, err
		}
	}
	var err error
	for range changeAttempts {
		var j *User
		if j, err = s.Dir.Link(ctx, u.UID, link, c.Email, s.origin(event.AuthUser, u.UID)); !errors.Is(err, errConcurrent) {
			return j, err
		}
		// Another sign-in with the same account may have done it.
		if j, err := s.Dir.ByProvider(ctx, link); err == nil && slices.Contains(j.Providers, link) {
			return j, nil
		}
	}
	return nil, err
}

// UnlinkProvider takes a provider account off a user, like Firebase's
// updateUser({providersToUnlink}). The account in the realm that keeps
// passwords is deleted with it.
func (s *Service) UnlinkProvider(ctx context.Context, caller *Claims, uid string, l ProviderLink) error {
	if err := needAdmin(caller); err != nil {
		return err
	}
	if !validUID(uid) {
		return errNoUID
	}
	if l.Issuer == "" || l.Subject == "" {
		return fmt.Errorf("%w: provider needs an issuer and a sub", ErrBadRequest)
	}
	u, err := s.Dir.Get(ctx, uid)
	if err != nil {
		return err
	}
	switch {
	case !slices.Contains(u.Providers, l):
		return ErrNotLinked
	case l.Issuer == addressIssuer:
		return fmt.Errorf("%w: this is the user's address; change it with accounts:update", ErrBadRequest)
	}
	if s.Passwords != nil && s.Passwords.kc.Owns(l) {
		if err := s.Passwords.kc.DeleteUser(ctx, l.Subject); err != nil {
			return err
		}
	}
	return s.Dir.Unlink(ctx, uid, l, s.origin(caller.AuthType(), caller.Subject))
}

// DeleteUser ends an account, like Firebase's deleteUser: nobody can sign in to
// it, and its address and provider accounts are free for a new one. It is not
// erasure (Directory.EraseUser). Each step can be done twice, and the user's
// record goes last, so that the same call again finishes one that failed.
func (s *Service) DeleteUser(ctx context.Context, caller *Claims, uid string) error {
	if err := needAdmin(caller); err != nil {
		return err
	}
	if !validUID(uid) {
		return errNoUID
	}
	st, err := s.Dir.JS.Stream(ctx, s.Dir.Stream())
	if err != nil {
		return err
	}
	by := s.origin(caller.AuthType(), caller.Subject)
	for range changeAttempts {
		var seq uint64
		if _, seq, err = s.Dir.get(ctx, uid); err != nil {
			return err
		}
		var links []ProviderLink
		if _, links, err = s.Dir.history(ctx, st, uid); err != nil {
			return err
		}
		for _, l := range links {
			if s.Passwords != nil && s.Passwords.kc.Owns(l) {
				if err := s.Passwords.kc.DeleteUser(ctx, l.Subject); err != nil {
					return err
				}
			}
		}
		if err := s.Dir.releaseThose(ctx, uid, func(ProviderLink) bool { return true }); err != nil {
			return err
		}
		err = s.Dir.putData(ctx, event.UserDeleted, uid, Deleted{UID: uid, DeletedAt: time.Now().UTC()}, seq, by)
		if !errors.Is(err, errConcurrent) {
			return err
		}
	}
	return err
}

// ChangeClaims sets and removes single claims and leaves the others and the
// roles alone. It returns all claims as they are then.
func (s *Service) ChangeClaims(ctx context.Context, caller *Claims, ch ClaimsChange) (json.RawMessage, error) {
	if err := needAdmin(caller); err != nil {
		return nil, err
	}
	if !validUID(ch.UID) {
		return nil, errNoUID
	}
	if len(ch.Set) == 0 && len(ch.Remove) == 0 {
		return nil, fmt.Errorf("%w: nothing to set or remove", ErrBadRequest)
	}
	for _, name := range ch.Remove {
		if _, ok := ch.Set[name]; ok {
			return nil, fmt.Errorf("%w: claim %q is both set and removed", ErrBadRequest, name)
		}
	}
	var err error
	for range changeAttempts {
		var u *User
		var data json.RawMessage
		var seq uint64
		if u, data, seq, err = s.Dir.read(ctx, ch.UID); err != nil {
			return nil, err
		}
		record := map[string]json.RawMessage{}
		if err := json.Unmarshal(data, &record); err != nil {
			return nil, err
		}
		claims := map[string]json.RawMessage{}
		if raw := record["claims"]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &claims); err != nil {
				return nil, err
			}
		}
		if claims == nil {
			claims = map[string]json.RawMessage{}
		}
		for _, name := range slices.Sorted(maps.Keys(ch.If)) {
			if !sameValue(claims[name], ch.If[name]) {
				return nil, fmt.Errorf("%w: %q", ErrStaleClaims, name)
			}
		}
		was, _ := json.Marshal(claims)
		maps.Copy(claims, ch.Set)
		for _, name := range ch.Remove {
			delete(claims, name)
		}
		is, err := json.Marshal(claims)
		if err != nil {
			return nil, err
		}
		if len(is) > maxClaims {
			return nil, fmt.Errorf("%w: the claims would have more than %d bytes", ErrBadRequest, maxClaims)
		}
		if string(is) == string(was) {
			return is, nil
		}
		if record["claims"] = is; len(claims) == 0 {
			delete(record, "claims")
		}
		err = s.Dir.putData(ctx, event.UserUpdated, u.UID, record, seq, s.origin(caller.AuthType(), caller.Subject))
		if err == nil {
			return is, nil
		}
		if !errors.Is(err, errConcurrent) {
			return nil, err
		}
	}
	return nil, err
}

// sameValue compares two JSON values, of which null is the same as none.
func sameValue(a, b json.RawMessage) bool {
	read := func(raw json.RawMessage) (any, error) {
		if len(raw) == 0 {
			return nil, nil
		}
		m, err := exactClaims(json.RawMessage(`{"v":` + string(raw) + `}`))
		return m["v"], err
	}
	x, errA := read(a)
	y, errB := read(b)
	return errA == nil && errB == nil && sameJSON(x, y)
}

// undoing is how to take back what was done so far, the last first.
type undoing []func(context.Context) error

func (u *undoing) add(f func(context.Context) error) { *u = append(*u, f) }

// run takes everything back, also for a caller who has gone.
func (u undoing) run(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, f := range slices.Backward(u) {
		if err := f(ctx); err != nil {
			slog.ErrorContext(ctx, "auth: take back a change to a user that failed", "err", err)
		}
	}
}

// amend writes a user as set makes them, with their roles and claims as they
// are stored. If set returns false, it writes nothing.
func (d *Directory) amend(ctx context.Context, uid string, by event.Origin, set func(*User) bool) error {
	var err error
	for range changeAttempts {
		u, data, seq, rerr := d.read(ctx, uid)
		if rerr != nil {
			return rerr
		}
		if !set(u) {
			return nil
		}
		record, rerr := withAccessOf(data, u)
		if rerr != nil {
			return rerr
		}
		if err = d.putData(ctx, event.UserUpdated, uid, record, seq, by); !errors.Is(err, errConcurrent) {
			return err
		}
	}
	return err
}

// history is every event of a user, and every provider account that they ever
// had.
func (d *Directory) history(ctx context.Context, st jetstream.Stream, uid string) ([]jetstream.RawStreamMsg, []ProviderLink, error) {
	var events []jetstream.RawStreamMsg
	var links []ProviderLink
	for from := uint64(1); ; {
		m, err := st.GetMsg(ctx, from, jetstream.WithGetMsgSubject(subject.AuthUser(d.Project, d.Env, uid)))
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return events, links, nil
		}
		if err != nil {
			return nil, nil, err
		}
		events = append(events, *m)
		var ev event.Event
		var u User
		if json.Unmarshal(m.Data, &ev) == nil && json.Unmarshal(ev.Data, &u) == nil {
			for _, l := range u.Providers {
				if !slices.Contains(links, l) {
					links = append(links, l)
				}
			}
		}
		from = m.Sequence + 1
	}
}

// release makes a provider account or an address nobody's again, if it is uid's.
func (d *Directory) release(ctx context.Context, uid string, l ProviderLink) error {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return err
	}
	_, err = releaseOn(ctx, st, subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject), uid)
	return err
}

// releaseThose releases those of all the links that a user ever had that
// which says.
func (d *Directory) releaseThose(ctx context.Context, uid string, which func(ProviderLink) bool) error {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return err
	}
	_, links, err := d.history(ctx, st, uid)
	for _, l := range links {
		if err == nil && which(l) {
			err = d.release(ctx, uid, l)
		}
	}
	return err
}

// releaseOn deletes uid's events on the subject of a link. There are several
// if it was taken off them once.
func releaseOn(ctx context.Context, st jetstream.Stream, subj, uid string) (int, error) {
	for n := 0; ; n++ {
		m, err := st.GetLastMsgForSubject(ctx, subj)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		var ev event.Event
		var ld linkData
		if json.Unmarshal(m.Data, &ev) != nil || json.Unmarshal(ev.Data, &ld) != nil || ld.UID != uid {
			return n, nil // another user's
		}
		if err := st.SecureDeleteMsg(ctx, m.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return n, err
		}
	}
}

// releaseAbandoned makes an address nobody's again if there is no user to go
// with the claim to it, since whoever claimed it failed before they wrote one.
func (d *Directory) releaseAbandoned(ctx context.Context, l ProviderLink) (bool, error) {
	ev, _, err := d.last(ctx, subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject))
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	var ld linkData
	if err == nil {
		err = json.Unmarshal(ev.Data, &ld)
	}
	if err != nil {
		return false, err
	}
	if _, err := d.Get(ctx, ld.UID); !errors.Is(err, ErrNotFound) || time.Since(ev.Time) < abandoned {
		if errors.Is(err, ErrNotFound) {
			err = nil
		}
		return false, err
	}
	return true, d.release(ctx, ld.UID, l)
}

// page is up to limit users in the order in which they were created, from a
// place in the stream on, and the place where the next page starts, or 0 at
// the end. Whoever is there all the while is on one page exactly.
func (d *Directory) page(ctx context.Context, from uint64, limit int) ([]lookupProfile, uint64, error) {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return nil, 0, err
	}
	users := []lookupProfile{}
	filter := subject.AuthUsers(d.Project, d.Env)
	last, err := st.GetLastMsgForSubject(ctx, filter)
	if errors.Is(err, jetstream.ErrMsgNotFound) || err == nil && last.Sequence < from {
		return users, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter}, DeliverPolicy: jetstream.DeliverByStartSequencePolicy, OptStartSeq: from,
	})
	if err != nil {
		return nil, 0, err
	}
	msgs, err := cons.Messages(soon...)
	if err != nil {
		return nil, 0, err
	}
	defer msgs.Stop()
	for seen, pauses := from-1, 0; seen < last.Sequence; {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		m, err := msgs.Next(jetstream.NextMaxWait(listPause))
		if errors.Is(err, nats.ErrTimeout) {
			// The last events may have been erased since.
			_, gone := st.GetMsg(ctx, seen+1, jetstream.WithGetMsgSubject(filter))
			if errors.Is(gone, jetstream.ErrMsgNotFound) {
				break
			}
			if pauses++; gone == nil && pauses < listPauses {
				continue
			}
			return nil, 0, cmp.Or(gone, err)
		}
		if err != nil {
			return nil, 0, err
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, 0, err
		}
		pauses, seen = 0, md.Sequence.Stream
		var ev event.Event
		if err := json.Unmarshal(m.Data(), &ev); err != nil {
			return nil, 0, fmt.Errorf("read event %d of stream %s: %w", seen, d.Stream(), err)
		}
		if ev.Type != event.UserCreated {
			continue
		}
		p, err := d.lookupUID(ctx, strings.TrimPrefix(ev.Subject, "users/"))
		if err != nil {
			return nil, 0, err
		}
		if p == nil {
			continue // deleted
		}
		if users = append(users, *p); len(users) == limit {
			if seen >= last.Sequence {
				break
			}
			return users, seen + 1, nil
		}
	}
	return users, 0, nil
}

// nameOf is what an account that we make for u is called. It isn't the address,
// which can change, nor the uid, since Keycloak has names in lower case.
func (k *KeycloakAdmin) nameOf(u *User) string { return Realm{Issuer: k.Issuer}.userID(u.UID) }

// create makes a realm's account for u, switched off, and returns its id. It
// is ErrEmailInUse if the realm has the address.
func (k *KeycloakAdmin) create(ctx context.Context, u *User) (string, error) {
	first, last := splitName(u.DisplayName)
	name := k.nameOf(u)
	status, err := k.admin(ctx, http.MethodPost, "/users", map[string]any{
		"username": name, "email": u.Email, "emailVerified": u.EmailVerified, "enabled": false, "firstName": first, "lastName": last,
	}, nil)
	switch status {
	case http.StatusConflict:
		return "", ErrEmailInUse
	case http.StatusBadRequest:
		return "", fmt.Errorf("%w: the realm refuses the address or the name", ErrBadRequest)
	}
	if err != nil {
		return "", err
	}
	ku, err := k.userByLogin(ctx, name)
	if err == nil && (ku == nil || ku.enabled()) {
		err = errors.New("keycloak: the account that was just made isn't there")
	}
	if err != nil {
		return "", err
	}
	return ku.id(), nil
}

// enable switches an account on.
func (k *KeycloakAdmin) enable(ctx context.Context, id string) error {
	u, err := k.user(ctx, id)
	if err != nil {
		return err
	}
	if u == nil {
		return errNoAccount
	}
	if u.enabled() {
		return nil
	}
	u["enabled"] = true
	_, err = k.admin(ctx, http.MethodPut, "/users/"+url.PathEscape(id), u, nil)
	return err
}

// setAddress changes an account's address, and returns how to change it back.
// Nobody signs in with the old one any more.
func (k *KeycloakAdmin) setAddress(ctx context.Context, id, email string, verified bool) (func(context.Context) error, error) {
	u, err := k.user(ctx, id)
	if err != nil {
		return nil, err
	}
	if u == nil {
		return nil, errNoAccount
	}
	at := "/users/" + url.PathEscape(id)
	was := maps.Clone(u)
	if strings.EqualFold(u.name(), u.str("email")) && !strings.EqualFold(u.str("email"), email) {
		u["username"] = strings.ToLower(email)
	}
	u["email"], u["emailVerified"] = email, verified
	switch status, err := k.admin(ctx, http.MethodPut, at, u, nil); {
	case status == http.StatusConflict:
		return nil, ErrEmailInUse
	case status == http.StatusBadRequest:
		return nil, fmt.Errorf("%w: the realm refuses the address; if the user is called as their old one there, "+
			"it needs its setting Edit username", ErrBadRequest)
	case err != nil:
		return nil, err
	}
	return func(ctx context.Context) error {
		_, err := k.admin(ctx, http.MethodPut, at, was, nil)
		return err
	}, nil
}

// splitName is a name as Keycloak has it, the last word apart.
func splitName(name string) (first, last string) {
	words := strings.Fields(name)
	if len(words) < 2 {
		return strings.Join(words, " "), ""
	}
	return strings.Join(words[:len(words)-1], " "), words[len(words)-1]
}

// managed serves a call with which a server looks after users: it reads the
// body and answers with what do returns.
func managed[T any](s *Service, do func(context.Context, *Claims, T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, err := s.bearer(r)
		if err == nil {
			err = needAdmin(caller)
		}
		if err != nil {
			s.write(w, nil, err)
			return
		}
		var body T
		if !readBody(w, r, &body) {
			s.write(w, nil, ErrBadRequest)
			return
		}
		out, err := do(r.Context(), caller, body)
		status, code := 0, ""
		switch {
		case err == nil:
			reply(w, http.StatusOK, out)
			return
		case errors.Is(err, ErrNotFound):
			status, code = http.StatusNotFound, "not_found"
		case errors.Is(err, ErrNotLinked):
			status, code = http.StatusNotFound, "not_linked"
		case errors.Is(err, ErrEmailInUse):
			status, code = http.StatusConflict, "email_already_in_use"
		case errors.Is(err, ErrStaleClaims):
			status, code = http.StatusConflict, "stale_claims"
		case errors.Is(err, ErrPasswordPending):
			slog.ErrorContext(r.Context(), "auth", "err", err)
			status, code, err = http.StatusBadGateway, "password_pending", ErrPasswordPending
		default:
			s.write(w, nil, err)
			return
		}
		reply(w, status, map[string]string{"error": code, "error_description": err.Error()})
	}
}

// profile is what the calls that change a user answer: the user as they are
// then, as accounts:lookup has them.
func (s *Service) profile(ctx context.Context, uid string) (any, error) {
	p, err := s.Dir.lookupUID(ctx, uid)
	if err == nil && p == nil {
		err = ErrNotFound
	}
	return p, err
}

// manage adds these calls to mux.
func (s *Service) manage(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/accounts:create", managed(s, func(ctx context.Context, by *Claims, n NewUser) (any, error) {
		uid, err := s.CreateUser(ctx, by, n)
		if err != nil {
			return nil, err
		}
		return s.profile(ctx, uid)
	}))
	mux.HandleFunc("POST /v1/accounts:update", managed(s, func(ctx context.Context, by *Claims, ch UserChange) (any, error) {
		if err := s.UpdateUser(ctx, by, ch); err != nil {
			return nil, err
		}
		return s.profile(ctx, ch.UID)
	}))
	type unlink struct {
		UID      string       `json:"uid"`
		Provider ProviderLink `json:"provider"`
	}
	mux.HandleFunc("POST /v1/accounts:unlink", managed(s, func(ctx context.Context, by *Claims, b unlink) (any, error) {
		if err := s.UnlinkProvider(ctx, by, b.UID, b.Provider); err != nil {
			return nil, err
		}
		return s.profile(ctx, b.UID)
	}))
	type one struct {
		UID string `json:"uid"`
	}
	mux.HandleFunc("POST /v1/accounts:delete", managed(s, func(ctx context.Context, by *Claims, b one) (any, error) {
		return b, s.DeleteUser(ctx, by, b.UID)
	}))
	mux.HandleFunc("POST /v1/accounts:updateClaims", managed(s, func(ctx context.Context, by *Claims, ch ClaimsChange) (any, error) {
		claims, err := s.ChangeClaims(ctx, by, ch)
		return map[string]any{"uid": ch.UID, "claims": claims}, err
	}))
	type list struct {
		PageSize  int    `json:"pageSize"`
		PageToken string `json:"pageToken"`
	}
	mux.HandleFunc("POST /v1/accounts:list", managed(s, func(ctx context.Context, _ *Claims, b list) (any, error) {
		const most = 1000
		if b.PageSize < 0 || b.PageSize > most {
			return nil, fmt.Errorf("%w: pageSize is 1 to %d", ErrBadRequest, most)
		}
		from := uint64(1)
		if b.PageToken != "" {
			var err error
			if from, err = strconv.ParseUint(b.PageToken, 10, 64); err != nil || from == 0 {
				return nil, fmt.Errorf("%w: pageToken isn't one of ours", ErrBadRequest)
			}
		}
		users, next, err := s.Dir.page(ctx, from, cmp.Or(b.PageSize, 100))
		if err != nil {
			return nil, err
		}
		out := map[string]any{"users": users}
		if next != 0 {
			out["nextPageToken"] = strconv.FormatUint(next, 10)
		}
		return out, nil
	}))
}
