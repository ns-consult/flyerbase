package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
)

// FirebaseWay is how the users come back to a Firebase project.
type FirebaseWay struct {
	// Old is the project's own export of now. What Flyerbase doesn't have is
	// taken from it: password hashes, photos, second factors, and accounts at
	// providers that the import left out.
	Old io.Reader
	// Realm, if set, is asked which providers its users sign in with. Aliases
	// is the alias there of each Firebase provider, as in Realm.
	Realm   *KeycloakAdmin
	Aliases map[string]string
}

// FirebaseReport says what ExportFirebase did.
type FirebaseReport struct {
	// Users counts those in the file: who is new to Firebase or differs there.
	Users int `json:"users"`
	// Unchanged counts who is the same in Firebase, and so not in the file.
	Unchanged int `json:"unchanged"`
	// Passwords counts those in the file who keep their Firebase password.
	Passwords int `json:"passwords"`
	// NewPassword is who is in the file with an address and needs a new
	// password, or an email link, to sign in with it.
	NewPassword []string `json:"newPassword"`
	// LeftOut is who signs in here in a way that isn't in the file, or did in
	// Firebase in a way that is gone here, by the provider.
	LeftOut map[string][]string `json:"leftOut"`
	// NoWayIn is who has no address, number or provider in the file.
	NoWayIn []string `json:"noWayIn"`
	// Refused is who isn't in the file, since Firebase wouldn't take them.
	Refused []ImportConflict `json:"refused"`
	// Deleted is who was deleted here and is still in Firebase.
	Deleted []string `json:"deleted"`
	// OnlyInFirebase counts who is there and was never here.
	OnlyInFirebase int `json:"onlyInFirebase"`
}

// What `firebase auth:import` takes. It refuses a file with anything else.
var (
	firebaseUserKeys = []string{
		"localId", "email", "emailVerified", "passwordHash", "salt", "displayName", "photoUrl", "createdAt", "lastSignedInAt",
		"providerUserInfo", "phoneNumber", "disabled", "customAttributes", "mfaInfo",
	}
	firebaseProviderKeys = []string{"providerId", "rawId", "email", "displayName", "photoUrl"}
	firebaseProviderIDs  = []string{
		"google.com", "facebook.com", "twitter.com", "github.com", "apple.com", "microsoft.com", "gc.apple.com", "playgames.google.com",
		"linkedin.com", "yahoo.com",
	}
)

// firebaseReserved are the claims that Firebase refuses in customAttributes.
var firebaseReserved = []string{
	"iss", "aud", "sub", "iat", "exp", "nbf", "jti", "nonce", "azp", "acr", "amr", "cnf", "auth_time", "firebase", "at_hash", "c_hash",
}

// maxFirebaseClaims is how long customAttributes may be.
const maxFirebaseClaims = 1000

type firebaseUser map[string]any

func (u firebaseUser) str(k string) string { s, _ := u[k].(string); return s }

// providers is the user's accounts by the provider's id. phone and password
// aren't among them.
func (u firebaseUser) providers() map[string]map[string]any {
	out := map[string]map[string]any{}
	list, _ := u["providerUserInfo"].([]any)
	for _, p := range list {
		m, _ := p.(map[string]any)
		if id, _ := m["providerId"].(string); id != "" && id != phoneIssuer && id != providerPassword {
			out[id] = m
		}
	}
	return out
}

