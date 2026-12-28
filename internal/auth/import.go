package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

// ImportUser is one user to import with a given uid.
type ImportUser struct {
	UID           string
	Email         string
	EmailVerified bool
	DisplayName   string
	Disabled      bool
	Roles         []string
	Custom        map[string]any
	Providers     []ProviderLink
	CreatedAt     time.Time
	// Anonymous is true for a user with no email and no provider.
	Anonymous bool
}

// ImportReport says what an import did, or would do in a dry run.
type ImportReport struct {
	DryRun    bool             `json:"dryRun"`
	Created   []string         `json:"created"`
	Updated   []string         `json:"updated"`
	Unchanged int              `json:"unchanged"`
	Conflicts []ImportConflict `json:"conflicts"`
	// Access is whose access changes, of the users who are here already, in
	// the order of the import.
	Access []AccessChange `json:"access"`
	// PasswordHashesSkipped counts users whose password hash was left out:
	// Flyerbase has no email and password sign-in.
	PasswordHashesSkipped int `json:"passwordHashesSkipped"`
	// ProvidersSkipped counts provider links with no OIDC issuer to link
	// (phone, password, facebook.com and so on), by provider id.
	ProvidersSkipped map[string]int `json:"providersSkipped"`
}

// ImportConflict is a user the import skipped.
type ImportConflict struct {
	UID    string `json:"uid"`
	Reason string `json:"reason"`
}

// AccessChange is what an import changes about a user's access. What stays
// the same is nil or false.
type AccessChange struct {
	UID      string      `json:"uid"`
	Disabled *bool       `json:"disabled,omitempty"`
	Roles    *RoleChange `json:"roles,omitempty"`
	// Claims says that claims other than the roles become different.
	Claims bool `json:"claims,omitempty"`
}

// RoleChange is a user's roles before and after, each once and sorted.
type RoleChange struct {
	From []string `json:"from"`
	To   []string `json:"to"`
}

// ImportOptions says how an Import treats the users who are here already.
type ImportOptions struct {
	// DryRun reports what the import would do, and writes nothing.
	DryRun bool
	// KeepAccess leaves whether they are disabled, their roles and their
	// claims as they are.
	KeepAccess bool
}

// FirebaseIssuer is the ID token issuer of a Firebase project.
func FirebaseIssuer(project string) string {
	return "https://securetoken.google.com/" + project
}

// firebaseProviders maps Firebase provider ids to the OIDC issuer whose sub
// is the provider's rawId.
var firebaseProviders = map[string]string{
	"google.com": "https://accounts.google.com",
	"apple.com":  "https://appleid.apple.com",
}

// validUID reports whether an outside id can be a Flyerbase uid: Firebase
// uids are at most 128 characters, and a / would break users/{uid} paths.
func validUID(uid string) bool {
	return uid != "" && len(uid) <= 128 && !strings.Contains(uid, "/")
}

