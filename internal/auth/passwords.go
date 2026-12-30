package auth

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/event"
)

// PasswordConfig switches on sign-in with an email address and a password.
// The passwords are in a Keycloak realm, which hashes them, counts wrong ones
// and locks accounts. The Auth API only passes them on.
type PasswordConfig struct {
	// Issuer is the realm, https://{host}/realms/{realm}. It has to be an
	// upstream for users with ClientID as its audience.
	Issuer string `json:"issuer"`
	// ClientID is a confidential client of the realm with direct access
	// grants, and a service account that has realm-management's manage-users.
	ClientID         string `json:"clientId"`
	ClientSecretFile string `json:"clientSecretFile"`
	// AttemptsPerMinute is how many tries an address has in a minute, for each
	// replica of the Auth API and besides what the realm allows. Default 10.
	AttemptsPerMinute int `json:"attemptsPerMinute,omitempty"`
	// FirebaseHash, if set, lets users in whose Firebase hash an import
	// carried over into the realm.
	FirebaseHash *FirebaseHash `json:"firebaseHash,omitempty"`
}

func (p *PasswordConfig) check(ups []Upstream) error {
	if err := (Realm{Issuer: p.Issuer}).Check(); err != nil {
		return fmt.Errorf("passwords: %w", err)
	}
	if p.ClientID == "" || p.ClientSecretFile == "" {
		return errors.New("passwords: clientId and clientSecretFile are required")
	}
	for _, u := range ups {
		if u.Issuer == p.Issuer && u.Audience == p.ClientID && u.Kind == KindUser {
			if u.PreserveSubject {
				return errors.New("passwords: the realm's upstream can't have preserveSubject")
			}
			return nil
		}
	}
	return fmt.Errorf("passwords: no upstream of kind %q has the issuer %s and the audience %s", KindUser, p.Issuer, p.ClientID)
}

// Passwords signs people in with an address and a password.
type Passwords struct {
	kc    *KeycloakAdmin
	hash  *FirebaseHash
	tries *AccountLimiter
	// hashing bounds how many hashes are worked out at a time: each takes 16
	// MiB of memory.
	hashing chan struct{}
	// Floor is how long a refusal takes at least, so that its time doesn't
	// say whether the address has a user.
	Floor time.Duration
}

// NewPasswords reads the secrets that c names.
func NewPasswords(c *PasswordConfig) (*Passwords, error) {
	secret, err := os.ReadFile(c.ClientSecretFile)
	if err != nil {
		return nil, fmt.Errorf("passwords: %w", err)
	}
	p := &Passwords{
		kc:    &KeycloakAdmin{Issuer: c.Issuer, ClientID: c.ClientID, ClientSecret: strings.TrimSpace(string(secret))},
		tries: NewAccountLimiter(cmp.Or(c.AttemptsPerMinute, 10)), hashing: make(chan struct{}, 4), Floor: 500 * time.Millisecond,
	}
	if c.FirebaseHash != nil {
		h := *c.FirebaseHash
		if err := h.load(); err != nil {
			return nil, fmt.Errorf("passwords: %w", err)
		}
		p.hash = &h
	}
	return p, nil
}

var (
	// errWrongPassword is the one answer to a wrong password, an address that
	// nobody has, a user without a password and one who is blocked or locked.
	errWrongPassword = fmt.Errorf("%w: wrong email address or password", ErrInvalidToken)
	// ErrPasswordRefused is a new password that the realm's rules don't allow.
	ErrPasswordRefused = errors.New("the password doesn't meet the rules")
	errNoPasswords     = fmt.Errorf("%w: sign-in with a password is off", ErrNotOffered)
	// ErrNotOffered is a way to sign in that this environment doesn't have.
	ErrNotOffered = errors.New("not offered")
)

// SignInWithPassword signs in the user who has this address and password in
// the realm, like any sign-in through it: hooks run, and somebody the realm
// knows and Flyerbase doesn't is a new user.
func (s *Service) SignInWithPassword(ctx context.Context, email, password string) (*Token, error) {
	if s.Passwords == nil {
		return nil, errNoPasswords
	}
	email = strings.TrimSpace(email)
	if email == "" || password == "" || len(email) > 320 || len(password) > maxPassword {
		return nil, ErrBadRequest
	}
	idToken, err := s.Passwords.signIn(ctx, email, password)
	if err != nil {
		return nil, err
	}
	return s.signIn(ctx, idToken, providerPassword)
}

