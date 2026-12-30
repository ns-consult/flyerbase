package auth

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/clientaddr"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// PhoneConfig switches on sign-in with a code that comes by text message.
type PhoneConfig struct {
	// Countries are the beginnings of the numbers that get a message, such as
	// "+1" and "+49". Whoever has a number of an expensive network can earn
	// with each message to it, so there is no default for all.
	Countries []string `json:"countries"`
	// Hook is a URL that sends the message; it gets a PhoneMessage. Log writes
	// the code to the log instead, for a stack on one's own computer.
	Hook string `json:"hook,omitempty"`
	Log  bool   `json:"log,omitempty"`
	// Text is what the message says, with {code} for the code.
	Text string `json:"text,omitempty"`
	// SignUp makes a user for a number that nobody has.
	SignUp bool `json:"signUp,omitempty"`
	// LifetimeMinutes is how long a code is good. Default 5, at most 15.
	LifetimeMinutes int `json:"lifetimeMinutes,omitempty"`
	// PerNumberAnHour and PerCallerAnHour bound the codes that people can ask
	// for, for one number and from one network address. Each replica of the
	// Auth API counts for itself. Default 5 and 20.
	PerNumberAnHour int `json:"perNumberAnHour,omitempty"`
	PerCallerAnHour int `json:"perCallerAnHour,omitempty"`
	// PerDay bounds the messages sent in a day (UTC), of all replicas
	// together. Default 1000.
	PerDay int `json:"perDay,omitempty"`
}

// PhoneMessage is the body that the hook gets. The code lets in whoever has
// it, so the hook must send it to Phone and nowhere else.
type PhoneMessage struct {
	Phone     string    `json:"phone"`
	Code      string    `json:"code"`
	Text      string    `json:"text"`
	ExpiresAt time.Time `json:"expiresAt"`
}

const (
	defaultPhoneText = "{code} is your sign-in code. Don't give it to anybody."
	// phoneTries is how many wrong codes end a session.
	phoneTries = 5
	// phoneMemory is how long after its end a code is still known, to tell
	// an expired one from a wrong one.
	phoneMemory = 10 * time.Minute
	phoneIssuer = "phone"
)

var (
	phonePattern   = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`) // E.164
	countryPattern = regexp.MustCompile(`^\+[1-9][0-9]{0,6}$`)
)

func (c *PhoneConfig) check() error {
	if len(c.Countries) == 0 {
		return errors.New("phones: countries is empty")
	}
	for _, p := range c.Countries {
		if !countryPattern.MatchString(p) {
			return fmt.Errorf(`phones: country %q isn't the beginning of numbers, such as "+49"`, p)
		}
	}
	if (c.Hook == "") != c.Log {
		return errors.New("phones: set either hook or log")
	}
	if c.Hook != "" {
		if u, err := url.Parse(c.Hook); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("phones: hook %q is not an http(s) URL", c.Hook)
		}
	}
	if c.Text != "" && !strings.Contains(c.Text, "{code}") {
		return errors.New("phones: text has no {code}")
	}
	if c.LifetimeMinutes < 0 || c.LifetimeMinutes > 15 {
		return errors.New("phones: lifetimeMinutes is 1 to 15")
	}
	if c.PerNumberAnHour < 0 || c.PerCallerAnHour < 0 || c.PerDay < 0 {
		return errors.New("phones: a limit is below zero")
	}
	return nil
}

// Why a code doesn't work.
var (
	ErrCodeInvalid = errors.New("the code isn't right, or had too many wrong tries")
	ErrCodeExpired = errors.New("the code has expired")
	errNoPhones    = fmt.Errorf("%w: phone sign-in is off", ErrNotOffered)
)

// phoneRecord is what is kept of a session, on the subject of its hash.
type phoneRecord struct {
	Phone     string    `json:"phone"`
	Code      string    `json:"code"` // a hash of it with the session
	ExpiresAt time.Time `json:"expiresAt"`
	Wrong     int       `json:"wrong,omitempty"`

	seq uint64
}

// Phones makes, sends and checks codes.
type Phones struct {
	Config PhoneConfig

	*sendQueue
	dir       *Directory
	client    *http.Client
	perNumber *AccountLimiter
	perCaller *AccountLimiter
}

// NewPhones makes the stream of codes and starts to send messages, until Close.
func NewPhones(ctx context.Context, d *Directory, c PhoneConfig, replicas int) (*Phones, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	p := &Phones{
		Config: c, dir: d, client: &http.Client{Timeout: mailTimeout},
		perNumber: newLimiter(cmp.Or(c.PerNumberAnHour, 5), time.Hour, "codes for this number"),
		perCaller: newLimiter(cmp.Or(c.PerCallerAnHour, 20), time.Hour, "codes asked for from here"),
	}
	if _, err := d.JS.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:              p.stream(),
		Subjects:          []string{p.prefix() + ".>"},
		Storage:           jetstream.FileStorage,
		Replicas:          max(replicas, 1),
		MaxMsgsPerSubject: 1,
		AllowMsgTTL:       true,
		MaxAge:            48 * time.Hour, // of the days' counts
	}); err != nil {
		return nil, fmt.Errorf("stream %s: %w", p.stream(), err)
	}
	p.sendQueue = newSendQueue(ctx, "text messages")
	return p, nil
}

