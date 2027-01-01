package auth

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/ns-consult/flyerbase/internal/telemetry"
)

// OAuth grant and token type URNs used by POST /v1/token.
const (
	GrantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	GrantRefresh       = "refresh_token"
	TokenTypeIDToken   = "urn:ietf:params:oauth:token-type:id_token"
	TokenTypeJWT       = tokenTypeJWT
)

// Handler serves the Auth API.
//
//	GET  /.well-known/openid-configuration
//	GET  /.well-known/jwks.json
//	POST /v1/accounts:signInAnonymously
//	POST /v1/accounts:link          Authorization: Bearer <Flyerbase token>, {"idToken": "..."}
//	POST /v1/accounts:lookup        Authorization: Bearer <admin workload token>: find people by id or address
//	POST /v1/accounts:create, :update, :unlink, :delete, :updateClaims, :list
//	                                the same Authorization: look after users (manage.go)
//	POST /v1/token                  OAuth token endpoint (form encoded), see docs/auth-api.md
//	DELETE /v1/users/me             Authorization: Bearer <Flyerbase token>: ask to erase the caller
//	GET /v1/users/me/agents         the same: where the caller's own agents are signed in
//	DELETE /v1/users/me/agents/{id} the same: end one of those, or with ?client= a client's
//	POST /v1/introspect             Authorization: Bearer <workload token>: whether a token is still good
//	POST /v1/accounts:mintToken     Authorization: Bearer <workload token>, a MintRequest: a user's token
//	POST /v1/accounts:signInWithPassword  an address and a password (passwords.go)
//	POST /v1/accounts:changePassword      Authorization: Bearer <Flyerbase token>: a new password of the caller's
//	POST /v1/accounts:setPassword         Authorization: Bearer <admin workload token>: a user's new password
//	POST /v1/accounts:sendSignInLink      an address and a return URL: mail a sign-in link (links.go)
//	POST /v1/accounts:createSignInLink    Authorization: Bearer <workload token>: a link to deliver oneself
//	POST /v1/accounts:signInWithEmailLink an address and the link's code
//	POST /v1/accounts:sendPasswordResetLink, :createPasswordResetLink  the same for a new password
//	POST /v1/accounts:resetPassword       that link's code and a new password
//	POST /v1/accounts:sendPhoneCode       a number: a session, and a code by text message
//	POST /v1/accounts:signInWithPhone     that session and code
//	POST /v1/revoke                 a client agent's refresh token: end the sign-in it is of
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", s.discovery)
	mux.HandleFunc("GET /.well-known/jwks.json", s.jwks)
	mux.HandleFunc("POST /v1/accounts:signInAnonymously", func(w http.ResponseWriter, r *http.Request) {
		t, err := s.SignInAnonymously(r.Context())
		s.write(w, t, err)
	})
	mux.HandleFunc("POST /v1/accounts:link", s.link)
	mux.HandleFunc("POST /v1/token", s.token)
	mux.HandleFunc("POST /v1/accounts:setClaims", s.setClaims)
	mux.HandleFunc("POST /v1/accounts:lookup", s.lookup)
	mux.HandleFunc("POST /v1/accounts:setDisabled", s.setDisabled)
	s.manage(mux)
	mux.HandleFunc("POST /v1/accounts:signOut", s.signOut)
	mux.HandleFunc("DELETE /v1/users/me", s.deleteMe)
	mux.HandleFunc("GET /v1/users/me/agents", s.myAgents)
	mux.HandleFunc("DELETE /v1/users/me/agents", s.endMyAgents)
	mux.HandleFunc("DELETE /v1/users/me/agents/{id}", s.endMyAgents)
	mux.HandleFunc("POST /v1/revoke", s.revoke)
	mux.HandleFunc("POST /v1/introspect", s.introspect)
	mux.HandleFunc("POST /v1/accounts:mintToken", s.mintToken)
	mux.HandleFunc("POST /v1/accounts:signInWithPassword", s.signInWithPassword)
	mux.HandleFunc("POST /v1/accounts:changePassword", s.changePassword)
	mux.HandleFunc("POST /v1/accounts:setPassword", s.setPasswordOf)
	for path, kind := range map[string]string{"SignInLink": kindSignIn, "PasswordResetLink": kindReset} {
		mux.HandleFunc("POST /v1/accounts:send"+path, func(w http.ResponseWriter, r *http.Request) { s.sendLink(kind, w, r) })
		mux.HandleFunc("POST /v1/accounts:create"+path, func(w http.ResponseWriter, r *http.Request) { s.createLink(kind, w, r) })
	}
	mux.HandleFunc("POST /v1/accounts:resetPassword", s.resetPassword)
	mux.HandleFunc("POST /v1/accounts:signInWithEmailLink", s.signInWithEmailLink)
	mux.HandleFunc("POST /v1/accounts:sendPhoneCode", s.sendPhoneCode)
	mux.HandleFunc("POST /v1/accounts:signInWithPhone", s.signInWithPhone)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("GET /metrics", telemetry.MetricsHandler())
	return otelhttp.NewHandler(tellCaller(mux), "auth")
}

