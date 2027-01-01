package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/clientaddr"
)

// Blocking hook names, as in Firebase.
const (
	BeforeUserCreated  = "beforeUserCreated"
	BeforeUserSignedIn = "beforeUserSignedIn"
)

// ErrHookDenied is returned when a hook rejects the sign-in, or fails.
var ErrHookDenied = errors.New("blocked by hook")

// Hooks calls the project's blocking functions. A hook is an HTTP endpoint,
// normally a Knative function URL. It receives a HookRequest and answers 2xx
// with an optional HookResponse. Anything else (non-2xx, timeout, bad JSON,
// or deny set) blocks the operation: hooks fail closed.
type Hooks struct {
	URLs    map[string]string // hook name -> URL; missing means no hook
	Timeout time.Duration     // per call; default 2s
	Client  *http.Client
}

// HookRequest is the body sent to a hook.
type HookRequest struct {
	Hook      string        `json:"hook"`
	Project   string        `json:"project"`
	Env       string        `json:"env"`
	User      *User         `json:"user"`
	Provider  *ProviderLink `json:"provider,omitempty"`
	Upgrading bool          `json:"upgrading,omitempty"`
	// SignIn is the provider behind the sign-in. Provider can be one that brokers it.
	SignIn *SignIn `json:"signIn,omitempty"`
	// IPAddress is the caller's public address, as the edge saw it. It is missing
	// where that isn't known.
	IPAddress string `json:"ipAddress,omitempty"`
	// UserAgent is the program that the caller says they use, which can be empty.
	UserAgent *string `json:"userAgent,omitempty"`
}

// maxUserAgent is how much of a User-Agent a hook gets, in bytes.
const maxUserAgent = 512

// callerKey is the context key of what hooks get to know of the caller.
type callerKey struct{}

type hookCaller struct{ addr, agent string }

// tellCaller keeps who calls for the hooks that the request runs.
func tellCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c hookCaller
		if a, ok := clientaddr.Exact(r); ok {
			c.addr = a.String()
		}
		c.agent = r.UserAgent()
		if len(c.agent) > maxUserAgent {
			c.agent = strings.ToValidUTF8(c.agent[:maxUserAgent], "")
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), callerKey{}, c)))
	})
}

// HookResponse is an optional answer. Roles and Claims, when one is present,
// replace the user's stored roles and custom claims (Firebase's customClaims).
type HookResponse struct {
	Deny   string         `json:"deny,omitempty"`
	Roles  []string       `json:"roles,omitempty"`
	Claims map[string]any `json:"claims,omitempty"`
	// DisplayName replaces the user's name, and later sign-ins leave it.
	DisplayName *string `json:"displayName,omitempty"`
	// EmailVerified says that the address is the user's. False changes nothing:
	// what a provider has confirmed stays.
	EmailVerified bool `json:"emailVerified,omitempty"`
	// Disabled blocks the user from now on, or lets them in again.
	Disabled *bool `json:"disabled,omitempty"`
	// SessionClaims are in the claims of this sign-in's tokens, also refreshed
	// ones, and not in the user's record. Only beforeUserSignedIn has them.
	SessionClaims map[string]any `json:"sessionClaims,omitempty"`
}

// maxSessionClaims is how long a sign-in's own claims can be as JSON, in bytes.
// They are in two tokens, and a token is in a header.
const maxSessionClaims = 2048

// check refuses what the hook can't say.
func (r *HookResponse) check(hook string) error {
	if len(r.SessionClaims) == 0 {
		return nil
	}
	if hook != BeforeUserSignedIn {
		return fmt.Errorf("sessionClaims are for %s", BeforeUserSignedIn)
	}
	if b, err := json.Marshal(r.SessionClaims); err != nil || len(b) > maxSessionClaims {
		return fmt.Errorf("sessionClaims are over %d bytes", maxSessionClaims)
	}
	return nil
}

// applyTo changes u as the hook says.
func (r *HookResponse) applyTo(u *User) {
	if r == nil {
		return
	}
	if r.Roles != nil || r.Claims != nil {
		u.Roles, u.Custom = r.Roles, r.Claims
	}
	if r.DisplayName != nil {
		u.DisplayName, u.DisplayNameFrom = *r.DisplayName, nil
	}
	if r.EmailVerified && u.Email != "" {
		u.EmailVerified = true
	}
	if r.Disabled != nil {
		u.Disabled = *r.Disabled
	}
}

// changes reports whether applyTo can change a user.
func (r *HookResponse) changes() bool {
	return r != nil && (r.Roles != nil || r.Claims != nil || r.DisplayName != nil || r.EmailVerified || r.Disabled != nil)
}

// Call runs a hook. It returns nil, nil when no hook is configured.
func (h *Hooks) Call(ctx context.Context, req HookRequest) (*HookResponse, error) {
	if h == nil || h.URLs[req.Hook] == "" {
		return nil, nil
	}
	if c, ok := ctx.Value(callerKey{}).(hookCaller); ok {
		req.IPAddress, req.UserAgent = c.addr, &c.agent
	}
	t := h.Timeout
	if t == 0 {
		t = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URLs[req.Hook], bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	c := h.Client
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrHookDenied, req.Hook, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%w: %s answered %s", ErrHookDenied, req.Hook, resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrHookDenied, req.Hook, err)
	}
	var out HookResponse
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("%w: %s: bad response: %w", ErrHookDenied, req.Hook, err)
		}
	}
	if out.Deny != "" {
		return nil, fmt.Errorf("%w: %s", ErrHookDenied, out.Deny)
	}
	if err := out.check(req.Hook); err != nil {
		return nil, fmt.Errorf("%w: %s: bad response: %w", ErrHookDenied, req.Hook, err)
	}
	return &out, nil
}
