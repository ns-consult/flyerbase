package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/clientaddr"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// LinkMinterRole lets a workload make links (CreateLink) and
// nothing else of what AdminRole does. AdminRole includes it.
const LinkMinterRole = "link-minter"

// EmailLinkConfig switches on sign-in with a link that comes by email.
type EmailLinkConfig struct {
	// ReturnURLs are the pages that a link may lead to, with everything below
	// them: https://app.example.com allows the whole site.
	ReturnURLs []string `json:"returnUrls"`
	// LifetimeMinutes is how long a link is good. Default 60, at most a day.
	LifetimeMinutes int `json:"lifetimeMinutes,omitempty"`
	// SignUp makes a user for an address that nobody has.
	SignUp bool `json:"signUp,omitempty"`
	// PerAddressAnHour and PerCallerAnHour bound the mails that people can ask
	// for, for one address and from one network address. Each replica of the
	// Auth API counts for itself. Default 5 and 30.
	PerAddressAnHour int `json:"perAddressAnHour,omitempty"`
	PerCallerAnHour  int `json:"perCallerAnHour,omitempty"`
	// Mail is how links are sent. Without it only servers get links.
	Mail *MailConfig `json:"mail,omitempty"`
}

func (c *EmailLinkConfig) check() error {
	if len(c.ReturnURLs) == 0 {
		return errors.New("emailLinks: returnUrls is empty")
	}
	for _, r := range c.ReturnURLs {
		u, err := parseReturnURL(r)
		if err != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("emailLinks: return URL %q needs to be https://{host}/{path}, or http on localhost", r)
		}
	}
	if c.LifetimeMinutes < 0 || c.LifetimeMinutes > 24*60 {
		return errors.New("emailLinks: lifetimeMinutes is 1 to 1440")
	}
	if c.PerAddressAnHour < 0 || c.PerCallerAnHour < 0 {
		return errors.New("emailLinks: a limit is below zero")
	}
	if c.Mail != nil {
		if err := c.Mail.check(); err != nil {
			return fmt.Errorf("emailLinks: %w", err)
		}
	}
	return nil
}

func parseReturnURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return nil, errors.New("not https://{host}/{path}")
	}
	u.Host = strings.ToLower(u.Host)
	return u, nil
}

