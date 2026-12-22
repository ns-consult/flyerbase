package caller

import (
	"fmt"
	"slices"

	"github.com/ns-consult/flyerbase/internal/event"
)

// ErrDisabled means the token is valid but its user has since been
// disabled or deleted. It is an ErrUnauthenticated, so APIs answer 401 and
// clients sign in again, which the Auth API then refuses.
var ErrDisabled = fmt.Errorf("%w: user is disabled or deleted", ErrUnauthenticated)

// LiveUser is a user's current state in the identity stream.
type LiveUser struct {
	Roles    []string
	Disabled bool
	Deleted  bool
}

// LiveDirectory gives users' current roles and disabled flag, so a change
// takes effect before the user's token expires (internal/liveauth).
type LiveDirectory interface {
	// Lookup reports the user's current state. ok is false when the
	// directory has no record of the user, and the token's claims stand.
	Lookup(uid string) (u LiveUser, ok bool)
}

// ApplyLive replaces the roles a token carried with the user's current
// ones, and refuses a user who is disabled or deleted. For an agent acting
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
			if u.Disabled || u.Deleted {
				return Principal{}, ErrDisabled
			}
			p.Roles = slices.Clone(u.Roles)
		}
	case p.Delegated():
		if u, ok := d.Lookup(p.OnBehalfOf); ok {
			if u.Disabled || u.Deleted {
				return Principal{}, ErrDisabled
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