// ChangePassword gives the caller a new password if they know the current one.
// Every other sign-in of theirs ends, and they get new tokens.
func (s *Service) ChangePassword(ctx context.Context, caller *Claims, current, password string) (*Token, error) {
	if s.Passwords == nil {
		return nil, errNoPasswords
	}
	if caller.Kind != KindUser || caller.Subject == "" || caller.OnBehalfOf != "" || caller.Actor != nil {
		return nil, fmt.Errorf("%w: only users can change their password", ErrForbidden)
	}
	if err := caller.errByServer(); err != nil {
		return nil, err
	}
	if current == "" || len(current) > maxPassword {
		return nil, ErrBadRequest
	}
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	u, err := s.Dir.Get(ctx, caller.Subject)
	if err != nil {
		return nil, err
	}
	if u.Disabled {
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	if revoked(u, claimAuthTime(caller)) {
		return nil, ErrInvalidToken
	}
	id, err := s.Passwords.account(u)
	if err != nil {
		return nil, err
	}
	ku, err := s.Passwords.kc.user(ctx, id)
	if err != nil {
		return nil, err
	}
	if ku == nil {
		return nil, errNoAccount
	}
	if _, err := s.Passwords.signIn(ctx, ku.name(), current); err != nil {
		return nil, err
	}
	if err := s.setPassword(ctx, s.origin(caller.AuthType(), caller.Subject), u.UID, id, password); err != nil {
		return nil, err
	}
	if u, err = s.Dir.Get(ctx, u.UID); err != nil {
		return nil, err
	}
	return s.userToken(u, s.Issuer.now(), SignIn{Provider: providerPassword})
}

// SetUserPassword gives a user a new password, like Firebase's
// updateUser({password}). Only an admin workload may. The user is signed out
// everywhere.
func (s *Service) SetUserPassword(ctx context.Context, caller *Claims, uid, password string) error {
	if !isAdmin(caller) {
		return fmt.Errorf("%w: setting a password needs a workload with the %s role", ErrForbidden, AdminRole)
	}
	if s.Passwords == nil {
		return errNoPasswords
	}
	if err := checkPassword(password); err != nil {
		return err
	}
	u, err := s.Dir.Get(ctx, uid)
	if err != nil {
		return err
	}
	id, err := s.Passwords.account(u)
	if err != nil {
		return err
	}
	return s.setPassword(ctx, s.origin(caller.AuthType(), caller.Subject), u.UID, id, password)
}

// setPassword stores the password and ends the sign-ins from before it, here
// and in the realm.
func (s *Service) setPassword(ctx context.Context, by event.Origin, uid, id, password string) error {
	if err := s.Passwords.kc.setPassword(ctx, id, password); err != nil {
		return err
	}
	s.Passwords.forgetHash(ctx, id)
	if _, err := s.Dir.SignOut(ctx, uid, s.Issuer.now, by); err != nil {
		return fmt.Errorf("the password is changed, but earlier sign-ins aren't ended: %w", err)
	}
	if err := s.Passwords.kc.logout(ctx, id); err != nil {
		slog.WarnContext(ctx, "auth: end the realm's sessions after a new password", "uid", uid, "err", err)
	}
	return nil
}

// maxPassword is how long a password can be, in bytes, as in Firebase.
const maxPassword = 4096

func checkPassword(p string) error {
	if utf8.RuneCountInString(p) < 6 || len(p) > maxPassword || !utf8.ValidString(p) {
		return fmt.Errorf("%w: at least 6 characters, at most %d bytes", ErrPasswordRefused, maxPassword)
	}
	return nil
}

var errNoAccount = fmt.Errorf("%w: the user has no account in the realm that keeps passwords", ErrBadRequest)

// account is the user's id in the realm.
func (p *Passwords) account(u *User) (string, error) {
	for _, l := range u.Providers {
		if p.kc.Owns(l) {
			return l.Subject, nil
		}
	}
	return "", errNoAccount
}

// signIn trades an address and a password for the realm's ID token.
func (p *Passwords) signIn(ctx context.Context, email, password string) (string, error) {
	if err := p.tries.take(strings.ToLower(email)); err != nil {
		return "", err
	}
	start := time.Now()
	idToken, err := p.grant(ctx, email, password)
	if errors.Is(err, errWrongPassword) && p.hash != nil {
		var ok bool
		if ok, err = p.moveFirebasePassword(ctx, email, password); err == nil {
			err = errWrongPassword
			if ok {
				idToken, err = p.grant(ctx, email, password)
			}
		}
	}
	if errors.Is(err, errWrongPassword) {
		select {
		case <-time.After(p.Floor - time.Since(start)):
		case <-ctx.Done():
		}
	}
	return idToken, err
}

// grant asks the realm for an ID token (OAuth's password grant).
func (p *Passwords) grant(ctx context.Context, email, password string) (string, error) {
	status, body, err := p.kc.form(ctx, "/protocol/openid-connect/token", url.Values{
		"grant_type": {"password"}, "scope": {"openid"}, "username": {email}, "password": {password},
	})
	if err != nil {
		return "", err
	}
	var out struct {
		IDToken      string `json:"id_token"`
		RefreshToken string `json:"refresh_token"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &out)
	switch {
	case status == http.StatusOK && out.IDToken != "":
		// Flyerbase has its own sessions. The realm's would only pile up.
		if out.RefreshToken != "" {
			if _, _, err := p.kc.form(ctx, "/protocol/openid-connect/logout", url.Values{"refresh_token": {out.RefreshToken}}); err != nil {
				slog.WarnContext(ctx, "auth: end the realm's session after a sign-in", "err", err)
			}
		}
		return out.IDToken, nil
	case out.Error == "invalid_grant" && strings.Contains(out.Description, "not fully set up"):
		// Keycloak says so only once the password is right.
		return "", fmt.Errorf("%w: the account has something to do on the realm's own sign-in page first", ErrForbidden)
	case out.Error == "invalid_grant":
		return "", errWrongPassword
	}
	return "", fmt.Errorf("keycloak: password grant: %d %s", status, out.Error)
}

// moveFirebasePassword checks the password of somebody who has none in the
// realm yet against the hash that came with them from Firebase. If it is
// right, the realm stores it with its own algorithm and the old hash goes.
func (p *Passwords) moveFirebasePassword(ctx context.Context, email, password string) (bool, error) {
	u, err := p.kc.userByLogin(ctx, email)
	if err != nil || u == nil || !u.enabled() {
		return false, err
	}
	stored := u.attribute(hashAttribute)
	if stored == "" {
		return false, nil
	}
	// Whoever has a password there set it after the import.
	if has, err := p.kc.hasPassword(ctx, u.id()); err != nil || has {
		return false, err
	}
	// The realm counted this try, and refuses a right password too while the
	// account is locked.
	if locked, err := p.kc.locked(ctx, u.id()); err != nil || locked {
		return false, err
	}
	h, err := parsePasswordHash(stored)
	if err != nil {
		slog.ErrorContext(ctx, "auth: a Firebase hash in the realm can't be read", "user", u.id(), "err", err)
		return false, nil
	}
	select {
	case p.hashing <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	ok, err := p.hash.matches(password, h)
	<-p.hashing
	if err != nil || !ok {
		return false, err
	}
	if err := p.kc.setPassword(ctx, u.id(), password); err != nil {
		return false, err
	}
	p.forgetHash(ctx, u.id())
	// The first try of a right password isn't a wrong one.
	if err := p.kc.unlock(ctx, u.id()); err != nil {
		slog.WarnContext(ctx, "auth: take back a counted sign-in", "user", u.id(), "err", err)
	}
	return true, nil
}

// forgetHash removes what is left of a user's Firebase password. It counts for
// nothing any more once they have one in the realm, so a failure is no error.
func (p *Passwords) forgetHash(ctx context.Context, id string) {
	u, err := p.kc.user(ctx, id)
	if err == nil && u.attribute(hashAttribute) != "" {
		err = p.kc.dropAttribute(ctx, u, hashAttribute)
	}
	if err != nil {
		slog.WarnContext(ctx, "auth: remove a Firebase hash from the realm", "user", id, "err", err)
	}
}

// kcUser is Keycloak's UserRepresentation as it came, since an update has to
// send all of it.
type kcUser map[string]any

func (u kcUser) str(k string) string { s, _ := u[k].(string); return s }
func (u kcUser) id() string          { return u.str("id") }
func (u kcUser) enabled() bool       { on, _ := u["enabled"].(bool); return on }

// name is what the user signs in with: always unique, unlike an address.
func (u kcUser) name() string { return u.str("username") }

func (u kcUser) attribute(name string) string {
	attrs, _ := u["attributes"].(map[string]any)
	if vals, _ := attrs[name].([]any); len(vals) == 1 {
		s, _ := vals[0].(string)
		return s
	}
	return ""
}

func (k *KeycloakAdmin) user(ctx context.Context, id string) (kcUser, error) {
	var u kcUser
	status, err := k.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id), nil, &u)
	if status == http.StatusNotFound {
		return nil, nil
	}
	return u, err
}

// userByLogin finds whom the realm takes for login: by username first, then by
// address. It is nil if there is nobody, or more than one.
func (k *KeycloakAdmin) userByLogin(ctx context.Context, login string) (kcUser, error) {
	for _, by := range []string{"username", "email"} {
		var us []kcUser
		q := url.Values{by: {login}, "exact": {"true"}, "briefRepresentation": {"false"}, "max": {"2"}}
		if _, err := k.admin(ctx, http.MethodGet, "/users?"+q.Encode(), nil, &us); err != nil {
			return nil, err
		}
		if len(us) == 1 && strings.EqualFold(us[0].str(by), login) {
			return us[0], nil
		}
	}
	return nil, nil
}

func (k *KeycloakAdmin) hasPassword(ctx context.Context, id string) (bool, error) {
	var creds []struct {
		Type string `json:"type"`
	}
	if _, err := k.admin(ctx, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil, &creds); err != nil {
		return false, err
	}
	for _, c := range creds {
		if c.Type == "password" {
			return true, nil
		}
	}
	return false, nil
}

func (k *KeycloakAdmin) locked(ctx context.Context, id string) (bool, error) {
	var st struct {
		Disabled bool `json:"disabled"`
	}
	_, err := k.admin(ctx, http.MethodGet, "/attack-detection/brute-force/users/"+url.PathEscape(id), nil, &st)
	return st.Disabled, err
}

func (k *KeycloakAdmin) unlock(ctx context.Context, id string) error {
	_, err := k.admin(ctx, http.MethodDelete, "/attack-detection/brute-force/users/"+url.PathEscape(id), nil, nil)
	return err
}

func (k *KeycloakAdmin) logout(ctx context.Context, id string) error {
	_, err := k.admin(ctx, http.MethodPost, "/users/"+url.PathEscape(id)+"/logout", nil, nil)
	return err
}

func (k *KeycloakAdmin) setPassword(ctx context.Context, id, password string) error {
	status, err := k.admin(ctx, http.MethodPut, "/users/"+url.PathEscape(id)+"/reset-password",
		map[string]any{"type": "password", "value": password, "temporary": false}, nil)
	switch status {
	case http.StatusBadRequest: // the realm's password policy
		return fmt.Errorf("%w of the identity provider", ErrPasswordRefused)
	case http.StatusNotFound:
		return errNoAccount
	}
	return err
}

func (k *KeycloakAdmin) dropAttribute(ctx context.Context, u kcUser, name string) error {
	attrs, _ := u["attributes"].(map[string]any)
	delete(attrs, name)
	_, err := k.admin(ctx, http.MethodPut, "/users/"+url.PathEscape(u.id()), u, nil)
	return err
}

// admin calls the realm's admin API. An answer other than 2xx is an error.
func (k *KeycloakAdmin) admin(ctx context.Context, method, path string, body, out any) (int, error) {
	base, realm, ok := strings.Cut(strings.TrimSuffix(k.Issuer, "/"), "/realms/")
	if !ok {
		return 0, fmt.Errorf("keycloak: issuer %q is not https://{host}/realms/{realm}", k.Issuer)
	}
	tok, err := k.token(ctx)
	if err != nil {
		return 0, err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/admin/realms/"+url.PathEscape(realm)+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	what, _, _ := strings.Cut(path, "?") // the query has the address in it
	resp, err := k.client().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, fmt.Errorf("keycloak: %s %s: %w", method, what, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, fmt.Errorf("keycloak: %s %s: %s", method, what, refusedAs(resp))
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// form posts to one of the realm's OpenID Connect endpoints as the client.
func (k *KeycloakAdmin) form(ctx context.Context, path string, f url.Values) (int, []byte, error) {
	f.Set("client_id", k.ClientID)
	f.Set("client_secret", k.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(k.Issuer, "/")+path, strings.NewReader(f.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := k.client().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("keycloak: %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// signInWithPassword: {email, password}.
func (s *Service) signInWithPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.SignInWithPassword(r.Context(), body.Email, body.Password)
	s.write(w, t, err)
}

// changePassword: {currentPassword, newPassword}, with the user's own token.
func (s *Service) changePassword(w http.ResponseWriter, r *http.Request) {
	caller, err := s.bearer(r)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		Current string `json:"currentPassword"`
		New     string `json:"newPassword"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.ChangePassword(r.Context(), caller, body.Current, body.New)
	s.write(w, t, err)
}

// setPasswordOf: {uid, password}, from an admin workload.
func (s *Service) setPasswordOf(w http.ResponseWriter, r *http.Request) {
	caller, err := s.bearer(r)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		UID      string `json:"uid"`
		Password string `json:"password"`
	}
	if !readBody(w, r, &body) || body.UID == "" {
		s.write(w, nil, ErrBadRequest)
		return
	}
	switch err := s.SetUserPassword(r.Context(), caller, body.UID, body.Password); {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
	case err != nil:
		s.write(w, nil, err)
	default:
		reply(w, http.StatusOK, map[string]string{"uid": body.UID})
	}
}

func (s *Service) bearer(r *http.Request) (*Claims, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil, ErrInvalidToken
	}
	return s.Issuer.Verify(tok)
}

func readBody(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(into) == nil
}