// ExportFirebase writes the users who are new to a Firebase project, or
// differ there, as a file for `firebase auth:import`. That import replaces a
// user as a whole, so whoever is the same stays out of it.
//
// Whoever was signed out everywhere here comes without their Firebase password
// and without accounts that Flyerbase doesn't know of: a new password and an
// account taken over by its owner both do that, and what was in Firebase before
// must not let anybody in again.
func (d *Directory) ExportFirebase(ctx context.Context, w io.Writer, way FirebaseWay) (*FirebaseReport, error) {
	old, err := firebaseUsers(way.Old)
	if err != nil {
		return nil, err
	}
	var all bytes.Buffer
	if _, err := d.Export(ctx, &all); err != nil {
		return nil, err
	}
	users, err := ParseExport(&all)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(users, func(a, b ImportUser) int { return strings.Compare(a.UID, b.UID) })
	accounts, err := way.accounts(ctx, users)
	if err != nil {
		return nil, err
	}

	rep := &FirebaseReport{LeftOut: map[string][]string{}, NewPassword: []string{}, NoWayIn: []string{}, Refused: []ImportConflict{}, Deleted: []string{}}
	next := make([]firebaseUser, len(users))
	reasons := make([]string, len(users))
	owners := map[string][]int{} // of what Firebase has once
	for i := range users {
		u := &users[i]
		next[i], reasons[i] = way.user(u, old[u.UID], accounts[i], rep)
		for id, p := range next[i].providers() {
			raw, _ := p["rawId"].(string)
			owners[id+" account "+raw] = append(owners[id+" account "+raw], i)
		}
		for _, k := range []string{"email", "phoneNumber"} {
			if v := strings.ToLower(next[i].str(k)); v != "" {
				owners[k+" "+v] = append(owners[k+" "+v], i)
			}
		}
	}
	for _, what := range slices.Sorted(maps.Keys(owners)) {
		if is := owners[what]; len(is) > 1 {
			for _, i := range is {
				if reasons[i] == "" {
					reasons[i] = fmt.Sprintf("%d users have the %s", len(is), what)
				}
			}
		}
	}

	sep := "\n"
	_, err = io.WriteString(w, `{"users": [`)
	for i, u := range users {
		was := old[u.UID]
		delete(old, u.UID)
		if reasons[i] != "" {
			rep.Refused = append(rep.Refused, ImportConflict{UID: u.UID, Reason: reasons[i]})
			continue
		}
		if was != nil && sameFirebaseUser(was, next[i]) {
			rep.Unchanged++
			continue
		}
		rep.count(&u, was, next[i])
		var line []byte
		if line, err = plainJSON(next[i]); err == nil {
			_, err = fmt.Fprintf(w, "%s%s", sep, line)
		}
		if err != nil {
			return nil, err
		}
		sep = ",\n"
	}
	if err == nil {
		_, err = io.WriteString(w, "\n]}\n")
	}
	if err != nil {
		return nil, err
	}
	for _, uid := range slices.Sorted(maps.Keys(old)) {
		switch _, _, _, err := d.read(ctx, uid); {
		case errors.Is(err, errDeleted):
			rep.Deleted = append(rep.Deleted, uid)
		case err == nil || errors.Is(err, ErrNotFound):
			rep.OnlyInFirebase++
		default:
			return nil, err
		}
	}
	return rep, nil
}

func (r *FirebaseReport) count(u *ImportUser, was, next firebaseUser) {
	r.Users++
	ways := len(next.providers())
	switch {
	case next.str("passwordHash") != "":
		r.Passwords++
	case next.str("email") != "" && (ways == 0 || was.str("passwordHash") != ""):
		r.NewPassword = append(r.NewPassword, u.UID)
	case next.str("email") == "" && next.str("phoneNumber") == "" && ways == 0 && !u.Anonymous:
		r.NoWayIn = append(r.NoWayIn, u.UID)
	}
}

func (r *FirebaseReport) leaveOut(provider, uid string) {
	if !slices.Contains(r.LeftOut[provider], uid) {
		r.LeftOut[provider] = append(r.LeftOut[provider], uid)
	}
}

