package caller

import (
	"fmt"
	"slices"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// ErrDisabled means the token is valid but its user has since been
// disabled or deleted. It is an ErrUnauthenticated, so APIs answer 401 and
// clients sign in again, which the Auth API then refuses.
var ErrDisabled = fmt.Errorf("%w: user is disabled or deleted", ErrUnauthenticated)

// ErrSignInEnded means that the token is of an agent whose person removed it from where
// it was signed in.
var ErrSignInEnded = fmt.Errorf("%w: this agent's sign-in was removed; sign it in again", ErrUnauthenticated)

// ErrSignedOut means that the token is of a sign-in from before its user was signed out
// everywhere.
var ErrSignedOut = fmt.Errorf("%w: signed out everywhere since this sign-in; sign in again", ErrUnauthenticated)

// LiveUser is a user's current state in the identity stream.
type LiveUser struct {
	Roles    []string
	Disabled bool
	Deleted  bool
	// ValidSince is when the user was last signed out everywhere, or zero.
	ValidSince time.Time
}

// refuses says why the user, or an agent of theirs, can't use a token of a sign-in at
// authTime, or is nil. A token that doesn't say when that was is from before any sign-out.
func (u LiveUser) refuses(authTime time.Time) error {
	switch {
	case u.Disabled || u.Deleted:
		return ErrDisabled
	case authTime.Before(u.ValidSince):
		return ErrSignedOut
	}
	return nil
}

// LiveDirectory gives users' current roles and disabled flag, so a change
// takes effect before the user's token expires (internal/liveauth).
type LiveDirectory interface {
	// Lookup reports the user's current state. ok is false when the
	// directory has no record of the user, and the token's claims stand.
	Lookup(uid string) (u LiveUser, ok bool)
}

// LiveSignIns is a LiveDirectory that also knows which sign-ins of a user's own agents
// ended, so that a removed agent's token is refused before it expires.
type LiveSignIns interface {
	SignInEnded(uid, signIn string) bool
}

// ApplyLive replaces the roles a token carried with the user's current
// ones, and refuses a user who is disabled or deleted, or was signed out
// everywhere since the sign-in that the token is of. For an agent acting
// for a user, it does the same for that user. Agents and workloads are not
// in the identity stream, so their own roles stay as issued. A nil
// directory changes nothing.
func ApplyLive(d LiveDirectory, p Principal) (Principal, error) {
	if d == nil {
		return p, nil
	}
	switch {
	case p.AuthType == event.AuthUser || p.AuthType == event.AuthAnonymous:
		if u, ok := d.Lookup(p.ID); ok {
			if err := u.refuses(p.AuthTime); err != nil {
				return Principal{}, err
			}
			p.Roles = slices.Clone(u.Roles)
		}
	case p.Delegated():
		if s, ok := d.(LiveSignIns); ok && p.SignIn != "" && s.SignInEnded(p.OnBehalfOf, p.SignIn) {
			return Principal{}, ErrSignInEnded
		}
		if u, ok := d.Lookup(p.OnBehalfOf); ok {
			if err := u.refuses(p.AuthTime); err != nil {
				return Principal{}, err
			}
			p.OnBehalfRoles = slices.Clone(u.Roles)
		}
	}
	return p, nil
}

// Concerns reports whether a change to user uid can change what p may do:
// p is that user, or an agent acting for them.
func (p Principal) Concerns(uid string) bool {
	switch {
	case p.AuthType == event.AuthUser || p.AuthType == event.AuthAnonymous:
		return p.ID == uid
	case p.Delegated():
		return p.OnBehalfOf == uid
	}
	return false
}
