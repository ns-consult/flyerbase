package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// AuthTokens gets credentials from the Auth API. The agent proves who it
// is with its Kubernetes service account token (a projected volume with
// the Auth API as audience); it never holds a user's token.
type AuthTokens struct {
	URL string
	// ServiceAccountTokenFile is re-read on every exchange, as the kubelet
	// rotates it.
	ServiceAccountTokenFile string
	HTTP                    *http.Client

	mu   sync.Mutex
	self string
	exp  time.Time
}

// For implements TokenSource.
func (a *AuthTokens) For(ctx context.Context, trigger *event.Event, onBehalfOf bool) (Credentials, error) {
	sa, err := os.ReadFile(a.ServiceAccountTokenFile)
	if err != nil {
		return nil, err
	}
	if !onBehalfOf {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.self != "" && time.Until(a.exp) > time.Minute {
			return Bearer(a.self), nil
		}
		tok, exp, err := a.exchange(ctx, url.Values{
			"grant_type": {auth.GrantTokenExchange}, "subject_token": {strings.TrimSpace(string(sa))},
			"subject_token_type": {auth.TokenTypeJWT},
		})
		if err != nil {
			return nil, err
		}
		a.self, a.exp = tok, exp
		return Bearer(tok), nil
	}
	seq, err := strconv.ParseUint(trigger.Sequence, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("trigger %s has no stream sequence to delegate from", trigger.ID)
	}
	tok, _, err := a.exchange(ctx, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {auth.EventSubjectToken(seq, trigger.ID)},
		"subject_token_type": {auth.TokenTypeEvent},
		"actor_token":        {strings.TrimSpace(string(sa))}, "actor_token_type": {auth.TokenTypeJWT},
	})
	return Bearer(tok), err
}

func (a *AuthTokens) exchange(ctx context.Context, form url.Values) (string, time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.URL, "/")+"/v1/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	hc := a.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var t struct {
		auth.Token
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	_ = json.NewDecoder(res.Body).Decode(&t)
	if res.StatusCode != http.StatusOK {
		return "", time.Time{}, &APIError{Status: res.StatusCode, Msg: t.Error + ": " + t.Description}
	}
	return t.AccessToken, time.Now().Add(time.Duration(t.ExpiresIn) * time.Second), nil
}
