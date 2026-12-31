// Package permission says what the roles of an environment's people may do in
// Flyerbase itself. Who may read and write documents is for the rules to say.
package permission

import (
	"slices"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Admin is the only role that Flyerbase itself knows for people.
const Admin = "admin"

// LogsRead is to read what the environment's functions wrote, and how far its events got.
const LogsRead = "logs:read"

// ofRole is every role's permissions; a role that isn't here has none.
var ofRole = map[string][]string{
	Admin: {LogsRead},
}

// Allows says whether the caller may do it. Only people of this environment may: an
// agent, a function and somebody of another environment have no say here, whatever
// roles their tokens have, and neither has somebody of a Firebase tenant, since what
// the permissions are for isn't kept apart by tenant.
func Allows(p caller.Principal, permission string) bool {
	if p.AuthType != event.AuthUser || p.Shared != nil {
		return false
	}
	if fb, _ := p.Token["firebase"].(map[string]any); fb["tenant"] != nil && fb["tenant"] != "" {
		return false
	}
	return Has(p.Roles, permission)
}

// Has says whether somebody with these roles has the permission.
func Has(roles []string, permission string) bool {
	return slices.ContainsFunc(roles, func(role string) bool { return slices.Contains(ofRole[role], permission) })
}
