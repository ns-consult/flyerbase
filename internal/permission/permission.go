// Package permission says what the roles of an environment's people may do in
// Flyerbase itself. Who may read and write documents is for the rules to say.
package permission

import "slices"

// Admin is the only role that Flyerbase itself knows for people.
const Admin = "admin"

// LogsRead is to read what the environment's functions wrote.
const LogsRead = "logs:read"

// ofRole is every role's permissions; a role that isn't here has none.
var ofRole = map[string][]string{
	Admin: {LogsRead},
}

// Has says whether somebody with these roles has the permission.
func Has(roles []string, permission string) bool {
	return slices.ContainsFunc(roles, func(role string) bool { return slices.Contains(ofRole[role], permission) })
}