// firebaseUsers reads a project's export by the uid.
func firebaseUsers(r io.Reader) (map[string]firebaseUser, error) {
	var file struct {
		Users []firebaseUser `json:"users"`
	}
	if err := json.NewDecoder(r).Decode(&file); err != nil {
		return nil, fmt.Errorf("the Firebase export: %w", err)
	}
	if file.Users == nil {
		return nil, errors.New("the Firebase export: no users in it")
	}
	out := make(map[string]firebaseUser, len(file.Users))
	for _, u := range file.Users {
		if u.str("localId") == "" {
			return nil, errors.New("the Firebase export: a user has no localId")
		}
		if hash := u.str("passwordHash"); hash != "" {
			if b, err := anyBase64(hash); err == nil && string(b) == redacted {
				return nil, errors.New("the Firebase export has no password hashes, since whoever made it may not read them " +
					"(firebaseauth.configs.getHashConfig): with it, people would lose their passwords")
			}
			if _, err := exportedHash(u.str("salt"), hash); err != nil { // Firebase can't take it with the others
				delete(u, "passwordHash")
				delete(u, "salt")
			}
		}
		out[u.str("localId")] = u
	}
	return out, nil
}

// user is u as Firebase has them, starting from who they were there, and why it
// wouldn't take them.
func (way FirebaseWay) user(u *ImportUser, was firebaseUser, accounts []ProviderAccount, rep *FirebaseReport) (firebaseUser, string) {
	next := firebaseUser{"localId": u.UID, "emailVerified": u.EmailVerified, "disabled": u.Disabled}
	for _, k := range []string{"photoUrl", "createdAt", "lastSignedInAt", "mfaInfo", "passwordHash", "salt"} {
		if v, ok := was[k]; ok && v != nil {
			next[k] = v
		}
	}
	if u.ValidSince != nil || u.Email == "" {
		delete(next, "passwordHash")
		delete(next, "salt")
	}
	for k, v := range map[string]string{"email": u.Email, "displayName": u.DisplayName} {
		if v != "" {
			next[k] = v
		}
	}
	if was == nil && !u.CreatedAt.IsZero() {
		next["createdAt"] = strconv.FormatInt(u.CreatedAt.UnixMilli(), 10)
	}

	had := was.providers()
	list := []any{}
	taken := map[string]string{}
	add := func(id, raw string) {
		switch {
		case !slices.Contains(firebaseProviderIDs, id) || taken[id] != "" && taken[id] != raw:
			rep.leaveOut(id, u.UID)
		case taken[id] == "":
			taken[id] = raw
			p := map[string]any{"providerId": id, "rawId": raw}
			if had[id]["rawId"] == raw {
				p = keep(had[id], firebaseProviderKeys)
			}
			list = append(list, p)
		}
	}
	for _, a := range accounts {
		if a.ProviderID == phoneIssuer {
			next["phoneNumber"] = a.RawID
			continue
		}
		add(a.ProviderID, a.RawID)
	}
	if n := was.str("phoneNumber"); n != "" && next["phoneNumber"] == nil {
		rep.leaveOut(phoneIssuer, u.UID)
	}
	for _, id := range slices.Sorted(maps.Keys(had)) {
		if taken[id] != "" {
			continue
		}
		raw, _ := had[id]["rawId"].(string)
		// Flyerbase would know of these.
		_, known := firebaseProviders[id]
		if known || raw == "" || u.ValidSince != nil || way.Aliases[id] != "" && way.inRealm(u) {
			rep.leaveOut(id, u.UID)
			continue
		}
		add(id, raw)
	}
	if len(list) > 0 {
		next["providerUserInfo"] = list
	}

	claims, why := firebaseClaims(u)
	if claims != "" {
		next["customAttributes"] = claims
	}
	return next, why
}

// firebaseClaims is the opposite of what ParseFirebaseExport does.
func firebaseClaims(u *ImportUser) (claims, why string) {
	all := maps.Clone(u.Custom)
	if all == nil {
		all = map[string]any{}
	}
	if len(u.Roles) > 0 {
		if _, ok := all["roles"]; ok {
			return "", "they have roles and a claim of that name"
		}
		all["roles"] = u.Roles
	}
	if len(all) == 0 {
		return "", ""
	}
	for _, k := range firebaseReserved {
		if _, ok := all[k]; ok {
			return "", fmt.Sprintf("Firebase takes no claim %s", k)
		}
	}
	b, err := plainJSON(all)
	if err != nil {
		return "", err.Error()
	}
	if len(b) > maxFirebaseClaims {
		return "", fmt.Sprintf("the roles and claims have %d bytes, and Firebase takes %d", len(b), maxFirebaseClaims)
	}
	return string(b), ""
}

