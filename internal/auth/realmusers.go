package auth

import (
	"crypto/sha1" //nolint:gosec // UUID version 5 is SHA-1 by definition; nothing rests on it being strong.
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Realm is the Keycloak realm that signs an import's users in from now on.
//
// Its tokens name a user by the realm's own id. So the import decides that id
// for each user, links it to them here, and writes the users with these ids
// for the realm to load. Whoever then signs in through the realm has a link
// already and keeps their uid. Nobody is found by their email address.
type Realm struct {
	// Issuer is the iss of the realm's tokens, https://{host}/realms/{realm}.
	Issuer string
	// Aliases is the alias in the realm of each Firebase provider, by its id:
	// "google.com": "google", "saml.acme": "acme".
	Aliases map[string]string
	// Passwords puts the users' Firebase password hashes into the file, for the
	// Auth API to check at their first sign-in (PasswordConfig.FirebaseHash).
	Passwords bool
}

// ProviderAccount is one way in which an imported user signs in, as Firebase
// names it.
type ProviderAccount struct {
	ProviderID string
	RawID      string
}

// RealmReport says how the users of an import get into the realm.
type RealmReport struct {
	// Users counts those for the realm to load.
	Users int `json:"users"`
	// NewPassword counts those of them who signed in with a password or an
	// email link and whose password doesn't come along. The realm has their
	// address and no password.
	NewPassword int `json:"newPassword"`
	// Passwords counts those whose Firebase password goes on working.
	Passwords int `json:"passwords"`
	// LeftOut is who had a provider that has no alias, by its id. They may
	// have another way in.
	LeftOut map[string][]string `json:"leftOut"`
	// NoWayIn is who has none: no address and no provider with an alias. They
	// aren't in the realm. Anonymous users aren't named.
	NoWayIn []string `json:"noWayIn"`
}

// realmUser is Keycloak's UserRepresentation.
type realmUser struct {
	ID            string              `json:"id"`
	Username      string              `json:"username"`
	Email         string              `json:"email,omitempty"`
	EmailVerified bool                `json:"emailVerified"`
	FirstName     string              `json:"firstName,omitempty"`
	LastName      string              `json:"lastName,omitempty"`
	Enabled       bool                `json:"enabled"`
	Created       int64               `json:"createdTimestamp,omitempty"`
	Identities    []realmIdentity     `json:"federatedIdentities,omitempty"`
	Attributes    map[string][]string `json:"attributes,omitempty"`
}

type realmIdentity struct {
	Provider string `json:"identityProvider"`
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
}

// Check says what is wrong with the settings.
func (r Realm) Check() error {
	base, realm, ok := strings.Cut(r.Issuer, "/realms/")
	if !ok || realm == "" || strings.Contains(realm, "/") || !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return fmt.Errorf("realm %q is not https://{host}/realms/{realm}, as the iss of its tokens has it", r.Issuer)
	}
	for id, alias := range r.Aliases {
		if id == "" || alias == "" {
			return errors.New("a provider needs its Firebase id and its alias in the realm")
		}
		if id == "password" || id == "phone" {
			return fmt.Errorf("%s is no provider that a realm can have an alias for", id)
		}
	}
	return nil
}

// userID is the id that a user has in the realm: a UUID (version 5) made from
// the realm and the uid, so that every import comes to the same one.
func (r Realm) userID(uid string) string {
	h := sha1.New() //nolint:gosec // see the import
	// The namespace for URLs, RFC 9562 appendix.
	h.Write([]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8})
	_, _ = io.WriteString(h, r.Issuer+"/users/"+uid)
	b := h.Sum(nil)[:16]
	b[6], b[8] = b[6]&0x0f|0x50, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// carries says whether the user's Firebase password goes into the realm.
func (r Realm) carries(u *ImportUser) bool { return r.Passwords && u.Password != nil && u.Email != "" }

// Link adds to each user the link that finds them when they sign in through
// the realm. Call it before the import. Users with no way in get none.
func (r Realm) Link(users []ImportUser) *RealmReport {
	rep := &RealmReport{LeftOut: map[string][]string{}, NoWayIn: []string{}}
	for i := range users {
		u := &users[i]
		password, in := false, u.Email != ""
		for _, a := range u.Accounts {
			switch {
			case a.ProviderID == "password":
				password = true
			case r.Aliases[a.ProviderID] != "" && a.RawID != "":
				in = true
			case !slices.Contains(rep.LeftOut[a.ProviderID], u.UID):
				rep.LeftOut[a.ProviderID] = append(rep.LeftOut[a.ProviderID], u.UID)
			}
		}
		if !in {
			if !u.Anonymous {
				rep.NoWayIn = append(rep.NoWayIn, u.UID)
			}
			continue
		}
		rep.Users++
		if password && !r.carries(u) {
			rep.NewPassword++
		}
		u.Providers = append(u.Providers, ProviderLink{Issuer: r.Issuer, Subject: r.userID(u.UID)})
	}
	return rep
}

// WriteUsers writes the users that Link linked as a file for Keycloak's
// partial import. It leaves out those that the import did: a conflict, or
// somebody who was deleted here. The report then counts those that are left.
func (r Realm) WriteUsers(w io.Writer, users []ImportUser, imported *ImportReport) error {
	out := map[string]bool{}
	for _, c := range imported.Conflicts {
		out[c.UID] = true
	}
	for _, uid := range imported.Deleted {
		out[uid] = true
	}
	list := []realmUser{}
	names := map[string]bool{}
	carried, without := 0, 0
	for _, u := range users {
		link := ProviderLink{Issuer: r.Issuer, Subject: r.userID(u.UID)}
		if out[u.UID] || !slices.Contains(u.Providers, link) {
			continue
		}
		ru := realmUser{ID: link.Subject, Username: strings.ToLower(u.Email), Email: u.Email, EmailVerified: u.EmailVerified, Enabled: !u.Disabled}
		// Firebase can have two users with one address.
		if ru.Username == "" || names[ru.Username] {
			ru.Username = u.UID
		}
		names[ru.Username] = true
		if !u.CreatedAt.IsZero() {
			ru.Created = u.CreatedAt.UnixMilli()
		}
		if name := strings.Fields(u.DisplayName); len(name) > 0 {
			ru.FirstName = name[0]
			if last := len(name) - 1; last > 0 {
				ru.FirstName, ru.LastName = strings.Join(name[:last], " "), name[last]
			}
		}
		if r.carries(&u) {
			ru.Attributes = map[string][]string{hashAttribute: {u.Password.String()}}
			carried++
		} else if slices.ContainsFunc(u.Accounts, func(a ProviderAccount) bool { return a.ProviderID == providerPassword }) {
			without++
		}
		for _, a := range u.Accounts {
			if alias := r.Aliases[a.ProviderID]; alias != "" && a.RawID != "" {
				name := u.Email
				if name == "" {
					name = a.RawID
				}
				ru.Identities = append(ru.Identities, realmIdentity{Provider: alias, UserID: a.RawID, UserName: name})
			}
		}
		list = append(list, ru)
	}
	if imported.Realm != nil {
		imported.Realm.Users, imported.Realm.Passwords, imported.Realm.NewPassword = len(list), carried, without
		imported.PasswordHashesSkipped = max(0, imported.PasswordHashesSkipped-carried)
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	return enc.Encode(struct {
		IfExists string      `json:"ifResourceExists"`
		Users    []realmUser `json:"users"`
	}{"SKIP", list})
}