func (p *Phones) lifetime() time.Duration {
	return time.Duration(cmp.Or(p.Config.LifetimeMinutes, 5)) * time.Minute
}

func (p *Phones) stream() string { return subject.EnvStream(p.dir.Project, p.dir.Env, "AUTHCODES") }

func (p *Phones) prefix() string {
	return fmt.Sprintf("%s.%s.%s.authcode", subject.Root, p.dir.Project, p.dir.Env)
}

// subject has only a hash of the session, without which nobody can try codes.
func (p *Phones) subject(session string) string {
	h := sha256.Sum256([]byte(session))
	return p.prefix() + ".session." + hex.EncodeToString(h[:])
}

// codeHash can't be reversed by trying a million codes, as long as the
// session, which is random and isn't stored, isn't known.
func codeHash(session, code string) string {
	h := sha256.Sum256([]byte(session + " " + code))
	return hex.EncodeToString(h[:])
}

func (p *Phones) write(ctx context.Context, session string, rec *phoneRecord, now time.Time) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	ttl := max(rec.ExpiresAt.Sub(now)+phoneMemory, time.Second).Truncate(time.Second)
	_, err = p.dir.JS.Publish(ctx, p.subject(session), b, jetstream.WithExpectLastSequencePerSubject(rec.seq), jetstream.WithMsgTTL(ttl))
	return err
}

func (p *Phones) read(ctx context.Context, session string) (*phoneRecord, error) {
	rec := &phoneRecord{}
	var err error
	rec.seq, err = p.last(ctx, p.subject(session), rec)
	if err == nil && rec.seq == 0 {
		err = ErrCodeInvalid
	}
	return rec, err
}

// last reads the newest message on a subject into v. Without one it returns 0.
func (p *Phones) last(ctx context.Context, subj string, v any) (uint64, error) {
	st, err := p.dir.JS.Stream(ctx, p.stream())
	if err != nil {
		return 0, err
	}
	m, err := st.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return m.Sequence, json.Unmarshal(m.Data, v)
}

// check says whether code is the session's, once: a right code ends the
// session, and so do phoneTries wrong ones. Each try is written down before
// it is answered, so that many at once get no more tries than one by one.
func (p *Phones) check(ctx context.Context, session, code string, now time.Time) (phone string, err error) {
	for range 2 * phoneTries {
		rec, err := p.read(ctx, session)
		if err != nil {
			return "", err
		}
		switch {
		case rec.Code == "" || rec.Wrong >= phoneTries:
			return "", ErrCodeInvalid
		case !now.Before(rec.ExpiresAt):
			return "", ErrCodeExpired
		}
		right := subtle.ConstantTimeCompare([]byte(rec.Code), []byte(codeHash(session, code))) == 1
		phone := rec.Phone
		if right {
			rec.Phone, rec.Code = "", ""
		} else {
			rec.Wrong++
		}
		err = p.write(ctx, session, rec, now)
		switch {
		case isWrongSeq(err):
			continue // another try came first
		case err != nil:
			return "", err
		case !right:
			return "", ErrCodeInvalid
		}
		return phone, nil
	}
	return "", ErrCodeInvalid
}

// dayCount is how many messages were sent on a day.
type dayCount struct {
	Sent int `json:"sent"`
}

func (p *Phones) day(now time.Time) string {
	return p.prefix() + ".day." + now.UTC().Format("2006-01-02")
}

// spent is an error once the day's messages are used up.
func (p *Phones) spent(ctx context.Context, now time.Time) (dayCount, uint64, error) {
	var n dayCount
	seq, err := p.last(ctx, p.day(now), &n)
	if err == nil && n.Sent >= cmp.Or(p.Config.PerDay, 1000) {
		midnight := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		err = &TooManyError{RetryAfter: midnight.Sub(now), What: "text messages today"}
	}
	return n, seq, err
}

// spend counts one message, before it is sent.
func (p *Phones) spend(ctx context.Context, now time.Time) error {
	for range 100 {
		n, seq, err := p.spent(ctx, now)
		if err != nil {
			return err
		}
		n.Sent++
		b, err := json.Marshal(n)
		if err != nil {
			return err
		}
		if _, err = p.dir.JS.Publish(ctx, p.day(now), b, jetstream.WithExpectLastSequencePerSubject(seq)); !isWrongSeq(err) {
			return err
		}
	}
	return errConcurrent
}

