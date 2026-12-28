package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// How long the Auth API may take for an answer. It isn't shorter, since an
	// answer that nobody waits for can take the refresh token with it.
	signInTimeout = 30 * time.Second
	// A token whose time the Auth API doesn't say.
	signInUnknown = 5 * time.Minute
	// A computer that slept gets this long to reach the Auth API again.
	signInAwake = time.Minute
	// How often the clock is looked at, since a timer doesn't go on in a sleep.
	signInLook = time.Second
)

// dataSignIn gets tokens from the Auth API with the refresh token in a file
// (docs/auth-api.md).
type dataSignIn struct {
	base *url.URL
	file string
	http *http.Client

	mu      sync.Mutex
	first   *dataToken
	secrets []string // every token of either kind that it has seen
}

// dataToken is a token and how long it is good.
type dataToken struct {
	text string
	got  time.Time
	life time.Duration
}

func (t dataToken) over() bool { return passed(t.got) >= t.life }

// passed is how much time has gone by since then. The monotonic clock stands
// still while a computer sleeps, and the other one can be set back.
func passed(since time.Time) time.Duration {
	return max(time.Since(since), time.Now().Round(0).Sub(since.Round(0)))
}

// signInLater is an error that can be over after a while.
type signInLater struct{ error }

func (e signInLater) Unwrap() error { return e.error }

