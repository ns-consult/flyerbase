package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/event"
)

// authService is the Auth API of flyerbase-auth in the emulator's process, at an
// address of its own.
//
// It is an identity provider for tests too, so that nobody needs a real one: see
// signInAs.
type authService struct {
	url  string
	cfg  *auth.Config
	svc  *auth.Service
	srv  *http.Server
	own  jose.Signer // of the identity provider for tests
	next caller.TokenVerifier
}

const (
	// ownIssuer names the identity provider for tests, whatever its address is.
	ownIssuer = "https://emulator.flyerbase.invalid"
	ownKeys   = "/_emulator/jwks.json"
	// adminName is a workload that may do all that a server can.
	adminName = "emulator-admin"
)

// startAuth serves the Auth API at addr. Its tokens are signed as on a cluster,
// with a key that stays only if the emulator's data does.
func startAuth(ctx context.Context, js jetstream.JetStream, project, env, addr, config, dataDir string, functions *localFunctions, next caller.TokenVerifier) (*authService, error) {
	a := &authService{cfg: &auth.Config{}, next: next}
	var err error
	if config != "" {
		if a.cfg, err = auth.LoadConfig(config); err != nil {
			return nil, fmt.Errorf("-auth-config: %w", err)
		}
	}
	mine, err := auth.EphemeralKeys("emulator")
	if err != nil {
		return nil, err
	}
	if a.own, err = mine.Signer(); err != nil {
		return nil, err
	}
	keys, err := auth.EphemeralKeys("emulator-" + time.Now().UTC().Format("20060102T150405"))
	if dataDir != "" {
		keys, err = keptKeys(filepath.Join(dataDir, "auth-keys"))
	}
	if err != nil {
		return nil, fmt.Errorf("-auth: %w", err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("-auth: %w", err)
	}
	a.url = "http://" + reachable(ln.Addr())
	for _, kind := range []string{auth.KindUser, auth.KindWorkload} {
		a.cfg.Upstreams = append(a.cfg.Upstreams, auth.Upstream{Issuer: ownIssuer, Audience: ownIssuer, Kind: kind,
			JWKSURL: a.url + ownKeys, PreserveSubject: kind == auth.KindUser})
	}
	a.register(adminName, auth.AdminRole)
	if functions != nil {
		for _, f := range functions.list {
			a.register(f.fn.Name)
		}
	}
	dir := &auth.Directory{JS: js, Project: project, Env: env, Source: "//auth/" + project + "/" + env}
	if err := dir.Ensure(ctx, 1); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("identity stream: %w", err)
	}
	a.svc = &auth.Service{
		Project: project, Env: env,
		Issuer:   &auth.Issuer{URL: a.url, Audience: "fb-" + project + "-" + env, Keys: keys, TTL: 15 * time.Minute, RefreshTTL: 30 * 24 * time.Hour},
		Upstream: &auth.Verifier{Upstreams: a.cfg.Upstreams},
		Dir:      dir,
		Hooks:    &auth.Hooks{URLs: a.cfg.Hooks, Timeout: 2 * time.Second},
		Config:   a.cfg,
		Accounts: auth.NewAccountLimiter(0), // tests sign in as often as they like
	}
	if err := a.signIns(ctx, dir); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("-auth-config: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", a.svc.Handler())
	mux.HandleFunc("GET "+ownKeys, func(w http.ResponseWriter, _ *http.Request) { answer(w, http.StatusOK, mine.Public()) })
	mux.HandleFunc("POST /_emulator/signIn", a.signInAs)
	a.srv = &http.Server{Handler: cors(mux), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = drain.ServeListener(ctx, a.srv, ln, 5*time.Second) }()
	return a, nil
}

// signIns are the ways in that the configuration turns on.
func (a *authService) signIns(ctx context.Context, dir *auth.Directory) (err error) {
	if a.cfg.Passwords != nil {
		if a.svc.Passwords, err = auth.NewPasswords(a.cfg.Passwords); err != nil {
			return err
		}
	}
	if a.cfg.EmailLinks != nil {
		if a.svc.EmailLinks, err = auth.NewEmailLinks(ctx, dir, *a.cfg.EmailLinks, 1); err != nil {
			return err
		}
	}
	if a.cfg.Phones != nil {
		if a.svc.Phones, err = auth.NewPhones(ctx, dir, *a.cfg.Phones, 1); err != nil {
			return err
		}
	}
	return nil
}

// close sends what people were promised, and lets go of the address.
func (a *authService) close() {
	if a.svc.EmailLinks != nil {
		a.svc.EmailLinks.Close(5 * time.Second)
	}
	if a.svc.Phones != nil {
		a.svc.Phones.Close(5 * time.Second)
	}
	_ = a.srv.Close()
}

// reachable is addr as a program on this computer can call it.
func reachable(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP.IsUnspecified() {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port))
	}
	return addr.String()
}

// register lets a workload in, unless the configuration has one of this name.
func (a *authService) register(name string, roles ...string) {
	if a.subjectOf(name) == "" {
		a.cfg.Workloads = append(a.cfg.Workloads, auth.Workload{Name: name, Workload: "emulator:" + name, Roles: roles})
	}
}

