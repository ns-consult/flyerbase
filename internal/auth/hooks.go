package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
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
}

// HookResponse is an optional answer. Roles and Claims, when present, replace
// the user's stored roles and custom claims (Firebase's customClaims).
type HookResponse struct {
	Deny   string         `json:"deny,omitempty"`
	Roles  []string       `json:"roles,omitempty"`
	Claims map[string]any `json:"claims,omitempty"`
}

// Call runs a hook. It returns nil, nil when no hook is configured.
func (h *Hooks) Call(ctx context.Context, req HookRequest) (*HookResponse, error) {
	if h == nil || h.URLs[req.Hook] == "" {
		return nil, nil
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
	return &out, nil
}