// newDataSignIn reads the flags -refresh-token-file and -auth-url.
func newDataSignIn(file, addr string, addrGiven bool) (*dataSignIn, error) {
	if addr == "" {
		if addrGiven {
			return nil, errors.New("-auth-url is empty: it takes the address of the Auth API")
		}
		return nil, errors.New("-refresh-token-file needs the address of the Auth API, in -auth-url or $FLYERBASE_AUTH_URL")
	}
	base, err := apiAddress("Auth API", addr)
	if err != nil {
		return nil, err
	}
	return &dataSignIn{base: base, file: file, http: &http.Client{
		Timeout: signInTimeout,
		// The refresh token is for this address, not for where it points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// token is the one that a command goes with from its start to its end.
func (s *dataSignIn) token(ctx context.Context) (dataToken, error) {
	s.mu.Lock()
	first := s.first
	s.mu.Unlock()
	if first != nil {
		return *first, nil
	}
	t, err := s.next(ctx)
	if err == nil {
		s.mu.Lock()
		s.first = &t
		s.mu.Unlock()
	}
	return t, err
}

// next asks for a token once. If the answer has a new refresh token, the file
// has it when next returns.
func (s *dataSignIn) next(ctx context.Context) (dataToken, error) {
	refresh, err := s.read()
	if err != nil {
		return dataToken{}, signInLater{err}
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base.JoinPath("v1", "token").String(), strings.NewReader(form.Encode()))
	if err != nil {
		return dataToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Close = true // the next one is minutes away, and a kept connection may be dead by then
	at := s.base.Redacted()
	t := dataToken{got: time.Now()}
	res, err := s.http.Do(req)
	if err != nil {
		if e := (*url.Error)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return dataToken{}, signInLater{fmt.Errorf("can't reach the Auth API at %s: %w", at, err)}
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return dataToken{}, signInLater{fmt.Errorf("the answer of the Auth API at %s broke off: %w", at, err)}
	}
	var said struct {
		AccessToken  string `json:"access_token"`
		ExpiresIn    any    `json:"expires_in"`
		RefreshToken string `json:"refresh_token"`
		Error        any    `json:"error"`
		Description  string `json:"error_description"`
	}
	bad := dataDecode(body, &said)
	s.keep(said.AccessToken, said.RefreshToken)
	if res.StatusCode != http.StatusOK {
		err := fmt.Errorf("the Auth API at %s answered %d %s", at, res.StatusCode, http.StatusText(res.StatusCode))
		words := said.Description
		if code, ok := said.Error.(string); ok && words == "" {
			words = code
		}
		if words != "" {
			err = fmt.Errorf("%w: %s", err, onOneLine(s.hide(words)))
		}
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			return dataToken{}, err // it says no
		}
		if res.StatusCode < 400 && res.Header.Get("Location") != "" {
			err = fmt.Errorf("%w: it points to another address, where your refresh token doesn't go", err)
		}
		return dataToken{}, signInLater{err}
	}
	t.text = said.AccessToken
	if bad != nil || !tokenText(t.text) || said.RefreshToken != "" && !tokenText(said.RefreshToken) {
		return dataToken{}, signInLater{fmt.Errorf("the answer from %s has no token in it. Is that the Auth API's address?", at)}
	}
	t.life = signInUnknown
	if n, err := strconv.ParseFloat(fmt.Sprint(said.ExpiresIn), 64); err == nil && n > 0 {
		const most = 365 * 24 * 3600
		t.life = time.Duration(min(n, most) * float64(time.Second))
	}
	if said.RefreshToken != "" && said.RefreshToken != refresh {
		if err := replaceFile(s.file, said.RefreshToken+"\n"); err != nil {
			return dataToken{}, fmt.Errorf("the new refresh token can't be written to %s: %w", s.file, err)
		}
	}
	return t, nil
}

// tokenText says whether this can be a token: it goes in a header.
func tokenText(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' })
}

// read is the refresh token that the file has now.
func (s *dataSignIn) read() (string, error) {
	b, err := os.ReadFile(s.file)
	if err != nil {
		return "", fmt.Errorf("no refresh token: %w", err)
	}
	switch token := strings.TrimSpace(string(b)); {
	case token == "":
		return "", fmt.Errorf("there is no refresh token in %s", s.file)
	case strings.ContainsFunc(token, unicode.IsSpace):
		return "", fmt.Errorf("%s holds something else than a refresh token: there is space in it", s.file)
	default:
		s.keep(token)
		return token, nil
	}
}

// keep remembers tokens, so that hide knows them.
func (s *dataSignIn) keep(tokens ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range tokens {
		if t != "" && !slices.Contains(s.secrets, t) {
			s.secrets = append(s.secrets, t)
		}
	}
}

// hide takes every token out of a text, also where it is part of an address.
func (s *dataSignIn) hide(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return withoutTokens(text, s.secrets)
}

// clean is an error without any token in its words.
func (s *dataSignIn) clean(err error) error {
	if err != nil {
		if words := s.hide(err.Error()); words != err.Error() {
			return errors.New(words)
		}
	}
	return err
}

// withoutTokens is text without any of the tokens.
func withoutTokens(text string, tokens []string) string {
	var all []string
	for _, t := range tokens {
		if t != "" {
			all = append(all, t, url.QueryEscape(t), url.PathEscape(t))
		}
	}
	// The longest first, since one can begin with another.
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
	for _, t := range all {
		text = strings.ReplaceAll(text, t, "[your token]")
	}
	return text
}

// replaceFile gives a file another text, as a whole or not at all. Only its
// owner can read it then.
func replaceFile(name, text string) error {
	name, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	was, err := os.Stat(name)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".refresh-*") // nobody else can read it
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	err = cmp.Or(err, f.Chmod(was.Mode().Perm()&0o600), f.Sync())
	if err = cmp.Or(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), name)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}

// dataSession keeps a token that is good, for as long as it runs.
type dataSession struct {
	signIn  *dataSignIn
	refused chan string // a token that the Data API didn't take

	mu      sync.Mutex
	now     dataToken
	err     error         // why there is no other token
	changed chan struct{} // closed when one of these two is another
}

func newDataSession(signIn *dataSignIn, first dataToken) *dataSession {
	return &dataSession{signIn: signIn, now: first, refused: make(chan string, 1), changed: make(chan struct{})}
}

// run gets each next token until ctx ends or there is none.
func (s *dataSession) run(ctx context.Context) {
	token := s.now
	for {
		refused, err := s.wait(ctx, token)
		if err == nil {
			token, err = s.renew(ctx, token, refused)
		}
		s.mu.Lock()
		if err == nil {
			s.now = token
		}
		s.err = err
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// wait returns when it is time for the next token: when three eighths of this
// one's time are left, or at once if it was refused.
func (s *dataSession) wait(ctx context.Context, token dataToken) (refused bool, err error) {
	for {
		left := token.life/8*5 - passed(token.got)
		if left <= 0 {
			return false, nil
		}
		select {
		case t := <-s.refused:
			if t == token.text {
				return true, nil
			}
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(left, signInLook)):
		}
	}
}

// renew asks for the next token, again and again while the old one is good. For
// one that was refused it asks once.
func (s *dataSession) renew(ctx context.Context, old dataToken, refused bool) (dataToken, error) {
	type answer struct {
		token dataToken
		err   error
	}
	awake := func() dataToken { return dataToken{got: time.Now(), life: min(old.life, signInAwake)} }
	until := old
	if until.over() { // it slept past the end
		until = awake()
	}
	var last error
	for {
		asking, stop := context.WithCancel(ctx)
		answers := make(chan answer, 1)
		go func() {
			t, err := s.signIn.next(asking)
			answers <- answer{t, err}
		}()
		var again <-chan time.Time
		// An answer that is there by now counts, since the file has its token.
		give := func(err error) (dataToken, error) {
			stop()
			if answers != nil {
				if a := <-answers; a.err == nil {
					return a.token, nil
				}
			}
			return dataToken{}, err
		}
		for asked := false; !asked; {
			began, planned := time.Now(), min(signInLook, max(time.Millisecond, until.life-passed(until.got)))
			select {
			case a := <-answers:
				answers = nil
				if later := (signInLater{}); a.err == nil || refused || !errors.As(a.err, &later) {
					stop()
					return a.token, a.err
				}
				last = a.err
				again = time.After(min(old.life/25, signInTimeout))
			case <-again:
				asked = true
			case t := <-s.refused:
				if t != old.text {
					break
				}
				refused = true
				asked = answers == nil
			case <-ctx.Done():
				return give(ctx.Err())
			case <-time.After(planned):
			}
			if until.over() && passed(began) > planned+signInLook {
				until = awake()
			}
			if until.over() && !refused {
				if answers != nil {
					last = cmp.Or(last, fmt.Errorf("the Auth API at %s gives no answer", s.signIn.base.Redacted()))
				}
				return give(fmt.Errorf("your token has run out, and there is no newer one: %w", last))
			}
		}
		stop()
	}
}

// good waits for a token that hasn't run out.
func (s *dataSession) good(ctx context.Context) (string, error) {
	for {
		s.mu.Lock()
		token, err, changed := s.now, s.err, s.changed
		s.mu.Unlock()
		if err != nil || !token.over() {
			return token.text, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// another waits for one that isn't this one, which was refused. asked is false if
// there was a newer one by then.
func (s *dataSession) another(ctx context.Context, refused string) (asked bool, err error) {
	for {
		s.mu.Lock()
		now, err, changed := s.now.text, s.err, s.changed
		s.mu.Unlock()
		if err != nil || now != refused {
			return asked, err
		}
		if !asked {
			asked = true
			select {
			case s.refused <- refused:
			case <-changed:
			case <-ctx.Done():
				return asked, ctx.Err()
			}
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return asked, ctx.Err()
		}
	}
}

// while calls stop when token isn't the newest any more, or when there will be no
// other one, until ctx ends.
func (s *dataSession) while(ctx context.Context, token string, stop func()) {
	s.mu.Lock()
	now, err, changed := s.now.text, s.err, s.changed
	s.mu.Unlock()
	if err == nil && now == token {
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
	stop()
}