func (s *Service) discovery(w http.ResponseWriter, _ *http.Request) {
	base := strings.TrimSuffix(s.Issuer.URL, "/")
	reply(w, http.StatusOK, map[string]any{
		"issuer":                                s.Issuer.URL,
		"jwks_uri":                              base + "/.well-known/jwks.json",
		"token_endpoint":                        base + "/v1/token",
		"revocation_endpoint":                   base + "/v1/revoke",
		"introspection_endpoint":                base + "/v1/introspect",
		"grant_types_supported":                 []string{GrantTokenExchange, GrantRefresh},
		"id_token_signing_alg_values_supported": []string{string(Alg)},
		"subject_types_supported":               []string{"public"},
		"response_types_supported":              []string{"id_token"},
		"claims_supported": []string{"sub", "kind", "anonymous", "roles", "obo", "obo_roles",
			"agent_revision", "scope", "auth_time", "hops", "act", "sid", "minted_by", "claims"},
	})
}

func (s *Service) jwks(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	reply(w, http.StatusOK, s.Issuer.Keys.Public())
}

func (s *Service) link(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		IDToken string `json:"idToken"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.IDToken == "" {
		s.write(w, nil, ErrBadRequest)
		return
	}
	t, err := s.Link(r.Context(), caller, body.IDToken)
	s.write(w, t, err)
}

// deleteMe asks to erase the calling user (ADR-0014): it records an
// erasure request through EraseSelf and answers 202 with its id. Only a
// user's own token counts: not a workload, and not an agent acting for
// the user.
func (s *Service) deleteMe(w http.ResponseWriter, r *http.Request) {
	if s.EraseSelf == nil {
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": "self-service deletion is off"})
		return
	}
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	if caller.Kind != KindUser || caller.Subject == "" || caller.OnBehalfOf != "" || caller.Actor != nil {
		s.write(w, nil, ErrForbidden)
		return
	}
	if err := caller.errByServer(); err != nil {
		s.write(w, nil, err)
		return
	}
	// Erasure can't be undone: ask for a fresh sign-in, as Firebase does,
	// and a user that still exists and isn't disabled.
	recent := s.RecentSignIn
	if recent <= 0 {
		recent = DefaultRecentSignIn
	}
	if caller.AuthTime == nil || s.Issuer.now().Sub(caller.AuthTime.Time()) > recent {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "login_required",
			"error_description": fmt.Sprintf("%v: deleting an account needs a sign-in in the last %v", ErrLoginRequired, recent)})
		return
	}
	u, err := s.Dir.Get(r.Context(), caller.Subject)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	if u.Disabled {
		s.write(w, nil, fmt.Errorf("%w: user disabled", ErrForbidden))
		return
	}
	id, err := s.EraseSelf(r.Context(), caller.Subject)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	reply(w, http.StatusAccepted, map[string]string{"request": id})
}

// setClaims sets a user's roles and custom claims. Body: {uid, roles,
// claims}; the caller is a workload with the admin role.
func (s *Service) setClaims(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		UID    string         `json:"uid"`
		Roles  []string       `json:"roles"`
		Claims map[string]any `json:"claims"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.UID == "" {
		s.write(w, nil, ErrBadRequest)
		return
	}
	u, err := s.SetUserClaims(r.Context(), caller, body.UID, body.Roles, body.Claims)
	switch {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
	case err != nil:
		s.write(w, nil, err)
	default:
		reply(w, http.StatusOK, map[string]any{"uid": u.UID, "roles": u.Roles, "claims": u.Custom})
	}
}