func (p *Phones) send(ctx context.Context, m PhoneMessage) error {
	if p.Config.Log {
		slog.WarnContext(ctx, "auth: a sign-in code, which phones.log shows instead of sending it", "phone", m.Phone, "code", m.Code)
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Config.Hook, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("phone hook: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("phone hook answered %s", resp.Status)
	}
	return nil
}

func phoneLink(phone string) ProviderLink { return ProviderLink{Issuer: phoneIssuer, Subject: phone} }

// phoneNumber is raw without the spaces, dashes, dots and brackets that people
// write, if it is a number with its country's code.
func phoneNumber(raw string) (string, error) {
	n := strings.NewReplacer(" ", "", "-", "", ".", "", "(", "", ")", "").Replace(raw)
	if !phonePattern.MatchString(n) {
		return "", fmt.Errorf("%w: phone isn't a number with its country's code, such as +4915112345678", ErrBadRequest)
	}
	return n, nil
}

// SendPhoneCode sends a code to a number and returns the session that it is
// good for. from says who asks, and is empty if that can't be told. The answer
// comes before a user is looked for, and the session of a number that gets no
// message is like any other, so neither says whether there is one.
func (s *Service) SendPhoneCode(ctx context.Context, from, phone string) (string, time.Time, error) {
	p := s.Phones
	none := time.Time{}
	if p == nil {
		return "", none, errNoPhones
	}
	phone, err := phoneNumber(phone)
	if err != nil {
		return "", none, err
	}
	if !slices.ContainsFunc(p.Config.Countries, func(c string) bool { return strings.HasPrefix(phone, c) }) {
		return "", none, fmt.Errorf("%w: numbers of this country get no messages here", ErrBadRequest)
	}
	if from != "" {
		if err := p.perCaller.take(from); err != nil {
			return "", none, err
		}
	}
	if err := p.perNumber.take(phone); err != nil {
		return "", none, err
	}
	now := s.Issuer.now()
	if _, _, err := p.spent(ctx, now); err != nil {
		return "", none, err
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", none, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", none, err
	}
	session, code := base64.RawURLEncoding.EncodeToString(raw), fmt.Sprintf("%06d", n)
	exp := now.Add(p.lifetime()).UTC().Truncate(time.Second)
	if err := p.write(ctx, session, &phoneRecord{Phone: phone, Code: codeHash(session, code), ExpiresAt: exp}, now); err != nil {
		return "", none, err
	}
	m := PhoneMessage{Phone: phone, Code: code, ExpiresAt: exp,
		Text: strings.NewReplacer("{code}", code, "{minutes}", strconv.Itoa(int(p.lifetime().Minutes()))).Replace(cmp.Or(p.Config.Text, defaultPhoneText))}
	return session, exp, p.enqueue(func(ctx context.Context) {
		if err := s.textCode(ctx, m); err != nil {
			slog.ErrorContext(ctx, "auth: send a code", "err", err)
		}
	})
}

func (s *Service) textCode(ctx context.Context, m PhoneMessage) error {
	_, err := s.byPhone(ctx, m.Phone)
	if errors.Is(err, ErrForbidden) || errors.Is(err, ErrUnlinked) {
		slog.InfoContext(ctx, "auth: somebody asked for a code that can't be sent", "why", err)
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.Phones.spend(ctx, s.Issuer.now()); err != nil {
		return err
	}
	// Not a second time after a failure: it may have been sent and charged.
	return s.Phones.send(ctx, m)
}

// byPhone finds whom a number lets in. It is nil for somebody new, who may
// sign up.
func (s *Service) byPhone(ctx context.Context, phone string) (*User, error) {
	u, err := s.Dir.ByProvider(ctx, phoneLink(phone))
	switch {
	case errors.Is(err, ErrNotFound) && s.Phones.Config.SignUp:
		return nil, nil
	case errors.Is(err, ErrNotFound):
		return nil, fmt.Errorf("%w: nobody has this number here", ErrForbidden)
	case err != nil:
		return nil, err
	case u.Disabled:
		return nil, fmt.Errorf("%w: user disabled", ErrForbidden)
	}
	return u, nil
}

// SignInWithPhone signs in whoever has the code that was sent for a session.
func (s *Service) SignInWithPhone(ctx context.Context, session, code string) (*Token, error) {
	if s.Phones == nil {
		return nil, errNoPhones
	}
	if session == "" || len(session) > 200 || code == "" || len(code) > 20 {
		return nil, ErrBadRequest
	}
	phone, err := s.Phones.check(ctx, session, strings.TrimSpace(code), s.Issuer.now())
	if err != nil {
		return nil, err
	}
	u, err := s.byPhone(ctx, phone)
	if err != nil {
		return nil, err
	}
	link := phoneLink(phone)
	if u == nil {
		if u, err = s.signUp(ctx, &User{Providers: []ProviderLink{link}}, providerPhone); err != nil {
			return nil, err
		}
	}
	return s.signedIn(ctx, u, &link, &UpstreamClaims{}, SignIn{Provider: providerPhone})
}

// sendPhoneCode: {phone}.
func (s *Service) sendPhoneCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Phone string `json:"phone"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	from := ""
	if a, ok := clientaddr.Of(r); ok {
		from = a.String()
	}
	session, exp, err := s.SendPhoneCode(r.Context(), from, body.Phone)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusAccepted, map[string]any{"session": session, "expiresAt": exp})
}

// signInWithPhone: {session, code}.
func (s *Service) signInWithPhone(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Session string `json:"session"`
		Code    string `json:"code"`
	}
	if !readBody(w, r, &body) {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.SignInWithPhone(r.Context(), body.Session, body.Code)
	s.write(w, t, err)
}
