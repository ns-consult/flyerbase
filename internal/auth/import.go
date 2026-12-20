package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// Import creates or updates users with given uids, for a migration. It is
// idempotent: a user that exists is merged (provider links are added, the
// import's profile, roles, claims and disabled flag win) and nothing is
// written when nothing changed. A user is skipped as a conflict, with
// nothing written, when its uid is invalid or one of its links belongs to
// another user. As with preserveSubject, the user is written before its
// links are claimed. rep may carry counts from the parser; it is returned
// filled in.
func (d *Directory) Import(ctx context.Context, users []ImportUser, dryRun bool, rep *ImportReport, by event.Origin) (*ImportReport, error) {
	if rep == nil {
		rep = &ImportReport{}
	}
	if rep.ProvidersSkipped == nil {
		rep.ProvidersSkipped = map[string]int{}
	}
	rep.DryRun = dryRun
	rep.Created, rep.Updated, rep.Conflicts = []string{}, []string{}, []ImportConflict{}
	for _, iu := range users {
		conflict := func(reason string) {
			rep.Conflicts = append(rep.Conflicts, ImportConflict{UID: iu.UID, Reason: reason})
		}
		if !validUID(iu.UID) {
			conflict("uid must be 1 to 128 characters with no /")
			continue
		}
		cur, seq, gerr := d.get(ctx, iu.UID)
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
		var err error
		switch {
		case cur == nil:
			rep.Created = append(rep.Created, iu.UID)
			if !dryRun {
				err = d.put(ctx, event.UserCreated, next, 0, by)
			}
		case !sameUser(cur, next):
			rep.Updated = append(rep.Updated, iu.UID)
			if !dryRun {
				err = d.put(ctx, event.UserUpdated, next, seq, by)
			}
		default:
			rep.Unchanged++
		}
		if err != nil {
			return rep, fmt.Errorf("import %s: %w", iu.UID, err)
		}
		if dryRun {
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

func sameUser(a, b *User) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
