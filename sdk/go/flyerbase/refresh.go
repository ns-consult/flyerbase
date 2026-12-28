package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RefreshOption configures RefreshToken.
type RefreshOption func(*refresher)

// OnRefreshToken registers fn to be called whenever the Auth API rotates the
// refresh token to a new non-empty value.
func OnRefreshToken(fn func(string)) RefreshOption {
	return func(r *refresher) { r.onRotate = fn }
}

type refreshFlight struct {
	done chan struct{}
	tok  string
	err  error
}

type refresher struct {
	authURL  string
	onRotate func(string)
	badInput error

	mu      sync.Mutex
	refresh string
	tok     string
	exp     time.Time
	renewAt time.Time
	refused error
	flight  *refreshFlight
}

// RefreshToken returns a TokenSource that exchanges refresh at authURL/v1/token
// when first needed, caches the access token, and refreshes it proactively
// before it expires.
func RefreshToken(authURL, refresh string, opts ...RefreshOption) TokenSource {
	r := &refresher{
		authURL: strings.TrimSpace(authURL),
		refresh: refresh,
	}
	for _, o := range opts {
		if o != nil {
			o(r)
		}
	}
	switch {
	case r.authURL == "":
		r.badInput = errors.New("flyerbase: refresh token: empty Auth API URL")
	case strings.TrimSpace(refresh) == "":
		r.badInput = errors.New("flyerbase: refresh token: empty refresh token")
	default:
		u, err := url.Parse(r.authURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			r.badInput = errors.New("flyerbase: refresh token: Auth API URL must be http or https")
		}
	}
	return r.token
}

func (r *refresher) token(ctx context.Context) (string, error) {
	if r.badInput != nil {
		return "", r.badInput
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	r.mu.Lock()
	if r.refused != nil {
		err := r.refused
		r.mu.Unlock()
		return "", err
	}
	if r.tok != "" && time.Now().Before(r.renewAt) {
		tok := r.tok
		r.mu.Unlock()
		return tok, nil
	}
	f := r.flight
	if f == nil {
		f = &refreshFlight{done: make(chan struct{})}
		r.flight = f
		go r.run(f, r.refresh)
	}
	r.mu.Unlock()

	select {
	case <-f.done:
		return f.tok, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (r *refresher) run(f *refreshFlight, rt string) {
	tok, life, next, err := r.fetch(rt)
	var rotated string

	r.mu.Lock()
	r.flight = nil
	switch {
	case err == nil:
		now := time.Now()
		r.tok = tok
		r.exp = now.Add(life)
		r.renewAt = r.exp.Add(-min(time.Minute, life/2))
		if next != "" && next != r.refresh {
			r.refresh = next
			rotated = next
		}
		f.tok = tok
	case errors.Is(err, ErrUnauthenticated):
		r.refused = err
		r.tok = ""
		f.err = err
	default:
		if r.tok != "" && time.Now().Before(r.exp) {
			f.tok = r.tok
		} else {
			f.err = err
		}
	}
	r.mu.Unlock()

	if rotated != "" && r.onRotate != nil {
		r.onRotate(rotated)
	}
	close(f.done)
}

var refreshHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (r *refresher) fetch(rt string) (tok string, life time.Duration, next string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {rt},
	}.Encode()
	endpoint := strings.TrimSuffix(r.authURL, "/") + "/v1/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form))
	if err != nil {
		return "", 0, "", errors.New("flyerbase: refresh token: invalid Auth API URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := refreshHTTPClient.Do(req)
	if err != nil {
		return "", 0, "", errors.New("flyerbase: refresh token: Auth API unreachable")
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, "", errors.New("flyerbase: refresh token: failed to read Auth API response")
	}

	switch code := resp.StatusCode; {
	case code == http.StatusBadRequest || code == http.StatusUnauthorized || code == http.StatusForbidden:
		return "", 0, "", &Error{Status: http.StatusUnauthorized, Message: "Auth API refused refresh token"}
	case code != http.StatusOK:
		return "", 0, "", fmt.Errorf("flyerbase: refresh token: Auth API returned status %d", code)
	}

	var out struct {
		AccessToken  string  `json:"access_token"`
		RefreshToken string  `json:"refresh_token"`
		ExpiresIn    float64 `json:"expires_in"`
	}
	if json.Unmarshal(body, &out) != nil || out.AccessToken == "" {
		return "", 0, "", errors.New("flyerbase: refresh token: Auth API response missing access token")
	}
	life = time.Duration(out.ExpiresIn * float64(time.Second))
	if life <= 0 {
		life = 5 * time.Minute
	}
	return out.AccessToken, life, out.RefreshToken, nil
}