func (way FirebaseWay) inRealm(u *ImportUser) bool {
	return way.Realm != nil && slices.ContainsFunc(u.Providers, way.Realm.Owns)
}

// accounts is how each user signs in, in Firebase's words. A link that Firebase
// has no word for is there with its issuer.
func (way FirebaseWay) accounts(ctx context.Context, users []ImportUser) ([][]ProviderAccount, error) {
	out := make([][]ProviderAccount, len(users))
	byIssuer, byAlias := map[string]string{}, map[string]string{}
	for id, iss := range firebaseProviders {
		byIssuer[iss] = id
	}
	for id, alias := range way.Aliases {
		byAlias[alias] = id
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, u := range users {
		var realm []string
		for _, l := range u.Providers {
			switch {
			case strings.HasPrefix(l.Issuer, FirebaseIssuer("")) || l.Issuer == addressIssuer:
			case l.Issuer == phoneIssuer:
				out[i] = append(out[i], ProviderAccount{ProviderID: phoneIssuer, RawID: l.Subject})
			case byIssuer[l.Issuer] != "":
				out[i] = append(out[i], ProviderAccount{ProviderID: byIssuer[l.Issuer], RawID: l.Subject})
			case way.Realm != nil && way.Realm.Owns(l):
				realm = append(realm, l.Subject)
			default:
				out[i] = append(out[i], ProviderAccount{ProviderID: l.Issuer, RawID: l.Subject})
			}
		}
		if len(realm) == 0 {
			continue
		}
		g.Go(func() error {
			for _, id := range realm {
				ids, err := way.Realm.identities(ctx, id)
				if err != nil {
					return fmt.Errorf("user %s: %w", u.UID, err)
				}
				for _, a := range ids {
					provider := byAlias[a.Provider]
					if provider == "" {
						provider = a.Provider + " in the realm"
					}
					out[i] = append(out[i], ProviderAccount{ProviderID: provider, RawID: a.UserID})
				}
			}
			return nil
		})
	}
	return out, g.Wait()
}

// identities is the accounts at other providers that a user of the realm signs
// in with. Somebody who isn't there any more has none.
func (k *KeycloakAdmin) identities(ctx context.Context, id string) ([]realmIdentity, error) {
	var out []realmIdentity
	status, err := k.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id)+"/federated-identity", nil, &out)
	if status == http.StatusNotFound {
		return nil, nil
	}
	return out, err
}

func keep(m map[string]any, keys []string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil && v != "" {
			out[k] = v
		}
	}
	return out
}

// sameFirebaseUser reports whether an import of next would change nothing.
func sameFirebaseUser(was, next firebaseUser) bool {
	normal := func(u firebaseUser) (map[string]any, error) {
		out := keep(u, firebaseUserKeys)
		for _, k := range []string{"emailVerified", "disabled"} {
			if out[k] != true {
				delete(out, k)
			}
		}
		ps := map[string]any{}
		for id, p := range u.providers() {
			ps[id] = keep(p, firebaseProviderKeys)
		}
		out["providerUserInfo"] = ps
		out["email"] = strings.ToLower(u.str("email"))
		claims, err := exactClaims(json.RawMessage(u.str("customAttributes")))
		out["customAttributes"] = claims
		return out, err
	}
	a, errA := normal(was)
	b, errB := normal(next)
	return errA == nil && errB == nil && sameJSON(a, b)
}

// plainJSON is v with <, > and & as they are.
func plainJSON(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), err
}