// subjectOf is who the configuration takes for the workload or agent of this name.
func (a *authService) subjectOf(name string) string {
	for _, w := range a.cfg.Workloads {
		if w.Name == name {
			return w.Workload
		}
	}
	for _, ag := range a.cfg.Agents {
		if ag.Name == name {
			return ag.Workload
		}
	}
	return ""
}

// signed is a token of the identity provider for tests.
func (a *authService) signed(sub string, more map[string]any, ttl time.Duration) (string, error) {
	now := time.Now()
	return jwt.Signed(a.own).Claims(jwt.Claims{Issuer: ownIssuer, Subject: sub, Audience: jwt.Audience{ownIssuer},
		IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(ttl))}).Claims(more).Serialize()
}

// workloadToken stands in for the service account token of a cluster. Nobody
// writes it anew, so it is good for as long as anybody leaves an emulator on.
func (a *authService) workloadToken(name string) (string, error) {
	return a.signed(a.subjectOf(name), nil, 365*24*time.Hour)
}

// Verify takes the Auth API's own tokens as a cluster does, so one that has
// expired or was changed is refused, and leaves all others to next.
func (a *authService) Verify(ctx context.Context, token string) (json.RawMessage, error) {
	if t, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{auth.Alg}); err == nil {
		var c jwt.Claims
		if t.UnsafeClaimsWithoutVerification(&c) == nil && c.Issuer == a.url {
			if _, err := a.svc.Issuer.Verify(token); err != nil {
				return nil, err
			}
			return base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
		}
	}
	return a.next.Verify(ctx, token)
}

// testUser is somebody to sign in as, or the name of a workload.
type testUser struct {
	UID           string         `json:"uid"`
	Email         string         `json:"email"`
	EmailVerified bool           `json:"emailVerified"`
	Name          string         `json:"name"`
	Roles         []string       `json:"roles"`
	Claims        map[string]any `json:"claims"`

	Workload string `json:"workload"`
}

// signInAs signs somebody in without asking them anything, and makes them the
// first time. It is in the emulator only.
func (a *authService) signInAs(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code string, err error) {
		answer(w, status, map[string]string{"error": code, "error_description": err.Error()})
	}
	// A page of any other site could ask this too, but not with this type.
	if ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || ct != "application/json" {
		refuse(http.StatusUnsupportedMediaType, "invalid_request", errors.New("send application/json"))
		return
	}
	var u testUser
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&u); err != nil {
		refuse(http.StatusBadRequest, "invalid_request", err)
		return
	}
	if (u.UID == "") == (u.Workload == "") {
		refuse(http.StatusBadRequest, "invalid_request", errors.New("say uid, or workload"))
		return
	}
	t, err := a.signInTest(r.Context(), u)
	switch {
	case errors.Is(err, auth.ErrBadRequest):
		refuse(http.StatusBadRequest, "invalid_request", err)
	case errors.Is(err, auth.ErrForbidden), errors.Is(err, auth.ErrHookDenied):
		refuse(http.StatusForbidden, "access_denied", err)
	case errors.Is(err, auth.ErrNotFound), errors.Is(err, errUnknownWorkload):
		refuse(http.StatusNotFound, "not_found", err)
	case errors.Is(err, auth.ErrUIDInUse), errors.Is(err, auth.ErrAlreadyInUse):
		refuse(http.StatusConflict, "uid_already_in_use", err)
	case err != nil:
		slog.ErrorContext(r.Context(), "sign in for a test", "err", err)
		refuse(http.StatusInternalServerError, "server_error", err)
	default:
		w.Header().Set("Cache-Control", "no-store")
		answer(w, http.StatusOK, t)
	}
}

var errUnknownWorkload = errors.New("no workload has this name")

func (a *authService) signInTest(ctx context.Context, u testUser) (*auth.Token, error) {
	if u.Workload != "" {
		if a.subjectOf(u.Workload) == "" {
			return nil, fmt.Errorf("%w: %s", errUnknownWorkload, u.Workload)
		}
		token, err := a.workloadToken(u.Workload)
		if err != nil {
			return nil, err
		}
		return a.svc.WorkloadToken(ctx, token)
	}
	who := map[string]any{"email_verified": u.EmailVerified}
	if u.Email != "" {
		who["email"] = u.Email
	}
	if u.Name != "" {
		who["name"] = u.Name
	}
	id, err := a.signed(u.UID, who, time.Hour)
	if err != nil {
		return nil, err
	}
	t, err := a.svc.SignIn(ctx, id)
	if err != nil || u.Roles == nil && u.Claims == nil {
		return t, err
	}
	was, err := a.svc.Dir.Get(ctx, u.UID)
	if err != nil {
		return nil, err
	}
	if u.Roles == nil {
		u.Roles = was.Roles
	}
	if u.Claims == nil {
		u.Claims = was.Custom
	}
	if _, err := a.svc.Dir.SetClaims(ctx, u.UID, u.Roles, u.Claims, event.Origin{AuthType: event.AuthSystem, AuthID: "emulator"}); err != nil {
		return nil, err
	}
	return a.svc.SignIn(ctx, id) // again, for a token with these
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// keptKeys loads the signing key in dir, and makes one the first time, so that
// people stay signed in for as long as the emulator's data is kept.
func keptKeys(dir string) (*auth.KeySet, error) {
	file := filepath.Join(dir, "key.pem")
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return auth.LoadKeys(dir)
}