// ParseFirebaseExport reads the output of `firebase auth:export --format=json`.
// Each user is linked to the project's Firebase issuer under its uid, so a
// preserveSubject sign-in finds it, and to Google and Apple under their
// rawId. Custom claims become claims, except a roles array of strings, which
// becomes roles. The report carries the counts of what was left out.
func ParseFirebaseExport(r io.Reader, project string) ([]ImportUser, *ImportReport, error) {
	var exp struct {
		Users []struct {
			LocalID          string `json:"localId"`
			Email            string `json:"email"`
			EmailVerified    bool   `json:"emailVerified"`
			DisplayName      string `json:"displayName"`
			PhoneNumber      string `json:"phoneNumber"`
			Disabled         bool   `json:"disabled"`
			CreatedAt        string `json:"createdAt"`
			PasswordHash     string `json:"passwordHash"`
			CustomAttributes string `json:"customAttributes"`
			ProviderUserInfo []struct {
				ProviderID string `json:"providerId"`
				RawID      string `json:"rawId"`
			} `json:"providerUserInfo"`
		} `json:"users"`
	}
	if err := json.NewDecoder(r).Decode(&exp); err != nil {
		return nil, nil, fmt.Errorf("firebase export: %w", err)
	}
	if project == "" {
		return nil, nil, errors.New("firebase export: the Firebase project id is needed for the issuer")
	}
	rep := &ImportReport{ProvidersSkipped: map[string]int{}}
	out := make([]ImportUser, 0, len(exp.Users))
	for _, fu := range exp.Users {
		u := ImportUser{
			UID: fu.LocalID, Email: fu.Email, EmailVerified: fu.EmailVerified,
			DisplayName: fu.DisplayName, Disabled: fu.Disabled,
			Providers: []ProviderLink{{Issuer: FirebaseIssuer(project), Subject: fu.LocalID}},
		}
		if ms, err := strconv.ParseInt(fu.CreatedAt, 10, 64); err == nil {
			u.CreatedAt = time.UnixMilli(ms).UTC()
		}
		if fu.PasswordHash != "" {
			rep.PasswordHashesSkipped++
		}
		if fu.CustomAttributes != "" {
			var attrs map[string]any
			if err := json.Unmarshal([]byte(fu.CustomAttributes), &attrs); err != nil {
				return nil, nil, fmt.Errorf("firebase export: user %s: customAttributes: %w", fu.LocalID, err)
			}
			if rs, ok := attrs["roles"].([]any); ok {
				roles := make([]string, 0, len(rs))
				for _, r := range rs {
					if s, ok := r.(string); ok {
						roles = append(roles, s)
					}
				}
				if len(roles) == len(rs) {
					u.Roles = roles
					delete(attrs, "roles")
				}
			}
			if len(attrs) > 0 {
				u.Custom = attrs
			}
		}
		for _, p := range fu.ProviderUserInfo {
			iss, ok := firebaseProviders[p.ProviderID]
			if !ok || p.RawID == "" {
				rep.ProvidersSkipped[p.ProviderID]++
				continue
			}
			u.Providers = append(u.Providers, ProviderLink{Issuer: iss, Subject: p.RawID})
		}
		u.Anonymous = fu.Email == "" && fu.PhoneNumber == "" && len(fu.ProviderUserInfo) == 0
		out = append(out, u)
	}
	return out, rep, nil
}

// Import is ImportWith without its options but the dry run.
func (d *Directory) Import(ctx context.Context, users []ImportUser, dryRun bool, rep *ImportReport, by event.Origin) (*ImportReport, error) {
	return d.ImportWith(ctx, users, ImportOptions{DryRun: dryRun}, rep, by)
}

// ImportWith creates or updates users with given uids, for a migration. It is
// idempotent: a user that exists is merged (provider links are added, the
// import's profile, roles, claims and disabled flag win) and nothing is
// written when nothing changed. A user is skipped as a conflict, with
// nothing written, when its uid is invalid or one of its links belongs to
// another user. As with preserveSubject, the user is written before its
// links are claimed. With KeepAccess, the disabled flag, roles and claims of
// a user that exists win instead, exactly as they are stored. rep may carry
// counts from the parser; it is returned filled in.
func (d *Directory) ImportWith(ctx context.Context, users []ImportUser, opts ImportOptions, rep *ImportReport, by event.Origin) (*ImportReport, error) {
	if rep == nil {
		rep = &ImportReport{}
	}
	if rep.ProvidersSkipped == nil {
		rep.ProvidersSkipped = map[string]int{}
	}
	rep.DryRun = opts.DryRun
	rep.Created, rep.Updated, rep.Conflicts = []string{}, []string{}, []ImportConflict{}
	rep.Access = []AccessChange{}
	for _, iu := range users {
		conflict := func(reason string) {
			rep.Conflicts = append(rep.Conflicts, ImportConflict{UID: iu.UID, Reason: reason})
		}
		if !validUID(iu.UID) {
			conflict("uid must be 1 to 128 characters with no /")
			continue
		}
		cur, stored, seq, gerr := d.read(ctx, iu.UID)
		if gerr != nil && !errors.Is(gerr, ErrNotFound) {
			return rep, gerr
		}
		taken := ""
		for _, l := range iu.Providers {
			owner, err := d.ByProvider(ctx, l)
			if err == nil && owner.UID != iu.UID {
				taken = fmt.Sprintf("%s %s is linked to user %s", l.Issuer, l.Subject, owner.UID)
				break
			}
			if err != nil && !errors.Is(err, ErrNotFound) {
				return rep, err
			}
		}
		if taken != "" {
			conflict(taken)
			continue
		}
		next := merged(cur, iu)
		if cur != nil && opts.KeepAccess {
			next.Disabled, next.Roles, next.Custom = cur.Disabled, cur.Roles, cur.Custom
		}
		var err error
		switch {
		case cur == nil:
			rep.Created = append(rep.Created, iu.UID)
			if !opts.DryRun {
				err = d.put(ctx, event.UserCreated, next, 0, by)
			}
		case !sameUser(cur, next):
			rep.Updated = append(rep.Updated, iu.UID)
			var record any = next
			if opts.KeepAccess {
				record, err = withAccessOf(stored, next)
			} else if ch, cerr := accessChange(cur, stored, next); cerr != nil {
				err = cerr
			} else if ch != nil {
				rep.Access = append(rep.Access, *ch)
			}
			if err == nil && !opts.DryRun {
				err = d.putData(ctx, event.UserUpdated, iu.UID, record, seq, by)
			}
		default:
			rep.Unchanged++
		}
		if err != nil {
			return rep, fmt.Errorf("import %s: %w", iu.UID, err)
		}
		if opts.DryRun {
			continue
		}
		for _, l := range iu.Providers {
			if err := d.claim(ctx, l, iu.UID, by); err != nil {
				return rep, fmt.Errorf("import %s: link %s: %w", iu.UID, l.Issuer, err)
			}
		}
	}
	return rep, nil
}