// allows returns raw as a URL if it is one of the return URLs or below one.
func (c *EmailLinkConfig) allows(raw string) (*url.URL, error) {
	bad := fmt.Errorf("%w: returnUrl isn't one that this environment allows", ErrBadRequest)
	u, err := parseReturnURL(raw)
	if err != nil || len(raw) > 2000 {
		return nil, bad
	}
	// A path that a browser would read as another one is none of ours.
	p := cmp.Or(u.Path, "/")
	if clean := path.Clean(p); u.RawPath != "" || p != clean && p != clean+"/" || strings.Contains(p, `\`) {
		return nil, bad
	}
	for _, r := range c.ReturnURLs {
		a, err := parseReturnURL(r)
		if err != nil || a.Scheme != u.Scheme || a.Host != u.Host {
			continue
		}
		under := strings.TrimSuffix(a.Path, "/")
		if p == under || strings.HasPrefix(p, under+"/") {
			return u, nil
		}
	}
	return nil, bad
}

const (
	kindSignIn = "signIn"
	kindReset  = "resetPassword"
	// linkMemory is how long after a link's end its code is still known, to
	// tell a used link and an expired one from a wrong one.
	linkMemory = 24 * time.Hour
	// linkQueue is how many mails can wait, and linkSenders how many are sent
	// at a time.
	linkQueue, linkSenders = 1000, 4
)

// Why a link doesn't work.
var (
	ErrLinkInvalid = errors.New("the link isn't valid")
	ErrLinkExpired = errors.New("the link has expired")
	ErrLinkUsed    = errors.New("the link was used already")
	// errSeveral is an address that more than one account has.
	errSeveral = fmt.Errorf("%w: several accounts have this address", ErrForbidden)
)

// linkRecord is what is kept of a link, on the subject of its code's hash.
type linkRecord struct {
	Kind      string    `json:"kind"`
	Email     string    `json:"email,omitempty"` // goes once the link is used
	ExpiresAt time.Time `json:"expiresAt"`
	Used      bool      `json:"used,omitempty"`

	seq uint64
}

// EmailLinks makes, sends and checks links.
type EmailLinks struct {
	Config    EmailLinkConfig
	Addresses *Addresses
	Mailer    *Mailer
	Replicas  int

	dir        *Directory
	perAddress *AccountLimiter
	perCaller  *AccountLimiter
	queue      chan func(context.Context)
	senders    sync.WaitGroup
	stop       context.CancelFunc
	mu         sync.RWMutex // over closing queue
	closed     bool
	retry      time.Duration
}

// NewEmailLinks makes the stream of links and starts to follow the users'
// addresses and to send mails, until Close.
func NewEmailLinks(ctx context.Context, d *Directory, c EmailLinkConfig, replicas int) (*EmailLinks, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	l := &EmailLinks{
		Config: c, Addresses: NewAddresses(d), Replicas: replicas, dir: d,
		perAddress: newLimiter(cmp.Or(c.PerAddressAnHour, 5), time.Hour, "mails to this address"),
		perCaller:  newLimiter(cmp.Or(c.PerCallerAnHour, 30), time.Hour, "mails asked for from here"),
		queue:      make(chan func(context.Context), linkQueue), retry: 2 * time.Second,
	}
	if c.Mail != nil {
		var err error
		if l.Mailer, err = NewMailer(*c.Mail); err != nil {
			return nil, err
		}
	}
	if _, err := d.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:              l.stream(),
		Subjects:          []string{l.prefix() + ".>"},
		Storage:           jetstream.FileStorage,
		Replicas:          max(replicas, 1),
		MaxMsgsPerSubject: 1,
		MaxAge:            l.lifetime() + linkMemory,
	}); err != nil {
		return nil, fmt.Errorf("stream %s: %w", l.stream(), err)
	}
	run, stop := context.WithCancel(context.WithoutCancel(ctx))
	l.stop = stop
	go l.Addresses.Run(run)
	for range linkSenders {
		l.senders.Go(func() {
			for job := range l.queue {
				job(run)
			}
		})
	}
	return l, nil
}

// Close sends what is waiting, for wait at most.
func (l *EmailLinks) Close(wait time.Duration) {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.queue)
	}
	l.mu.Unlock()
	t := time.AfterFunc(wait, l.stop)
	l.senders.Wait()
	t.Stop()
	l.stop()
}

func (l *EmailLinks) enqueue(job func(context.Context)) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if !l.closed {
		select {
		case l.queue <- job:
			return nil
		default:
		}
	}
	return &TooManyError{RetryAfter: 30 * time.Second, What: "mails waiting"}
}

func (l *EmailLinks) lifetime() time.Duration {
	return time.Duration(cmp.Or(l.Config.LifetimeMinutes, 60)) * time.Minute
}

func (l *EmailLinks) stream() string {
	return subject.EnvStream(l.dir.Project, l.dir.Env, "AUTHLINKS")
}

func (l *EmailLinks) prefix() string {
	return fmt.Sprintf("%s.%s.%s.authlink", subject.Root, l.dir.Project, l.dir.Env)
}

// subject has only a hash of the code, so that nobody can take a link from the stream.
func (l *EmailLinks) subject(code string) string {
	h := sha256.Sum256([]byte(code))
	return l.prefix() + "." + hex.EncodeToString(h[:])
}

// make records a new link and returns it.
func (l *EmailLinks) make(ctx context.Context, kind, email string, to *url.URL, now time.Time) (string, time.Time, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	rec := linkRecord{Kind: kind, Email: email, ExpiresAt: now.Add(l.lifetime()).UTC().Truncate(time.Second)}
	if _, err := l.write(ctx, code, &rec); err != nil {
		return "", time.Time{}, err
	}
	u := *to
	q := u.Query()
	q.Set("mode", kind) // the names that Firebase's links have
	q.Set("oobCode", code)
	u.RawQuery = q.Encode()
	return u.String(), rec.ExpiresAt, nil
}

func (l *EmailLinks) write(ctx context.Context, code string, rec *linkRecord) (uint64, error) {
	b, err := json.Marshal(rec)
	if err != nil {
		return 0, err
	}
	ack, err := l.dir.JS.Publish(ctx, l.subject(code), b, jetstream.WithExpectLastSequencePerSubject(rec.seq))
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

// read finds a link that is still good.
func (l *EmailLinks) read(ctx context.Context, kind, code string, now time.Time) (*linkRecord, error) {
	st, err := l.dir.JS.Stream(ctx, l.stream())
	if err != nil {
		return nil, err
	}
	m, err := st.GetLastMsgForSubject(ctx, l.subject(code))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, ErrLinkInvalid
	}
	if err != nil {
		return nil, err
	}
	rec := &linkRecord{seq: m.Sequence}
	if err := json.Unmarshal(m.Data, rec); err != nil {
		return nil, err
	}
	switch {
	case rec.Kind != kind:
		return nil, ErrLinkInvalid
	case rec.Used:
		return nil, ErrLinkUsed
	case !now.Before(rec.ExpiresAt):
		return nil, ErrLinkExpired
	}
	return rec, nil
}

// use marks the link that rec was read from as used. Of two that come at
// once, one gets ErrLinkUsed. giveBack makes it good again.
func (l *EmailLinks) use(ctx context.Context, code string, rec *linkRecord) (giveBack func(context.Context) error, err error) {
	seq, err := l.write(ctx, code, &linkRecord{Kind: rec.Kind, ExpiresAt: rec.ExpiresAt, Used: true, seq: rec.seq})
	if isWrongSeq(err) {
		return nil, ErrLinkUsed
	}
	return func(ctx context.Context) error {
		again := *rec
		again.seq = seq
		_, err := l.write(ctx, code, &again)
		return err
	}, err
}

// owner is whose account an address opens: that of the one user who is known
// to own it, or else of the one user who gave it. It is nil for nobody.
func (l *EmailLinks) owner(ctx context.Context, email string) (*User, error) {
	users, err := l.Addresses.Users(ctx, email)
	if err != nil {
		return nil, err
	}
	if sure := slices.DeleteFunc(slices.Clone(users), func(u *User) bool { return !u.EmailVerified }); len(sure) > 0 {
		users = sure
	}
	switch len(users) {
	case 0:
		return nil, nil
	case 1:
		return users[0], nil
	}
	return nil, errSeveral
}

var errNoLinks = fmt.Errorf("%w: email links are off", ErrNotOffered)

// oneAddress is email if it is one plain address.
func oneAddress(email string) (string, error) {
	email = strings.TrimSpace(email)
	a, err := mail.ParseAddress(email)
	if err != nil || a.Name != "" || a.Address != email || len(email) > 320 {
		return "", fmt.Errorf("%w: email isn't an address", ErrBadRequest)
	}
	return email, nil
}

// linkFor finds whom a link of this kind to an address is for. It is nil for
// somebody new, who may sign up. The error says why there can't be a link.
func (s *Service) linkFor(ctx context.Context, kind, email string) (*User, error) {
	u, err := s.EmailLinks.owner(ctx, email)
	switch {
	case err != nil:
		return nil, err
	case u == nil && (kind != kindSignIn || !s.EmailLinks.Config.SignUp):
		return nil, ErrNotFound
	case u != nil && u.Disabled:
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	case kind == kindReset:
		_, err = s.Passwords.account(u)
	}
	return u, err
}

// offersLinks returns an error if there are no links of this kind here.
func (s *Service) offersLinks(kind string) error {
	switch {
	case s.EmailLinks == nil:
		return errNoLinks
	case kind == kindReset && s.Passwords == nil:
		return errNoPasswords
	}
	return nil
}

// SendLink sends a link to an address. from says who asks, and is empty
// if that can't be told. It answers before it looks for a user, so that its
// answer doesn't say whether there is one.
func (s *Service) SendLink(_ context.Context, kind, from, email, returnURL string) error {
	if err := s.offersLinks(kind); err != nil {
		return err
	}
	l := s.EmailLinks
	if l.Mailer == nil {
		return errNoLinks
	}
	email, err := oneAddress(email)
	if err != nil {
		return err
	}
	to, err := l.Config.allows(returnURL)
	if err != nil {
		return err
	}
	if from != "" {
		if err := l.perCaller.take(from); err != nil {
			return err
		}
	}
	if err := l.perAddress.take(strings.ToLower(email)); err != nil {
		return err
	}
	return l.enqueue(func(ctx context.Context) {
		if err := s.mailLink(ctx, kind, email, to); err != nil {
			slog.Error("auth: send a link", "kind", kind, "err", err)
		}
	})
}

func (s *Service) mailLink(ctx context.Context, kind, email string, to *url.URL) error {
	l := s.EmailLinks
	_, err := s.linkFor(ctx, kind, email)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) || errors.Is(err, errNoAccount) {
		slog.Info("auth: somebody asked for a link that can't be sent", "kind", kind, "why", err)
		return nil
	}
	if err != nil {
		return err
	}
	link, exp, err := l.make(ctx, kind, email, to, s.Issuer.now())
	if err != nil {
		return err
	}
	m := LinkMail{Kind: kind, Email: email, Link: link, ExpiresAt: exp}
	for try := 1; ; try++ {
		if err = l.Mailer.Send(ctx, m); err == nil || try == 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(try) * l.retry):
		}
	}
}

// CreateLink gives a workload a link to deliver itself, like Firebase's
// generateSignInWithEmailLink and generatePasswordResetLink.
func (s *Service) CreateLink(ctx context.Context, kind string, caller *Claims, email, returnURL string) (string, time.Time, error) {
	if caller.Kind != KindWorkload || caller.OnBehalfOf != "" ||
		!slices.Contains(caller.Roles, LinkMinterRole) && !slices.Contains(caller.Roles, AdminRole) {
		return "", time.Time{}, fmt.Errorf("%w: making links needs a workload with the %s role", ErrForbidden, LinkMinterRole)
	}
	if err := s.offersLinks(kind); err != nil {
		return "", time.Time{}, err
	}
	l := s.EmailLinks
	email, err := oneAddress(email)
	if err != nil {
		return "", time.Time{}, err
	}
	to, err := l.Config.allows(returnURL)
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := s.linkFor(ctx, kind, email); err != nil {
		return "", time.Time{}, err
	}
	link, exp, err := l.make(ctx, kind, email, to, s.Issuer.now())
	if err == nil {
		slog.Info("auth: a server made a link", "kind", kind, "by", caller.Subject, "expires", exp)
	}
	return link, exp, err
}

// SignInWithEmailLink signs in whoever opened a link. They have to say the
// address too, as in Firebase: otherwise somebody could send a link of their
// own, and whoever opens it would work in that person's account.
func (s *Service) SignInWithEmailLink(ctx context.Context, email, code string) (*Token, error) {
	l := s.EmailLinks
	if l == nil {
		return nil, errNoLinks
	}
	email, err := oneAddress(email)
	if err != nil {
		return nil, err
	}
	if code == "" || len(code) > 200 {
		return nil, ErrBadRequest
	}
	rec, err := l.read(ctx, kindSignIn, code, s.Issuer.now())
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(rec.Email, email) {
		return nil, ErrLinkInvalid
	}
	u, err := s.linkFor(ctx, kindSignIn, rec.Email)
	if err != nil {
		return nil, nobodyHere(err)
	}
	if _, err := l.use(ctx, code, rec); err != nil {
		return nil, err
	}
	link := addressLink(rec.Email)
	if u == nil {
		if u, err = s.signUpByAddress(ctx, rec.Email, link); err != nil {
			return nil, err
		}
	}
	if !u.EmailVerified {
		if err := s.takeOver(ctx, u); err != nil {
			return nil, err
		}
	}
	proof := &UpstreamClaims{Email: rec.Email, EmailVerified: true}
	if u, err = s.Dir.Learn(ctx, u, proof, s.origin(event.AuthUser, u.UID)); err != nil {
		return nil, err
	}
	return s.signedIn(ctx, u, &link, proof)
}

// nobodyHere is err for somebody who opened a link, for whom ErrNotFound
// would look like a bad token.
func nobodyHere(err error) error {
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("%w: nobody has this address here", ErrForbidden)
	}
	return err
}

// ResetPassword gives whoever opened a link for that a new password, and
// returns their address. They are signed out everywhere, and not signed in,
// as in Firebase. A password that the rules refuse leaves the link good.
func (s *Service) ResetPassword(ctx context.Context, code, password string) (string, error) {
	if err := s.offersLinks(kindReset); err != nil {
		return "", err
	}
	if code == "" || len(code) > 200 {
		return "", ErrBadRequest
	}
	if err := checkPassword(password); err != nil {
		return "", err
	}
	l := s.EmailLinks
	rec, err := l.read(ctx, kindReset, code, s.Issuer.now())
	if err != nil {
		return "", err
	}
	u, err := s.linkFor(ctx, kindReset, rec.Email)
	if err != nil {
		return "", nobodyHere(err)
	}
	id, err := s.Passwords.account(u)
	if err != nil {
		return "", err
	}
	giveBack, err := l.use(ctx, code, rec)
	if err != nil {
		return "", err
	}
	if !u.EmailVerified {
		if err := s.takeOver(ctx, u); err != nil {
			return "", err
		}
	}
	by := s.origin(event.AuthUser, u.UID)
	if err := s.setPassword(ctx, by, u.UID, id, password); err != nil {
		if errors.Is(err, ErrPasswordRefused) {
			if berr := giveBack(ctx); berr != nil {
				slog.Warn("auth: a link whose new password was refused stays used", "err", berr)
			}
		}
		return "", err
	}
	_, err = s.Dir.Learn(ctx, u, &UpstreamClaims{Email: rec.Email, EmailVerified: true}, by)
	return rec.Email, err
}

// addressLink stands for an address in place of an identity provider's
// account. It has a hash, since link subjects outlast a change of address.
func addressLink(email string) ProviderLink {
	h := sha256.Sum256([]byte(strings.ToLower(email)))
	return ProviderLink{Issuer: "email", Subject: hex.EncodeToString(h[:])}
}

// signUpByAddress makes a user. Two links for one address that are opened at
// once make one: the address's link is claimed first.
func (s *Service) signUpByAddress(ctx context.Context, email string, link ProviderLink) (*User, error) {
	u := &User{UID: event.NewID(), Providers: []ProviderLink{link}, Email: email, EmailVerified: true, CreatedAt: time.Now().UTC()}
	res, err := s.Hooks.Call(ctx, HookRequest{Hook: BeforeUserCreated, Project: s.Project, Env: s.Env, User: u, Provider: &link})
	if err != nil {
		return nil, err
	}
	if res != nil {
		u.Roles, u.Custom = res.Roles, res.Claims
	}
	err = s.Dir.Create(ctx, u, s.origin(event.AuthUser, u.UID))
	if errors.Is(err, ErrAlreadyInUse) {
		w, werr := s.Dir.ByProvider(ctx, link)
		if werr == nil && !strings.EqualFold(w.Email, email) {
			werr = ErrAlreadyInUse
		}
		return w, werr
	}
	return u, err
}

// takeOver gives an account to the owner of its address, who has just proved
// to be that, when so far it was only claimed. Whoever made the account may
// be somebody else, so every way in that they had ends, as in Firebase.
func (s *Service) takeOver(ctx context.Context, u *User) error {
	by := s.origin(event.AuthUser, u.UID)
	for _, p := range u.Providers {
		if s.Passwords != nil && s.Passwords.kc.Owns(p) {
			// The account in the realm is needed for a new password.
			if err := s.Passwords.kc.strip(ctx, p.Subject); err != nil {
				return err
			}
			continue
		}
		if err := s.Dir.Unlink(ctx, u.UID, p, by); err != nil {
			return err
		}
	}
	_, err := s.Dir.SignOut(ctx, u.UID, s.Issuer.now, by)
	return err
}

// strip removes every way to sign in to a realm's account and ends its sessions.
func (k *KeycloakAdmin) strip(ctx context.Context, id string) error {
	at := "/users/" + url.PathEscape(id)
	u, err := k.user(ctx, id)
	if err != nil || u == nil {
		return err
	}
	if u.attribute(hashAttribute) != "" {
		if err := k.dropAttribute(ctx, u, hashAttribute); err != nil {
			return err
		}
	}
	var creds []struct {
		ID string `json:"id"`
	}
	if _, err := k.admin(ctx, http.MethodGet, at+"/credentials", nil, &creds); err != nil {
		return err
	}
	for _, c := range creds {
		if _, err := k.admin(ctx, http.MethodDelete, at+"/credentials/"+url.PathEscape(c.ID), nil, nil); err != nil {
			return err
		}
	}
	var brokers []struct {
		Name string `json:"identityProvider"`
	}
	if _, err := k.admin(ctx, http.MethodGet, at+"/federated-identity", nil, &brokers); err != nil {
		return err
	}
	for _, b := range brokers {
		if _, err := k.admin(ctx, http.MethodDelete, at+"/federated-identity/"+url.PathEscape(b.Name), nil, nil); err != nil {
			return err
		}
	}
	return k.logout(ctx, id)
}

// sendLink: {email, returnUrl}, from anybody.
func (s *Service) sendLink(kind string, w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email     string `json:"email"`
		ReturnURL string `json:"returnUrl"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	from := ""
	if a, ok := clientaddr.Of(r); ok {
		from = a.String()
	}
	if err := s.SendLink(r.Context(), kind, from, body.Email, body.ReturnURL); err != nil {
		s.write(w, nil, err)
		return
	}
	reply(w, http.StatusAccepted, struct{}{})
}

// createLink: {email, returnUrl}, from a workload.
func (s *Service) createLink(kind string, w http.ResponseWriter, r *http.Request) {
	caller, err := s.bearer(r)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		Email     string `json:"email"`
		ReturnURL string `json:"returnUrl"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	switch link, exp, err := s.CreateLink(r.Context(), kind, caller, body.Email, body.ReturnURL); {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
	case err != nil:
		s.write(w, nil, err)
	default:
		w.Header().Set("Cache-Control", "no-store")
		reply(w, http.StatusOK, map[string]any{"link": link, "expiresAt": exp})
	}
}

// signInWithEmailLink: {email, code}.
func (s *Service) signInWithEmailLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.SignInWithEmailLink(r.Context(), body.Email, body.Code)
	s.write(w, t, err)
}

// resetPassword: {code, newPassword}.
func (s *Service) resetPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
		New  string `json:"newPassword"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	email, err := s.ResetPassword(r.Context(), body.Code, body.New)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	reply(w, http.StatusOK, map[string]string{"email": email})
}
