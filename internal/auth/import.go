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

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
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
	// Accounts are the ways they signed in before, for a Realm.
	Accounts  []ProviderAccount
	CreatedAt time.Time
	// Password is their Firebase password hash, for a Realm with Passwords.
	Password *passwordHash
	// Anonymous is true for a user with no email and no provider.
	Anonymous bool
	// The rest is only in an export of our own (Directory.Export).
	EmailFrom       *ProviderLink
	DisplayNameFrom *ProviderLink
	UpgradedAt      *time.Time
	ValidSince      *time.Time
}

// ImportReport says what an import did, or would do in a dry run.
type ImportReport struct {
	DryRun    bool             `json:"dryRun"`
	Created   []string         `json:"created"`
	Updated   []string         `json:"updated"`
	Unchanged int              `json:"unchanged"`
	Conflicts []ImportConflict `json:"conflicts"`
	// Deleted is who was left out because they were deleted here, each once and
	// in the order of the import.
	Deleted []string `json:"deleted"`
	// Access is whose access changes, of the users who are here already, in
	// the order of the import.
	Access []AccessChange `json:"access"`
	// PasswordHashesSkipped counts users whose password hash was left out.
	// Only a realm can take them (Realm.Passwords).
	PasswordHashesSkipped int `json:"passwordHashesSkipped"`
	// ProvidersSkipped counts provider links with no OIDC issuer to link
	// (password, facebook.com and so on), by provider id.
	ProvidersSkipped map[string]int `json:"providersSkipped"`
	// PasswordHashesUnusable is whose hash no realm could use, by the reason.
	PasswordHashesUnusable map[string][]string `json:"passwordHashesUnusable,omitempty"`
	// Realm says how they get into the realm that signs them in from now on,
	// if the import is told of one (Realm.Link).
	Realm *RealmReport `json:"realm,omitempty"`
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

// ParseFirebaseExport reads the output of `firebase auth:export --format=json`,
// which names no provider "phone" or "password", nor any of OIDC or SAML, and
// that of users-main.ts in migrate/firebase-bridge, which has them all.
// Each user is linked to the project's Firebase issuer under its uid, so a
// preserveSubject sign-in finds it, to Google and Apple under their rawId,
// and to their phone number (PhoneConfig). Custom claims become claims, except a roles array of strings, which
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
			Salt             string `json:"salt"`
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
	phones := map[string]int{}
	for _, fu := range exp.Users {
		phones[fu.PhoneNumber]++
	}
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
			if h, err := exportedHash(fu.Salt, fu.PasswordHash); err != nil {
				if rep.PasswordHashesUnusable == nil {
					rep.PasswordHashesUnusable = map[string][]string{}
				}
				rep.PasswordHashesUnusable[err.Error()] = append(rep.PasswordHashesUnusable[err.Error()], fu.LocalID)
			} else {
				u.Password = &h
			}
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
			u.Accounts = append(u.Accounts, ProviderAccount{ProviderID: p.ProviderID, RawID: p.RawID})
			if p.ProviderID == phoneIssuer && phonePattern.MatchString(p.RawID) {
				u.Providers = append(u.Providers, phoneLink(p.RawID))
				continue
			}
			iss, ok := firebaseProviders[p.ProviderID]
			if !ok || p.RawID == "" {
				rep.ProvidersSkipped[p.ProviderID]++
				continue
			}
			u.Providers = append(u.Providers, ProviderLink{Issuer: iss, Subject: p.RawID})
		}
		has := func(provider string) bool {
			return slices.ContainsFunc(u.Accounts, func(a ProviderAccount) bool { return a.ProviderID == provider })
		}
		// Firebase has a number once. In a file that has it twice it is nobody's.
		if phonePattern.MatchString(fu.PhoneNumber) && phones[fu.PhoneNumber] == 1 && !has(phoneIssuer) {
			u.Accounts = append(u.Accounts, ProviderAccount{ProviderID: phoneIssuer, RawID: fu.PhoneNumber})
			u.Providers = append(u.Providers, phoneLink(fu.PhoneNumber))
		}
		if fu.Email != "" && !has(providerPassword) && (fu.PasswordHash != "" || len(u.Accounts) == 0) {
			u.Accounts = append(u.Accounts, ProviderAccount{ProviderID: providerPassword, RawID: fu.Email})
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
// written when nothing changed. A user who was deleted here is left out, and
// nothing is written about them. A user is skipped as a conflict, with
// nothing written, when its uid is invalid or one of its links belongs to
// another user. As with preserveSubject, the user is written before its
// links are claimed, so one whose link somebody else gets in between is a
// conflict that is written. With KeepAccess, the disabled flag, roles and
// claims of a user that exists win instead, exactly as they are stored. rep may
// carry counts from the parser; it is returned filled in, also with an error,
// and then says what was done by then.
func (d *Directory) ImportWith(ctx context.Context, users []ImportUser, opts ImportOptions, rep *ImportReport, by event.Origin) (*ImportReport, error) {
	if rep == nil {
		rep = &ImportReport{}
	}
	if rep.ProvidersSkipped == nil {
		rep.ProvidersSkipped = map[string]int{}
	}
	rep.DryRun = opts.DryRun
	rep.Created, rep.Updated, rep.Conflicts = []string{}, []string{}, []ImportConflict{}
	rep.Access, rep.Deleted = []AccessChange{}, []string{}
	deleted := map[string]bool{}
	for _, iu := range users {
		res, err := d.importUser(ctx, iu, opts, by)
		switch {
		case res.deleted:
			if !deleted[iu.UID] {
				deleted[iu.UID] = true
				rep.Deleted = append(rep.Deleted, iu.UID)
			}
		case res.wrote == event.UserCreated:
			rep.Created = append(rep.Created, iu.UID)
		case res.wrote == event.UserUpdated:
			rep.Updated = append(rep.Updated, iu.UID)
		case res.conflict == "" && err == nil:
			rep.Unchanged++
		}
		if res.access != nil {
			rep.Access = append(rep.Access, *res.access)
		}
		if res.conflict != "" {
			rep.Conflicts = append(rep.Conflicts, ImportConflict{UID: iu.UID, Reason: res.conflict})
		}
		if err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// importResult is what became of one user of an import, or would in a dry run.
type importResult struct {
	wrote    string        // the type of the event about them, if there is one
	access   *AccessChange // what it changed about their access
	conflict string        // why they were skipped
	deleted  bool          // they were deleted here
}

// importUser imports one user. If somebody else writes to them between the read
// and the write, it starts anew. With an error, the result is what was done.
func (d *Directory) importUser(ctx context.Context, iu ImportUser, opts ImportOptions, by event.Origin) (importResult, error) {
	if !validUID(iu.UID) {
		return importResult{conflict: "uid must be 1 to 128 characters with no /"}, nil
	}
	var res importResult
	var err error
	for range changeAttempts {
		res, err = d.importRecord(ctx, iu, opts, by)
		if !errors.Is(err, errConcurrent) {
			break
		}
	}
	if err != nil || opts.DryRun || res.deleted || res.conflict != "" {
		return res, err
	}
	claimed, taken, err := d.importLinks(ctx, iu, by)
	res.conflict = taken
	if len(claimed) == 0 && taken == "" && err == nil {
		return res, nil
	}
	// Whoever was deleted since the read has been erased without these links, and
	// a link that they had may be somebody else's by now.
	if _, _, _, rerr := d.read(ctx, iu.UID); errors.Is(rerr, errDeleted) {
		if errors.Is(err, errDeleted) {
			err = nil
		}
		res.deleted = res.wrote == ""
		if res.deleted {
			res.conflict = ""
		}
		if uerr := d.unlink(ctx, claimed); uerr != nil && err == nil {
			err = fmt.Errorf("import %s: they were deleted meanwhile, but not their links: %w", iu.UID, uerr)
		}
	} else if rerr != nil && err == nil {
		err = rerr
	}
	return res, err
}

// importRecord writes one user's record, if they weren't deleted, none of their
// links is another user's and it changes. The error is errConcurrent if
// somebody else wrote to them meanwhile.
func (d *Directory) importRecord(ctx context.Context, iu ImportUser, opts ImportOptions, by event.Origin) (importResult, error) {
	cur, stored, seq, err := d.read(ctx, iu.UID)
	if errors.Is(err, errDeleted) {
		return importResult{deleted: true}, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return importResult{}, err
	}
	for _, l := range iu.Providers {
		taken, err := d.taken(ctx, l, iu.UID)
		if err != nil {
			return importResult{}, err
		}
		if taken == "" {
			continue
		}
		// It may be somebody else's because the user was deleted since the read.
		if _, _, _, err := d.read(ctx, iu.UID); errors.Is(err, errDeleted) {
			return importResult{deleted: true}, nil
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return importResult{}, err
		}
		return importResult{conflict: taken}, nil
	}
	next := merged(cur, iu)
	if cur != nil && opts.KeepAccess {
		next.Disabled, next.Roles, next.Custom = cur.Disabled, cur.Roles, cur.Custom
	}
	var res importResult
	var record any = next
	switch {
	case cur == nil:
		res.wrote, err = event.UserCreated, nil
	case sameUser(cur, next) || sameRecord(stored, next):
		return res, nil
	case opts.KeepAccess:
		res.wrote = event.UserUpdated
		record, err = withAccessOf(stored, next)
	default:
		res.wrote = event.UserUpdated
		res.access, err = accessChange(cur, stored, next)
	}
	if err == nil && !opts.DryRun {
		if cur == nil {
			err = d.putImported(ctx, iu.UID, record, by)
		} else {
			err = d.putData(ctx, res.wrote, iu.UID, record, seq, by)
		}
	}
	if err != nil {
		return importResult{}, fmt.Errorf("import %s: %w", iu.UID, err)
	}
	return res, nil
}

// importLinks claims the links of a user who is here. It stops at one that
// somebody else got since the user was looked at, and says whose it is. claimed
// are the sequences of the events that it wrote. The error is errDeleted if a
// link can't be claimed since the user was deleted meanwhile.
func (d *Directory) importLinks(ctx context.Context, iu ImportUser, by event.Origin) (claimed []uint64, taken string, err error) {
	for _, l := range iu.Providers {
		var seq uint64
		for range changeAttempts {
			seq, err = d.claimNew(ctx, l, iu.UID, by)
			if !errors.Is(err, ErrAlreadyInUse) {
				break
			}
			taken, terr := d.taken(ctx, l, iu.UID)
			if terr != nil || taken != "" {
				return claimed, taken, terr
			}
			// It was given up since: try again. Or it is still that of the
			// user, who was deleted since.
			if _, _, _, rerr := d.read(ctx, iu.UID); errors.Is(rerr, errDeleted) {
				return claimed, "", fmt.Errorf("import %s: link %s: %w", iu.UID, l.Issuer, rerr)
			}
		}
		if err != nil {
			return claimed, "", fmt.Errorf("import %s: link %s: %w", iu.UID, l.Issuer, err)
		}
		if seq != 0 {
			claimed = append(claimed, seq)
		}
	}
	return claimed, "", nil
}

// taken says whose a link is, if it isn't uid's. It is also taken if they were
// deleted and their erasure hasn't come to it yet.
func (d *Directory) taken(ctx context.Context, l ProviderLink, uid string) (string, error) {
	ev, _, err := d.last(ctx, subject.AuthLink(d.Project, d.Env, l.Issuer, l.Subject))
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var ld linkData
	if err := json.Unmarshal(ev.Data, &ld); err != nil {
		return "", err
	}
	if ld.UID == uid {
		return "", nil
	}
	is := fmt.Sprintf("%s %s is linked to user %s", l.Issuer, l.Subject, ld.UID)
	if _, _, _, err := d.read(ctx, ld.UID); errors.Is(err, errDeleted) {
		return is + ", who was deleted and isn't erased yet", nil
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	return is, nil
}

// unlink takes back the links that an import has just claimed.
func (d *Directory) unlink(ctx context.Context, claimed []uint64) error {
	st, err := d.JS.Stream(ctx, d.Stream())
	if err != nil {
		return err
	}
	for _, seq := range claimed {
		if err := st.SecureDeleteMsg(ctx, seq); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
			return err
		}
	}
	return nil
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
	u.EmailFrom, u.DisplayNameFrom = iu.EmailFrom, iu.DisplayNameFrom
	if u.UpgradedAt == nil {
		u.UpgradedAt = iu.UpgradedAt
	}
	// Whoever was signed out stays so.
	if iu.ValidSince != nil && (u.ValidSince == nil || iu.ValidSince.After(*u.ValidSince)) {
		u.ValidSince = iu.ValidSince
	}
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

// sameRecord is sameUser for a record as it is stored, in which large numbers
// in the claims aren't rounded.
func sameRecord(stored json.RawMessage, u *User) bool {
	raw, err := json.Marshal(u)
	if err != nil {
		return false
	}
	was, err := exactClaims(stored)
	if err != nil {
		return false
	}
	is, err := exactClaims(raw)
	return err == nil && sameJSON(was, is)
}

func sameUser(a, b *User) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
