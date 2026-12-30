package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Introspection is the answer of the introspection endpoint (RFC 7662). For a token that
// isn't good, only Active is there.
type Introspection struct {
	Active     bool   `json:"active"`
	Issuer     string `json:"iss,omitempty"`
	Subject    string `json:"sub,omitempty"`
	Kind       string `json:"kind,omitempty"`
	OnBehalfOf string `json:"obo,omitempty"`
	Scope      string `json:"scope,omitempty"`
	IssuedAt   int64  `json:"iat,omitempty"`
	Expiry     int64  `json:"exp,omitempty"`
	// MintedBy is the workload that asked for a user's token (MintToken).
	MintedBy string `json:"minted_by,omitempty"`
	// AuthTime is when the user signed in, or the one that an agent acts for.
	AuthTime int64 `json:"auth_time,omitempty"`
}

// Introspect says whether an access token that this API issued is still good: it verifies,
// and its user, or the one that an agent acts for, exists, isn't disabled and wasn't signed
// out everywhere since the sign-in it is of. A client agent's sign-in must not have ended.
// It reads the user as they are now, so there is no delay.
func (s *Service) Introspect(ctx context.Context, token string) (*Introspection, error) {
	c, err := s.Issuer.Verify(token)
	if err != nil {
		return &Introspection{}, nil //nolint:nilerr // a token that isn't good is an answer
	}
	uid, authTime := "", claimAuthTime(c)
	switch {
	case c.Kind == KindUser:
		uid = c.Subject
	case c.OnBehalfOf != "":
		uid = c.OnBehalfOf
		if authTime.IsZero() && c.IssuedAt != nil {
			authTime = c.IssuedAt.Time()
		}
	}
	if uid != "" {
		u, err := s.Dir.Get(ctx, uid)
		if errors.Is(err, ErrNotFound) || err == nil && (u.Disabled || revoked(u, authTime)) {
			return &Introspection{}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if uid != "" && c.SignIn != "" {
		rec, err := s.Dir.AgentSignIns(ctx, uid)
		if err != nil {
			return nil, err
		}
		if a := rec.find(c.SignIn); a == nil || !a.EndedAt.IsZero() {
			return &Introspection{}, nil
		}
	}
	out := &Introspection{Active: true, Issuer: c.Issuer, Subject: c.Subject, Kind: c.Kind, OnBehalfOf: c.OnBehalfOf, Scope: c.Scope, MintedBy: c.MintedBy}
	if c.IssuedAt != nil {
		out.IssuedAt = c.IssuedAt.Time().Unix()
	}
	if c.Expiry != nil {
		out.Expiry = c.Expiry.Time().Unix()
	}
	if !authTime.IsZero() {
		out.AuthTime = authTime.Unix()
	}
	return out, nil
}

// introspect answers a workload that asks about a token it was sent.
func (s *Service) introspect(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err == nil && caller.Kind != KindWorkload {
		err = fmt.Errorf("%w: only a workload may ask about a token", ErrForbidden)
	}
	if err != nil {
		s.write(w, nil, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil || r.PostForm.Get("token") == "" {
		s.write(w, nil, ErrBadRequest)
		return
	}
	out, err := s.Introspect(r.Context(), r.PostForm.Get("token"))
	if err != nil {
		s.write(w, nil, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusOK, out)
}