// merged is cur with the import applied, or a new user when cur is nil.
func merged(cur *User, iu ImportUser) *User {
	u := &User{UID: iu.UID, CreatedAt: iu.CreatedAt, Anonymous: iu.Anonymous}
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	if cur != nil {
		c := *cur
		c.Providers = slices.Clone(cur.Providers)
		u = &c
		if u.Anonymous && !iu.Anonymous {
			now := time.Now().UTC()
			u.Anonymous, u.UpgradedAt = false, &now
		}
	}
	for _, l := range iu.Providers {
		if !slices.Contains(u.Providers, l) {
			u.Providers = append(u.Providers, l)
		}
	}
	u.Email, u.EmailVerified, u.DisplayName = iu.Email, iu.EmailVerified, iu.DisplayName
	u.Disabled, u.Roles, u.Custom = iu.Disabled, iu.Roles, iu.Custom
	return u
}

// withAccessOf is u's record with the access that the stored one has. It is
// taken as it is written there, since User would round large numbers in the
// claims.
func withAccessOf(stored json.RawMessage, u *User) (map[string]json.RawMessage, error) {
	var old, record map[string]json.RawMessage
	if err := json.Unmarshal(stored, &old); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(u)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	for _, field := range []string{"disabled", "roles", "claims"} {
		delete(record, field)
		if v, ok := old[field]; ok {
			record[field] = v
		}
	}
	return record, nil
}

// accessChange is what a user's access becomes with next, or nil if it stays
// the same.
func accessChange(cur *User, stored json.RawMessage, next *User) (*AccessChange, error) {
	ch := AccessChange{UID: next.UID}
	if cur.Disabled != next.Disabled {
		ch.Disabled = &next.Disabled
	}
	from, to := append([]string{}, distinct(cur.Roles)...), append([]string{}, distinct(next.Roles)...)
	if !slices.Equal(from, to) {
		ch.Roles = &RoleChange{From: from, To: to}
	}
	var old struct {
		Claims json.RawMessage `json:"claims"`
	}
	if err := json.Unmarshal(stored, &old); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(next.Custom)
	if err != nil {
		return nil, err
	}
	was, err := exactClaims(old.Claims)
	if err != nil {
		return nil, err
	}
	is, err := exactClaims(raw)
	if err != nil {
		return nil, err
	}
	ch.Claims = !sameJSON(was, is)
	if ch.Disabled == nil && ch.Roles == nil && !ch.Claims {
		return nil, nil
	}
	return &ch, nil
}

// exactClaims reads claims with their numbers as they are written. None are
// an empty object.
func exactClaims(raw json.RawMessage) (map[string]any, error) {
	claims := map[string]any{}
	if len(raw) == 0 {
		return claims, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return claims, dec.Decode(&claims)
}

// sameJSON compares what exactClaims reads. Numbers are the same if their
// values are, so 1.0 is 1.
func sameJSON(a, b any) bool {
	switch a := a.(type) {
	case map[string]any:
		b, ok := b.(map[string]any)
		return ok && maps.EqualFunc(a, b, sameJSON)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, sameJSON)
	case json.Number:
		b, ok := b.(json.Number)
		if !ok || a == b {
			return ok
		}
		const bits = 512 // more than any float64 or usual id needs
		x, _, errA := big.ParseFloat(a.String(), 10, bits, big.ToNearestEven)
		y, _, errB := big.ParseFloat(b.String(), 10, bits, big.ToNearestEven)
		return errA == nil && errB == nil && x.Cmp(y) == 0
	}
	return a == b
}

func sameUser(a, b *User) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