func (s *Service) setDisabled(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	var body struct {
		UID      string `json:"uid"`
		Disabled *bool  `json:"disabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.UID == "" || body.Disabled == nil {
		s.write(w, nil, ErrBadRequest)
		return
	}
	u, err := s.SetUserDisabled(r.Context(), caller, body.UID, *body.Disabled)
	switch {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
	case err != nil:
		s.write(w, nil, err)
	default:
		reply(w, http.StatusOK, map[string]any{"uid": u.UID, "disabled": u.Disabled})
	}
}

// signOut signs a user out on every device. Body may be empty, {}, or
// {"uid": "..."}. A user signs themselves out; an admin workload signs out uid.
func (s *Service) signOut(w http.ResponseWriter, r *http.Request) {
	bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		s.write(w, nil, ErrInvalidToken)
		return
	}
	caller, err := s.Issuer.Verify(bearer)
	if err != nil {
		s.write(w, nil, err)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		s.write(w, nil, ErrBadRequest)
		return
	}
	var uid string
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
		if trimmed[0] != '{' {
			s.write(w, nil, ErrBadRequest)
			return
		}
		var fields map[string]json.RawMessage
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		if err := dec.Decode(&fields); err != nil {
			s.write(w, nil, ErrBadRequest)
			return
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			s.write(w, nil, ErrBadRequest)
			return
		}
		for k, v := range fields {
			if k != "uid" {
				s.write(w, nil, ErrBadRequest)
				return
			}
			v = bytes.TrimSpace(v)
			if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &uid) != nil || uid == "" {
				s.write(w, nil, ErrBadRequest)
				return
			}
		}
	}
	target, since, err := s.SignOut(r.Context(), caller, uid)
	switch {
	case errors.Is(err, ErrNotFound):
		reply(w, http.StatusNotFound, map[string]string{"error": "not_found", "error_description": err.Error()})
	case err != nil:
		s.write(w, nil, err)
	default:
		reply(w, http.StatusOK, map[string]string{"uid": target, "validSince": since.UTC().Format(time.RFC3339Nano)})
	}
}

// token is the OAuth token endpoint.
//
//   - grant_type=refresh_token, refresh_token=...
//   - token exchange, subject_token_type=id_token: sign in with an IdP token
//   - token exchange, subject_token_type=jwt, no actor: service account token
//     for the workload's or agent's own token
//   - token exchange with actor_token: on-behalf-of token for an agent
//   - token exchange, requested_token_type=client-agent, client_id, model:
//     a person signs their own agent in (see SignInClient)
//   - token exchange, requested_token_type=deploy: a CI job's identity token for
//     a token that can only deploy (see DeployToken)
func (s *Service) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		s.write(w, nil, ErrBadRequest)
		return
	}
	f := r.PostForm
	ctx := r.Context()
	var (
		t   *Token
		err error
	)
	switch f.Get("grant_type") {
	case GrantRefresh:
		t, err = s.refreshOn(ctx, f.Get("refresh_token"), f.Get("device"))
	case GrantTokenExchange:
		st := f.Get("subject_token")
		switch {
		case st == "":
			err = ErrBadRequest
		case f.Get("requested_token_type") == TokenTypeClientAgent:
			if f.Get("actor_token") != "" || f.Get("subject_token_type") != TokenTypeJWT {
				err = ErrBadRequest
				break
			}
			t, err = s.SignInClient(ctx, st, f.Get("client_id"), f.Get("model"), f.Get("device"), strings.Fields(f.Get("scope")))
		case f.Get("requested_token_type") == TokenTypeDeploy:
			if f.Get("actor_token") != "" || f.Get("subject_token_type") != TokenTypeJWT {
				err = ErrBadRequest
				break
			}
			t, err = s.DeployToken(ctx, st)
		case f.Get("actor_token") != "" && f.Get("subject_token_type") == TokenTypeEvent:
			t, err = s.DelegateForEvent(ctx, st, f.Get("actor_token"))
		case f.Get("actor_token") != "":
			t, err = s.Delegate(ctx, st, f.Get("actor_token"), strings.Fields(f.Get("scope")))
		case f.Get("subject_token_type") == TokenTypeIDToken:
			t, err = s.SignIn(ctx, st)
		case f.Get("subject_token_type") == TokenTypeJWT:
			t, err = s.WorkloadToken(ctx, st)
		default:
			err = ErrBadRequest
		}
	default:
		err = ErrBadRequest
	}
	s.write(w, t, err)
}

// write answers with the token, or with an RFC 6749 error body.
func (s *Service) write(w http.ResponseWriter, t *Token, err error) {
	if err == nil {
		w.Header().Set("Cache-Control", "no-store")
		reply(w, http.StatusOK, t)
		return
	}
	status, code := http.StatusInternalServerError, "server_error"
	switch {
	case errors.Is(err, ErrBadRequest):
		status, code = http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrInvalidToken), errors.Is(err, ErrNotFound):
		status, code = http.StatusUnauthorized, "invalid_grant"
	case errors.Is(err, ErrAlreadyInUse):
		status, code = http.StatusConflict, "credential_already_in_use"
	case errors.Is(err, ErrUIDInUse):
		status, code = http.StatusConflict, "uid_already_in_use"
	case errors.Is(err, ErrPasswordRefused):
		status, code = http.StatusBadRequest, "weak_password"
	case errors.Is(err, ErrLinkInvalid):
		status, code = http.StatusBadRequest, "link_invalid"
	case errors.Is(err, ErrLinkExpired):
		status, code = http.StatusBadRequest, "link_expired"
	case errors.Is(err, ErrLinkUsed):
		status, code = http.StatusBadRequest, "link_used"
	case errors.Is(err, ErrCodeInvalid):
		status, code = http.StatusBadRequest, "code_invalid"
	case errors.Is(err, ErrCodeExpired):
		status, code = http.StatusBadRequest, "code_expired"
	case errors.Is(err, ErrUnlinked):
		status, code = http.StatusForbidden, "credential_unlinked"
	case errors.Is(err, ErrNotOffered):
		status, code = http.StatusNotFound, "not_offered"
	case errors.Is(err, ErrHookDenied), errors.Is(err, ErrForbidden):
		status, code = http.StatusForbidden, "access_denied"
	}
	var tm *TooManyError
	if errors.As(err, &tm) {
		status, code = http.StatusTooManyRequests, "too_many_requests"
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(tm.RetryAfter.Seconds()))))
	}
	msg := err.Error()
	if status == http.StatusInternalServerError {
		slog.Error("auth", "err", err)
		msg = "internal error"
	}
	reply(w, status, map[string]string{"error": code, "error_description": msg})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
