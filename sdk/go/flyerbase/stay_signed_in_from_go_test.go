package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// staySignedInFromGoRand returns a random alphanumeric token suffix so each run
// uses fresh values.
func staySignedInFromGoRand(prefix string) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 12)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return prefix + "-" + string(b)
}

type staySignedInFromGoAuthCall struct {
	method      string
	path        string
	query       string
	authHeader  string
	contentType string
	grantType   string
	refreshTok  string
	rawBody     string
}

type staySignedInFromGoAuthReply struct {
	status      int
	location    string
	contentType string
	rawBody     string
	accessTok   string
	expiresIn   int
	refreshTok  string
	omitRefresh bool
	errCode     string
	errDesc     string
}

type staySignedInFromGoAuthServer struct {
	*httptest.Server
	prefix string

	mu    sync.Mutex
	calls []staySignedInFromGoAuthCall
	fn    func(callNum int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply
}

func staySignedInFromGoAuthHandler(s *staySignedInFromGoAuthServer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		vals, _ := url.ParseQuery(string(raw))
		call := staySignedInFromGoAuthCall{
			method:      r.Method,
			path:        r.URL.Path,
			query:       r.URL.RawQuery,
			authHeader:  r.Header.Get("Authorization"),
			contentType: r.Header.Get("Content-Type"),
			grantType:   vals.Get("grant_type"),
			refreshTok:  vals.Get("refresh_token"),
			rawBody:     string(raw),
		}
		s.mu.Lock()
		s.calls = append(s.calls, call)
		n := len(s.calls)
		handler := s.fn
		s.mu.Unlock()

		rep := handler(n, call)
		if rep.location != "" {
			w.Header().Set("Location", rep.location)
		}
		ct := rep.contentType
		if ct == "" {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		status := rep.status
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		if rep.rawBody != "" {
			_, _ = io.WriteString(w, rep.rawBody)
			return
		}
		if status >= 400 {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":             rep.errCode,
				"error_description": rep.errDesc,
			})
			return
		}
		body := map[string]any{
			"access_token": rep.accessTok,
			"token_type":   "Bearer",
			"expires_in":   rep.expiresIn,
		}
		if !rep.omitRefresh {
			body["refresh_token"] = rep.refreshTok
		}
		_ = json.NewEncoder(w).Encode(body)
	})
}

func staySignedInFromGoNewAuth(t *testing.T, prefix string, fn func(callNum int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply) *staySignedInFromGoAuthServer {
	t.Helper()
	s := &staySignedInFromGoAuthServer{prefix: prefix, fn: fn}
	s.Server = httptest.NewServer(staySignedInFromGoAuthHandler(s))
	t.Cleanup(s.Close)
	return s
}

func staySignedInFromGoNewAuthAt(t *testing.T, addr, prefix string, fn func(callNum int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply) (*staySignedInFromGoAuthServer, error) {
	t.Helper()
	var ln net.Listener
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for {
		ln, err = net.Listen("tcp", addr)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return nil, err
	}
	s := &staySignedInFromGoAuthServer{prefix: prefix, fn: fn}
	srv := httptest.NewUnstartedServer(staySignedInFromGoAuthHandler(s))
	srv.Listener = ln
	srv.Start()
	s.Server = srv
	t.Cleanup(s.Close)
	return s, nil
}

func (s *staySignedInFromGoAuthServer) authURL() string {
	return s.URL + s.prefix
}

func (s *staySignedInFromGoAuthServer) setHandler(fn func(callNum int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply) {
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

func (s *staySignedInFromGoAuthServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *staySignedInFromGoAuthServer) callList() []staySignedInFromGoAuthCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]staySignedInFromGoAuthCall, len(s.calls))
	copy(out, s.calls)
	return out
}

type staySignedInFromGoDataCall struct {
	method string
	path   string
	auth   string
	body   []byte
}

type staySignedInFromGoDataServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls []staySignedInFromGoDataCall
}

func staySignedInFromGoNewData(t *testing.T) *staySignedInFromGoDataServer {
	t.Helper()
	d := &staySignedInFromGoDataServer{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		d.mu.Lock()
		d.calls = append(d.calls, staySignedInFromGoDataCall{
			method: r.Method,
			path:   r.URL.Path,
			auth:   r.Header.Get("Authorization"),
			body:   body,
		})
		d.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/buckets/"):
			name := strings.TrimPrefix(r.URL.Path, "/v1/buckets/")
			if _, after, ok := strings.Cut(name, "/objects/"); ok {
				name = after
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        name,
				"size":        len(body),
				"contentType": r.Header.Get("Content-Type"),
			})
		case r.Method == http.MethodGet:
			docPath := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path":    docPath,
				"data":    map[string]any{"seenAuth": r.Header.Get("Authorization")},
				"version": 1,
			})
		default:
			docPath := strings.TrimPrefix(r.URL.Path, "/v1/documents/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"path":    docPath,
				"version": 2,
				"eventId": "ev-1",
			})
		}
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *staySignedInFromGoDataServer) callCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}

func (d *staySignedInFromGoDataServer) callList() []staySignedInFromGoDataCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]staySignedInFromGoDataCall, len(d.calls))
	copy(out, d.calls)
	return out
}

func staySignedInFromGoWaitUntil(t *testing.T, since time.Time, target time.Duration) {
	t.Helper()
	if rem := target - time.Since(since); rem > 0 {
		time.Sleep(rem)
	}
}

// TestStaySignedInFromGoDemo exercises RefreshToken end to end against the real
// internal/auth.Service with a short 2s token lifetime, printing what a user
// observes across lazy fetch, caching, proactive renewal with refresh-token
// rotation, and refusal after the user is disabled.
func TestStaySignedInFromGoDemo(t *testing.T) {
	t.Parallel()
	_, js := testenv.NATS(t)
	keys, err := auth.EphemeralKeys("demo-key-1")
	if err != nil {
		t.Fatal(err)
	}
	dir := &auth.Directory{JS: js, Project: "demo", Env: "dev", Source: "//auth/demo/dev"}
	if err := dir.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	svc := &auth.Service{
		Project: "demo",
		Env:     "dev",
		Issuer: &auth.Issuer{
			URL:        "https://auth.demo-dev.test",
			Audience:   "fb-demo-dev",
			Keys:       keys,
			TTL:        2 * time.Second,
			RefreshTTL: time.Hour,
		},
		Dir: dir,
	}

	var authCalls atomic.Int32
	authHandler := svc.Handler()
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/v1/token" {
			authCalls.Add(1)
		}
		http.StripPrefix("/auth", authHandler).ServeHTTP(w, r)
	}))
	t.Cleanup(authSrv.Close)

	// Sign in anonymously to obtain a real refresh token.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	anonReq, err := http.NewRequestWithContext(ctx, http.MethodPost, authSrv.URL+"/auth/v1/accounts:signInAnonymously", nil)
	if err != nil {
		t.Fatal(err)
	}
	anonResp, err := http.DefaultClient.Do(anonReq)
	if err != nil {
		t.Fatal(err)
	}
	var signedIn struct {
		RefreshToken string `json:"refresh_token"`
		UID          string `json:"uid"`
	}
	if err := json.NewDecoder(anonResp.Body).Decode(&signedIn); err != nil {
		_ = anonResp.Body.Close()
		t.Fatal(err)
	}
	_ = anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusOK || signedIn.RefreshToken == "" || signedIn.UID == "" {
		t.Fatalf("anonymous sign-in failed: status %d, uid %q", anonResp.StatusCode, signedIn.UID)
	}

	dataSrv := staySignedInFromGoNewData(t)
	var rotMu sync.Mutex
	var rotated []string
	ts := flyerbase.RefreshToken(authSrv.URL+"/auth", signedIn.RefreshToken, flyerbase.OnRefreshToken(func(next string) {
		rotMu.Lock()
		rotated = append(rotated, next)
		rotMu.Unlock()
	}))
	client := flyerbase.New(dataSrv.URL, ts)

	before := authCalls.Load()
	fmt.Printf("before first request: auth calls=%d\n", before)
	if before != 0 {
		t.Fatalf("expected 0 auth calls before first request, got %d", before)
	}

	snap1, err := client.Doc("orders/o1").Get(ctx)
	fetchedAt := time.Now()
	if err != nil || !snap1.Exists {
		t.Fatalf("first Get failed: %+v %v", snap1, err)
	}
	calls1 := authCalls.Load()
	tok1, _ := snap1.Data["seenAuth"].(string)
	tok1 = strings.TrimPrefix(tok1, "Bearer ")
	fmt.Printf("first get: ok, auth calls=%d\n", calls1)
	if calls1 != 1 {
		t.Fatalf("after first get: auth calls=%d, want 1", calls1)
	}
	if claims, err := svc.Issuer.Verify(tok1); err != nil || claims.Subject != signedIn.UID {
		t.Fatalf("first token failed verification: claims=%+v err=%v", claims, err)
	}

	_, err = client.Doc("orders/o1").Update(ctx, flyerbase.Data{"status": "open"})
	if err != nil {
		t.Fatalf("cached Update failed: %v", err)
	}
	calls2 := authCalls.Load()
	fmt.Printf("second write while fresh: ok, auth calls=%d\n", calls2)
	if calls2 != 1 {
		t.Fatalf("second write should reuse cached token: auth calls=%d, want 1", calls2)
	}

	// Wait past halfway (1s) of the 2s lifetime.
	staySignedInFromGoWaitUntil(t, fetchedAt, 1200*time.Millisecond)
	snap2, err := client.Doc("orders/o1").Get(ctx)
	fetchedAt2 := time.Now()
	if err != nil {
		t.Fatalf("refreshed Get failed: %v", err)
	}
	calls3 := authCalls.Load()
	tok2, _ := snap2.Data["seenAuth"].(string)
	tok2 = strings.TrimPrefix(tok2, "Bearer ")
	rotMu.Lock()
	rotCount := len(rotated)
	rotMu.Unlock()
	fmt.Printf("after halfway: refreshed=%v, rotated=%v, auth calls=%d\n", tok2 != tok1, rotCount > 0, calls3)
	if calls3 != 2 {
		t.Fatalf("after proactive refresh: auth calls=%d, want 2", calls3)
	}
	if tok2 == tok1 {
		t.Fatal("expected a fresh access token after halfway")
	}
	if claims, err := svc.Issuer.Verify(tok2); err != nil || claims.Subject != signedIn.UID {
		t.Fatalf("second token failed verification: claims=%+v err=%v", claims, err)
	}
	if rotCount == 0 {
		t.Fatal("expected OnRefreshToken to receive the rotated refresh token from Auth API")
	}

	// Disable the user so the next refresh is refused (403 access_denied).
	if _, err := dir.SetDisabled(ctx, signedIn.UID, true, event.Origin{Source: "//test", AuthType: event.AuthSystem}); err != nil {
		t.Fatalf("SetDisabled: %v", err)
	}
	staySignedInFromGoWaitUntil(t, fetchedAt2, 1200*time.Millisecond)
	_, errRefused := client.Doc("orders/o1").Get(ctx)
	calls4 := authCalls.Load()
	fmt.Printf("after user disabled: unauthenticated=%v, auth calls=%d\n", errors.Is(errRefused, flyerbase.ErrUnauthenticated), calls4)
	if !errors.Is(errRefused, flyerbase.ErrUnauthenticated) {
		t.Fatalf("disabled user refresh error = %v, want ErrUnauthenticated", errRefused)
	}
	if calls4 != 3 {
		t.Fatalf("after refusal: auth calls=%d, want 3", calls4)
	}

	_, errAgain := client.Doc("orders/o1").Get(ctx)
	calls5 := authCalls.Load()
	fmt.Printf("next call after refusal: unauthenticated=%v, auth calls=%d\n", errors.Is(errAgain, flyerbase.ErrUnauthenticated), calls5)
	if !errors.Is(errAgain, flyerbase.ErrUnauthenticated) {
		t.Fatalf("follow-up after refusal error = %v, want ErrUnauthenticated", errAgain)
	}
	if calls5 != 3 {
		t.Fatalf("refused refresh token was retried: auth calls=%d, want 3", calls5)
	}
}

// TestStaySignedInFromGoLazyCacheAndRefreshWindow checks lazy first fetch,
// wire format with path prefix and odd refresh-token characters, caching for
// 15m and 1m lifetimes, proactive refresh one minute before expiry for tokens
// longer than 2m, and proactive refresh halfway through a short lifetime.
func TestStaySignedInFromGoLazyCacheAndRefreshWindow(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	// Run the one-minute margin check in parallel with the quick checks.
	// A 150s token has half-life 75s and a one-minute proactive refresh mark at 90s:
	// at 78s (past half-life, 12s before the 1m mark) it must still be cached (catches
	// half-life renewal for long tokens while leaving headroom if a right change renews
	// slightly early), and at 93s (3s past the 1m mark, 57s before expiry) it must have
	// renewed (catches renewing long tokens only at expiry).
	wg.Add(1)
	go func() {
		defer wg.Done()
		rtMargin := staySignedInFromGoRand("rt-margin")
		tokMargin1 := staySignedInFromGoRand("at-m1")
		tokMargin2 := staySignedInFromGoRand("at-m2")
		authMargin := staySignedInFromGoNewAuth(t, "", func(n int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			if call.grantType != "refresh_token" || call.refreshTok != rtMargin {
				return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request"}
			}
			if n == 1 {
				return staySignedInFromGoAuthReply{accessTok: tokMargin1, expiresIn: 150, omitRefresh: true}
			}
			return staySignedInFromGoAuthReply{accessTok: tokMargin2, expiresIn: 900, omitRefresh: true}
		})
		tsMargin := flyerbase.RefreshToken(authMargin.authURL(), rtMargin)
		got, err := tsMargin(ctx)
		fetchedMargin := time.Now()
		if err != nil || got != tokMargin1 {
			errs <- fmt.Errorf("150s first call: got=%q err=%w", got, err)
			return
		}
		staySignedInFromGoWaitUntil(t, fetchedMargin, 78*time.Second)
		got, err = tsMargin(ctx)
		if err != nil || got != tokMargin1 {
			errs <- fmt.Errorf("150s token at 78s (72s left): got=%q err=%w, want cached %q", got, err, tokMargin1)
			return
		}
		if c := authMargin.callCount(); c != 1 {
			errs <- fmt.Errorf("150s token renewed too early at 78s (half-life is 75s, 1m mark is 90s): %d auth calls, want 1", c)
			return
		}
		staySignedInFromGoWaitUntil(t, fetchedMargin, 93*time.Second)
		got, err = tsMargin(ctx)
		if err != nil || got != tokMargin2 {
			errs <- fmt.Errorf("150s token at 93s (57s left): got=%q err=%w, want renewed %q", got, err, tokMargin2)
			return
		}
		if c := authMargin.callCount(); c != 2 {
			errs <- fmt.Errorf("150s token after 1m margin: %d auth calls, want 2", c)
			return
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		// Odd characters in refresh token that require proper form encoding.
		oddRefresh := staySignedInFromGoRand("rt") + "+a/b=c&grant_type=evil%20_.-"
		tokLong := staySignedInFromGoRand("at-long")

		authLong := staySignedInFromGoNewAuth(t, "/edge/auth", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{accessTok: tokLong, expiresIn: 900, omitRefresh: true}
		})
		// Trailing slash on authURL must still reach /edge/auth/v1/token.
		tsLong := flyerbase.RefreshToken(authLong.authURL()+"/", oddRefresh)
		dataSrv := staySignedInFromGoNewData(t)
		clientLong := flyerbase.New(dataSrv.URL, tsLong)

		if got := authLong.callCount(); got != 0 {
			errs <- fmt.Errorf("RefreshToken/New contacted Auth API eagerly: %d calls", got)
			return
		}
		for i := range 5 {
			snap, err := clientLong.Doc(fmt.Sprintf("items/i%d", i)).Get(ctx)
			if err != nil {
				errs <- fmt.Errorf("call %d failed: %w", i, err)
				return
			}
			if got, _ := snap.Data["seenAuth"].(string); got != "Bearer "+tokLong {
				errs <- fmt.Errorf("call %d sent auth %q, want Bearer %s", i, got, tokLong)
				return
			}
		}
		if got := authLong.callCount(); got != 1 {
			errs <- fmt.Errorf("900s token triggered %d auth calls, want 1", got)
			return
		}
		calls := authLong.callList()
		c := calls[0]
		if c.method != http.MethodPost || c.path != "/edge/auth/v1/token" {
			errs <- fmt.Errorf("auth request = %s %s, want POST /edge/auth/v1/token", c.method, c.path)
			return
		}
		if !strings.HasPrefix(c.contentType, "application/x-www-form-urlencoded") {
			errs <- fmt.Errorf("content-type = %q, want application/x-www-form-urlencoded", c.contentType)
			return
		}
		if c.query != "" {
			errs <- fmt.Errorf("unexpected query string on /v1/token: %q", c.query)
			return
		}
		if c.authHeader != "" {
			errs <- fmt.Errorf("unexpected Authorization header on /v1/token: %q", c.authHeader)
			return
		}
		if c.grantType != "refresh_token" || c.refreshTok != oddRefresh {
			errs <- fmt.Errorf("form fields grant_type=%q refresh_token=%q, want refresh_token and %q", c.grantType, c.refreshTok, oddRefresh)
			return
		}

		// A 60-second lifetime must NOT refresh immediately (halfway is 30s, not 60s-60s=0).
		tokMinute := staySignedInFromGoRand("at-60s")
		authMinute := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{accessTok: tokMinute, expiresIn: 60, omitRefresh: true}
		})
		tsMinute := flyerbase.RefreshToken(authMinute.authURL(), staySignedInFromGoRand("rt-60s"))
		for i := range 4 {
			tok, err := tsMinute(ctx)
			if err != nil || tok != tokMinute {
				errs <- fmt.Errorf("60s call %d: tok=%q err=%w", i, tok, err)
				return
			}
		}
		if got := authMinute.callCount(); got != 1 {
			errs <- fmt.Errorf("60s token refreshed immediately: %d auth calls, want 1", got)
			return
		}

		// A 2-second lifetime caches before 1s and proactively refreshes past 1s (before 2s expiry).
		rtShort := staySignedInFromGoRand("rt-short")
		tok1 := staySignedInFromGoRand("at-s1")
		tok2 := staySignedInFromGoRand("at-s2")
		authShort := staySignedInFromGoNewAuth(t, "", func(n int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			if call.grantType != "refresh_token" || call.refreshTok != rtShort {
				return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request", errDesc: "missing form body"}
			}
			if n == 1 {
				return staySignedInFromGoAuthReply{accessTok: tok1, expiresIn: 2, omitRefresh: true}
			}
			return staySignedInFromGoAuthReply{accessTok: tok2, expiresIn: 900, omitRefresh: true}
		})
		tsShort := flyerbase.RefreshToken(authShort.authURL(), rtShort)

		got, err := tsShort(ctx)
		fetchedAt := time.Now()
		if err != nil || got != tok1 {
			errs <- fmt.Errorf("short first call: got=%q err=%w", got, err)
			return
		}
		for range 3 {
			got, err = tsShort(ctx)
			if err != nil || got != tok1 {
				errs <- fmt.Errorf("short cached call: got=%q err=%w", got, err)
				return
			}
		}
		if cnt := authShort.callCount(); cnt != 1 {
			errs <- fmt.Errorf("short token refreshed before halfway: %d calls, want 1", cnt)
			return
		}

		staySignedInFromGoWaitUntil(t, fetchedAt, 1250*time.Millisecond)
		got, err = tsShort(ctx)
		if err != nil || got != tok2 {
			errs <- fmt.Errorf("short proactive refresh: got=%q err=%w, want %q", got, err, tok2)
			return
		}
		if cnt := authShort.callCount(); cnt != 2 {
			errs <- fmt.Errorf("after proactive refresh: %d calls, want 2", cnt)
			return
		}
		// Cached again after refresh.
		if got, err = tsShort(ctx); err != nil || got != tok2 || authShort.callCount() != 2 {
			errs <- fmt.Errorf("post-refresh cache failed: got=%q err=%w calls=%d", got, err, authShort.callCount())
			return
		}
	}()

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestStaySignedInFromGoConcurrentSingleFlight verifies that many concurrent
// requests at cold start and when the token enters its refresh window make only
// one Auth API call each time, share the token, and preserve request bodies.
func TestStaySignedInFromGoConcurrentSingleFlight(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rt1 := staySignedInFromGoRand("rt-race1")
	rt2 := staySignedInFromGoRand("rt-race2")
	rt3 := staySignedInFromGoRand("rt-race3")
	at1 := staySignedInFromGoRand("at-race1")
	at2 := staySignedInFromGoRand("at-race2")

	var hold atomic.Bool
	hold.Store(true)
	authSrv := staySignedInFromGoNewAuth(t, "", func(n int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		if hold.Load() {
			time.Sleep(60 * time.Millisecond)
		}
		switch n {
		case 1:
			if call.refreshTok != rt1 {
				return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant"}
			}
			return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 2, refreshTok: rt2}
		case 2:
			if call.refreshTok != rt2 {
				return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant"}
			}
			return staySignedInFromGoAuthReply{accessTok: at2, expiresIn: 900, refreshTok: rt3}
		default:
			return staySignedInFromGoAuthReply{accessTok: staySignedInFromGoRand("at-extra"), expiresIn: 900, omitRefresh: true}
		}
	})
	dataSrv := staySignedInFromGoNewData(t)

	var rotMu sync.Mutex
	var rotated []string
	ts := flyerbase.RefreshToken(authSrv.authURL(), rt1, flyerbase.OnRefreshToken(func(next string) {
		rotMu.Lock()
		rotated = append(rotated, next)
		rotMu.Unlock()
	}))
	client := flyerbase.New(dataSrv.URL, ts)

	runBurst := func(label string, n int, wantAuth string) {
		start := make(chan struct{})
		errs := make(chan error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				payload := flyerbase.Data{"burst": label, "idx": idx}
				_, err := client.Doc(fmt.Sprintf("race/%s-%d", label, idx)).Create(ctx, payload)
				errs <- err
			}(i)
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("%s burst error: %v", label, err)
			}
		}
		calls := dataSrv.callList()
		recent := calls[len(calls)-n:]
		for _, dc := range recent {
			if dc.auth != "Bearer "+wantAuth {
				t.Fatalf("%s request got auth %q, want Bearer %s", label, dc.auth, wantAuth)
			}
			var decoded map[string]any
			if err := json.Unmarshal(dc.body, &decoded); err != nil || decoded["burst"] != label {
				t.Fatalf("%s request body corrupted: %q (%v)", label, string(dc.body), err)
			}
		}
	}

	// Burst 1: cold start race.
	runBurst("cold", 20, at1)
	fetchedAt := time.Now()
	if got := authSrv.callCount(); got != 1 {
		t.Fatalf("cold start burst triggered %d auth calls, want 1", got)
	}
	rotMu.Lock()
	if len(rotated) != 1 || rotated[0] != rt2 {
		t.Fatalf("after cold burst rotated=%v, want [%s]", rotated, rt2)
	}
	rotMu.Unlock()

	// Burst 2: proactive refresh window race.
	staySignedInFromGoWaitUntil(t, fetchedAt, 1200*time.Millisecond)
	runBurst("refresh", 20, at2)
	if got := authSrv.callCount(); got != 2 {
		t.Fatalf("refresh burst triggered %d total auth calls, want 2", got)
	}
	rotMu.Lock()
	if len(rotated) != 2 || rotated[1] != rt3 {
		t.Fatalf("after refresh burst rotated=%v, want [%s %s]", rotated, rt2, rt3)
	}
	rotMu.Unlock()
}

// TestStaySignedInFromGoRotationAndCallback checks refresh token rotation,
// OnRefreshToken notifications, omitted/empty/unchanged refresh tokens, and
// safe operation without a callback or with a nil callback.
func TestStaySignedInFromGoRotationAndCallback(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 3)

	// Main rotation sequence: rt1 -> rt2, omit, echo rt2, rt2 -> rt3.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rt1 := staySignedInFromGoRand("rt-r1")
		rt2 := staySignedInFromGoRand("rt-r2")
		rt3 := staySignedInFromGoRand("rt-r3")
		at1 := staySignedInFromGoRand("at-r1")
		at2 := staySignedInFromGoRand("at-r2")
		at3 := staySignedInFromGoRand("at-r3")
		at4 := staySignedInFromGoRand("at-r4")

		authSrv := staySignedInFromGoNewAuth(t, "", func(n int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			switch n {
			case 1:
				return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 1, refreshTok: rt2}
			case 2:
				return staySignedInFromGoAuthReply{accessTok: at2, expiresIn: 1, omitRefresh: true}
			case 3:
				return staySignedInFromGoAuthReply{accessTok: at3, expiresIn: 1, refreshTok: rt2}
			default:
				return staySignedInFromGoAuthReply{accessTok: at4, expiresIn: 900, refreshTok: rt3}
			}
		})

		var mu sync.Mutex
		var seen []string
		ts := flyerbase.RefreshToken(authSrv.authURL(), rt1, flyerbase.OnRefreshToken(func(tok string) {
			mu.Lock()
			seen = append(seen, tok)
			mu.Unlock()
		}))

		tok, err := ts(ctx)
		t1 := time.Now()
		if err != nil || tok != at1 {
			errs <- fmt.Errorf("step 1: tok=%q err=%w", tok, err)
			return
		}
		staySignedInFromGoWaitUntil(t, t1, 650*time.Millisecond)
		tok, err = ts(ctx)
		t2 := time.Now()
		if err != nil || tok != at2 {
			errs <- fmt.Errorf("step 2: tok=%q err=%w", tok, err)
			return
		}
		staySignedInFromGoWaitUntil(t, t2, 650*time.Millisecond)
		tok, err = ts(ctx)
		t3 := time.Now()
		if err != nil || tok != at3 {
			errs <- fmt.Errorf("step 3: tok=%q err=%w", tok, err)
			return
		}
		staySignedInFromGoWaitUntil(t, t3, 650*time.Millisecond)
		if tok, err := ts(ctx); err != nil || tok != at4 {
			errs <- fmt.Errorf("step 4: tok=%q err=%w", tok, err)
			return
		}

		calls := authSrv.callList()
		if len(calls) != 4 {
			errs <- fmt.Errorf("expected 4 auth calls, got %d", len(calls))
			return
		}
		wantSent := []string{rt1, rt2, rt2, rt2}
		for i, want := range wantSent {
			if calls[i].refreshTok != want {
				errs <- fmt.Errorf("call %d sent refresh_token %q, want %q", i+1, calls[i].refreshTok, want)
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seen) != 2 || seen[0] != rt2 || seen[1] != rt3 {
			errs <- fmt.Errorf("OnRefreshToken saw %v, want [%s %s]", seen, rt2, rt3)
		}
	}()

	// Without OnRefreshToken and with OnRefreshToken(nil), rotation still works and does not panic.
	for _, tc := range []struct {
		name string
		ts   func(url, rt string) flyerbase.TokenSource
	}{
		{"no option", func(u, rt string) flyerbase.TokenSource { return flyerbase.RefreshToken(u, rt) }},
		{"nil callback", func(u, rt string) flyerbase.TokenSource {
			return flyerbase.RefreshToken(u, rt, flyerbase.OnRefreshToken(nil))
		}},
	} {
		wg.Add(1)
		go func(name string, makeTS func(url, rt string) flyerbase.TokenSource) {
			defer wg.Done()
			r1 := staySignedInFromGoRand("rt-nc1")
			r2 := staySignedInFromGoRand("rt-nc2")
			a1 := staySignedInFromGoRand("at-nc1")
			a2 := staySignedInFromGoRand("at-nc2")
			srv := staySignedInFromGoNewAuth(t, "", func(n int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
				if n == 1 {
					return staySignedInFromGoAuthReply{accessTok: a1, expiresIn: 1, refreshTok: r2}
				}
				return staySignedInFromGoAuthReply{accessTok: a2, expiresIn: 900, omitRefresh: true}
			})
			src := makeTS(srv.authURL(), r1)
			tok, err := src(ctx)
			start := time.Now()
			if err != nil || tok != a1 {
				errs <- fmt.Errorf("%s first call: tok=%q err=%w", name, tok, err)
				return
			}
			staySignedInFromGoWaitUntil(t, start, 650*time.Millisecond)
			if tok, err := src(ctx); err != nil || tok != a2 {
				errs <- fmt.Errorf("%s second call: tok=%q err=%w", name, tok, err)
				return
			}
			gotCalls := srv.callList()
			if len(gotCalls) != 2 || gotCalls[1].refreshTok != r2 {
				errs <- fmt.Errorf("%s did not use rotated token: calls=%+v", name, gotCalls)
			}
		}(tc.name, tc.ts)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestStaySignedInFromGoOutageUsesStillGoodToken verifies that transient Auth
// API failures (500, 502, 503, 504, 429, or unreachable) keep using a
// still-valid cached token, fail without ErrUnauthenticated when no unexpired
// token is available, and recover cleanly once the Auth API returns.
func TestStaySignedInFromGoOutageUsesStillGoodToken(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	transientStatuses := []int{
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusTooManyRequests,
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2*len(transientStatuses)+2)

	// Part 1: 500, 502, 503, 504, and 429 during proactive refresh while 4s token is still good, then recovery.
	for _, status := range transientStatuses {
		wg.Add(1)
		go func(outageStatus int) {
			defer wg.Done()
			rt := staySignedInFromGoRand("rt-outage")
			at1 := staySignedInFromGoRand("at-out1")
			at2 := staySignedInFromGoRand("at-out2")
			var phase atomic.Int32 // 0=ok1, 1=outageStatus, 2=ok2
			authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
				if call.grantType != "refresh_token" || call.refreshTok != rt {
					return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request"}
				}
				switch phase.Load() {
				case 0:
					return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 4, omitRefresh: true}
				case 1:
					return staySignedInFromGoAuthReply{status: outageStatus, errCode: "temporarily_unavailable", errDesc: "away"}
				default:
					return staySignedInFromGoAuthReply{accessTok: at2, expiresIn: 900, omitRefresh: true}
				}
			})
			dataSrv := staySignedInFromGoNewData(t)
			client := flyerbase.New(dataSrv.URL, flyerbase.RefreshToken(authSrv.authURL(), rt))

			if _, err := client.Doc("orders/o1").Get(ctx); err != nil {
				errs <- fmt.Errorf("status %d initial get failed: %w", outageStatus, err)
				return
			}
			fetchedAt := time.Now()

			phase.Store(1)
			staySignedInFromGoWaitUntil(t, fetchedAt, 2300*time.Millisecond)
			if _, err := client.Doc("orders/o2").Create(ctx, flyerbase.Data{"step": outageStatus}); err != nil {
				errs <- fmt.Errorf("write during %d outage with still-good token failed: %w", outageStatus, err)
				return
			}
			dCalls := dataSrv.callList()
			if len(dCalls) != 2 || dCalls[1].auth != "Bearer "+at1 {
				errs <- fmt.Errorf("status %d: expected still-good token %q during outage, got %+v", outageStatus, at1, dCalls)
				return
			}
			if authSrv.callCount() < 2 {
				errs <- fmt.Errorf("status %d: expected proactive refresh attempt during outage, got %d auth calls", outageStatus, authSrv.callCount())
				return
			}

			phase.Store(2)
			snap, err := client.Doc("orders/o3").Get(ctx)
			if err != nil {
				errs <- fmt.Errorf("status %d recovery after outage failed: %w", outageStatus, err)
				return
			}
			if got, _ := snap.Data["seenAuth"].(string); got != "Bearer "+at2 {
				errs <- fmt.Errorf("status %d after recovery auth=%q, want Bearer %s", outageStatus, got, at2)
			}
		}(status)
	}

	// Part 2: Completely unreachable Auth API (closed server) while 4s token is still good.
	wg.Add(1)
	go func() {
		defer wg.Done()
		atReach := staySignedInFromGoRand("at-reach")
		closedAuth := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{accessTok: atReach, expiresIn: 4, omitRefresh: true}
		})
		tsClosed := flyerbase.RefreshToken(closedAuth.authURL(), staySignedInFromGoRand("rt-closed"))
		tok, err := tsClosed(ctx)
		gotAt := time.Now()
		if err != nil || tok != atReach {
			errs <- fmt.Errorf("initial fetch before close: tok=%q err=%w", tok, err)
			return
		}
		closedAuth.Close()
		staySignedInFromGoWaitUntil(t, gotAt, 2300*time.Millisecond)
		if tok, err := tsClosed(ctx); err != nil || tok != atReach {
			errs <- fmt.Errorf("unreachable Auth API with still-good token: tok=%q err=%w, want %q", tok, err, atReach)
		}
	}()

	// Part 3 & 4: Transient HTTP errors (500, 502, 503, 504, 429) with no token and after full expiry ->
	// error (not ErrUnauthenticated), then recovers cleanly.
	for _, status := range transientStatuses {
		wg.Add(1)
		go func(outageStatus int) {
			defer wg.Done()
			var up atomic.Bool
			atLater := staySignedInFromGoRand("at-later")
			rtLater := staySignedInFromGoRand("rt-later")
			flakyAuth := staySignedInFromGoNewAuth(t, "", func(_ int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
				if !up.Load() {
					return staySignedInFromGoAuthReply{status: outageStatus, errCode: "server_error", errDesc: "down"}
				}
				if call.refreshTok != rtLater {
					return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request"}
				}
				return staySignedInFromGoAuthReply{accessTok: atLater, expiresIn: 1, omitRefresh: true}
			})
			tsFlaky := flyerbase.RefreshToken(flakyAuth.authURL(), rtLater)
			if _, err := tsFlaky(ctx); err == nil {
				errs <- fmt.Errorf("expected error when Auth API is %d with no cached token", outageStatus)
				return
			} else if errors.Is(err, flyerbase.ErrUnauthenticated) {
				errs <- fmt.Errorf("transient %d must not be ErrUnauthenticated: %w", outageStatus, err)
				return
			}
			up.Store(true)
			tok, err := tsFlaky(ctx)
			gotLaterAt := time.Now()
			if err != nil || tok != atLater {
				errs <- fmt.Errorf("expected recovery after initial %d: tok=%q err=%w", outageStatus, tok, err)
				return
			}

			up.Store(false)
			staySignedInFromGoWaitUntil(t, gotLaterAt, 1250*time.Millisecond)
			if tok, err := tsFlaky(ctx); err == nil {
				errs <- fmt.Errorf("expired token returned during %d outage: tok=%q", outageStatus, tok)
				return
			} else if errors.Is(err, flyerbase.ErrUnauthenticated) {
				errs <- fmt.Errorf("%d after expiry must not be ErrUnauthenticated: %w", outageStatus, err)
				return
			}
			atFinal := staySignedInFromGoRand("at-final")
			flakyAuth.setHandler(func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
				return staySignedInFromGoAuthReply{accessTok: atFinal, expiresIn: 900, omitRefresh: true}
			})
			if tok, err := tsFlaky(ctx); err != nil || tok != atFinal {
				errs <- fmt.Errorf("expected recovery after expired %d: tok=%q err=%w", outageStatus, tok, err)
			}
		}(status)
	}

	// Part 5: Unreachable Auth API with no token and after full expiry must not
	// return ErrUnauthenticated or poison the refresh token, and must recover
	// once the Auth API becomes reachable again.
	wg.Add(1)
	go func() {
		defer wg.Done()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			errs <- fmt.Errorf("reserve loopback port: %w", err)
			return
		}
		addr := ln.Addr().String()
		_ = ln.Close()

		rtOff := staySignedInFromGoRand("rt-offline")
		atOff1 := staySignedInFromGoRand("at-off1")
		atOff2 := staySignedInFromGoRand("at-off2")
		tsOff := flyerbase.RefreshToken("http://"+addr, rtOff)

		for attempt := range 2 {
			if _, err := tsOff(ctx); err == nil {
				errs <- fmt.Errorf("offline cold attempt %d: expected error, got nil", attempt+1)
				return
			} else if errors.Is(err, flyerbase.ErrUnauthenticated) {
				errs <- fmt.Errorf("offline cold attempt %d must not be ErrUnauthenticated: %w", attempt+1, err)
				return
			}
		}

		srv1, err := staySignedInFromGoNewAuthAt(t, addr, "", func(_ int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			if call.refreshTok != rtOff {
				return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request"}
			}
			return staySignedInFromGoAuthReply{accessTok: atOff1, expiresIn: 1, omitRefresh: true}
		})
		if err != nil {
			errs <- fmt.Errorf("restart auth server 1: %w", err)
			return
		}
		tok, err := tsOff(ctx)
		gotOffAt := time.Now()
		if err != nil || tok != atOff1 {
			errs <- fmt.Errorf("recovery after cold offline: tok=%q err=%w", tok, err)
			return
		}

		// Close server and wait past full expiry, then verify non-ErrUnauthenticated failure and recovery.
		srv1.Close()
		staySignedInFromGoWaitUntil(t, gotOffAt, 1250*time.Millisecond)
		for attempt := range 2 {
			if tok, err := tsOff(ctx); err == nil {
				errs <- fmt.Errorf("offline expired attempt %d returned token %q", attempt+1, tok)
				return
			} else if errors.Is(err, flyerbase.ErrUnauthenticated) {
				errs <- fmt.Errorf("offline expired attempt %d must not be ErrUnauthenticated: %w", attempt+1, err)
				return
			}
		}

		if _, err := staySignedInFromGoNewAuthAt(t, addr, "", func(_ int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			if call.refreshTok != rtOff {
				return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request"}
			}
			return staySignedInFromGoAuthReply{accessTok: atOff2, expiresIn: 900, omitRefresh: true}
		}); err != nil {
			errs <- fmt.Errorf("restart auth server 2: %w", err)
			return
		}
		if tok, err := tsOff(ctx); err != nil || tok != atOff2 {
			errs <- fmt.Errorf("recovery after expired offline: tok=%q err=%w", tok, err)
		}
	}()

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestStaySignedInFromGoRefusedRefreshToken verifies that a refused refresh
// token (401, 403, or 400 with any error code) fails with ErrUnauthenticated
// even when a cached access token is still unexpired, never retries the
// refused token, and fails all concurrent waiters from a single Auth API call.
func TestStaySignedInFromGoRefusedRefreshToken(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Subcase A: Refused on first request for 401, 403, and 400 (with multiple error codes).
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusUnauthorized, "invalid_grant"},
		{http.StatusForbidden, "access_denied"},
		{http.StatusBadRequest, "invalid_grant"},
		{http.StatusBadRequest, "invalid_request"},
		{http.StatusBadRequest, "invalid_client"},
	} {
		authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{status: tc.status, errCode: tc.code, errDesc: "refused"}
		})
		dataSrv := staySignedInFromGoNewData(t)
		client := flyerbase.New(dataSrv.URL, flyerbase.RefreshToken(authSrv.authURL(), staySignedInFromGoRand("rt-refuse")))

		for attempt := range 4 {
			_, err := client.Doc("posts/p1").Get(ctx)
			if !errors.Is(err, flyerbase.ErrUnauthenticated) {
				t.Fatalf("status %d (%s) attempt %d: err=%v, want ErrUnauthenticated", tc.status, tc.code, attempt+1, err)
			}
		}
		if got := authSrv.callCount(); got != 1 {
			t.Fatalf("status %d (%s): refused token retried (%d auth calls, want 1)", tc.status, tc.code, got)
		}
		if got := dataSrv.callCount(); got != 0 {
			t.Fatalf("status %d (%s): Data API received %d requests after refusal, want 0", tc.status, tc.code, got)
		}
	}

	// Subcase B: Refused during proactive refresh while 4s access token is still unexpired.
	var wgB sync.WaitGroup
	errsB := make(chan error, 3)
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusUnauthorized, "invalid_grant"},
		{http.StatusForbidden, "access_denied"},
		{http.StatusBadRequest, "invalid_request"},
	} {
		wgB.Add(1)
		go func(status int, code string) {
			defer wgB.Done()
			at1 := staySignedInFromGoRand("at-still")
			var refuse atomic.Bool
			authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
				if !refuse.Load() {
					return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 4, omitRefresh: true}
				}
				return staySignedInFromGoAuthReply{status: status, errCode: code, errDesc: "revoked"}
			})
			ts := flyerbase.RefreshToken(authSrv.authURL(), staySignedInFromGoRand("rt-revoked"))
			tok, err := ts(ctx)
			fetchedAt := time.Now()
			if err != nil || tok != at1 {
				errsB <- fmt.Errorf("status %d (%s) initial fetch: tok=%q err=%w", status, code, tok, err)
				return
			}
			refuse.Store(true)
			staySignedInFromGoWaitUntil(t, fetchedAt, 2300*time.Millisecond)
			if _, err := ts(ctx); !errors.Is(err, flyerbase.ErrUnauthenticated) {
				errsB <- fmt.Errorf("status %d (%s) refused proactive refresh must fail with ErrUnauthenticated even while old token is unexpired: %w", status, code, err)
				return
			}
			if _, err := ts(ctx); !errors.Is(err, flyerbase.ErrUnauthenticated) {
				errsB <- fmt.Errorf("status %d (%s) subsequent call after proactive refusal: %w, want ErrUnauthenticated", status, code, err)
				return
			}
			if got := authSrv.callCount(); got != 2 {
				errsB <- fmt.Errorf("status %d (%s) proactively refused token retried: %d auth calls, want 2", status, code, got)
			}
		}(tc.status, tc.code)
	}
	wgB.Wait()
	close(errsB)
	for err := range errsB {
		t.Fatal(err)
	}

	// Subcase C: Concurrent callers when refresh is refused -> 1 Auth API call, all fail with ErrUnauthenticated.
	concAuth := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		time.Sleep(50 * time.Millisecond)
		return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant", errDesc: "expired"}
	})
	concTS := flyerbase.RefreshToken(concAuth.authURL(), staySignedInFromGoRand("rt-conc-refuse"))
	const n = 15
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := concTS(ctx)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, flyerbase.ErrUnauthenticated) {
			t.Fatalf("concurrent refusal err=%v, want ErrUnauthenticated", err)
		}
	}
	if _, err := concTS(ctx); !errors.Is(err, flyerbase.ErrUnauthenticated) {
		t.Fatalf("post-concurrent refusal err=%v, want ErrUnauthenticated", err)
	}
	if got := concAuth.callCount(); got != 1 {
		t.Fatalf("concurrent refusal made %d auth calls, want 1", got)
	}
}

// TestStaySignedInFromGoCancellationIsolation checks that canceling either the
// leading request or a waiting request stops it promptly without disturbing
// other callers sharing the same refresh or poisoning future requests.
func TestStaySignedInFromGoCancellationIsolation(t *testing.T) {
	t.Parallel()
	// Subcase A: Leader cancels while follower waits.
	{
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		at := staySignedInFromGoRand("at-leader-cancel")
		rtNext := staySignedInFromGoRand("rt-leader-next")
		authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return staySignedInFromGoAuthReply{accessTok: at, expiresIn: 900, refreshTok: rtNext}
		})
		var rot atomic.Value
		ts := flyerbase.RefreshToken(authSrv.authURL(), staySignedInFromGoRand("rt-leader"), flyerbase.OnRefreshToken(func(s string) {
			rot.Store(s)
		}))

		ctxA, cancelA := context.WithCancel(context.Background())
		errA := make(chan error, 1)
		go func() {
			_, err := ts(ctxA)
			errA <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("leader never reached Auth API")
		}

		ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelB()
		type resB struct {
			tok string
			err error
		}
		gotB := make(chan resB, 1)
		go func() {
			tok, err := ts(ctxB)
			gotB <- resB{tok, err}
		}()
		time.Sleep(40 * time.Millisecond)

		// Cancel leader while Auth API is still blocked.
		cancelA()
		select {
		case err := <-errA:
			if !errors.Is(err, context.Canceled) {
				close(release)
				t.Fatalf("canceled leader got %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("canceled leader did not stop waiting promptly")
		}

		// Now release Auth API: follower must succeed without a second Auth API call.
		close(release)
		select {
		case rb := <-gotB:
			if rb.err != nil || rb.tok != at {
				t.Fatalf("follower after leader cancel: tok=%q err=%v, want %q", rb.tok, rb.err, at)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("follower timed out after Auth API released")
		}
		if got := authSrv.callCount(); got != 1 {
			t.Fatalf("leader cancel caused %d auth calls, want 1", got)
		}
		if v, _ := rot.Load().(string); v != rtNext {
			t.Fatalf("OnRefreshToken after leader cancel got %q, want %q", v, rtNext)
		}
	}

	// Subcase B: Follower cancels while leader waits.
	{
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		at := staySignedInFromGoRand("at-follower-cancel")
		authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return staySignedInFromGoAuthReply{accessTok: at, expiresIn: 900, omitRefresh: true}
		})
		ts := flyerbase.RefreshToken(authSrv.authURL(), staySignedInFromGoRand("rt-follower"))

		ctxA, cancelA := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelA()
		type resA struct {
			tok string
			err error
		}
		gotA := make(chan resA, 1)
		go func() {
			tok, err := ts(ctxA)
			gotA <- resA{tok, err}
		}()
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("leader never reached Auth API")
		}

		ctxB, cancelB := context.WithCancel(context.Background())
		errB := make(chan error, 1)
		go func() {
			_, err := ts(ctxB)
			errB <- err
		}()
		time.Sleep(40 * time.Millisecond)

		cancelB()
		select {
		case err := <-errB:
			if !errors.Is(err, context.Canceled) {
				close(release)
				t.Fatalf("canceled follower got %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("canceled follower did not stop waiting promptly")
		}

		close(release)
		select {
		case ra := <-gotA:
			if ra.err != nil || ra.tok != at {
				t.Fatalf("leader after follower cancel: tok=%q err=%v, want %q", ra.tok, ra.err, at)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("leader timed out after Auth API released")
		}
		if got := authSrv.callCount(); got != 1 {
			t.Fatalf("follower cancel caused %d auth calls, want 1", got)
		}
	}

	// Subcase C: Already-canceled context fails promptly and does not poison later calls.
	{
		at := staySignedInFromGoRand("at-precancel")
		authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{accessTok: at, expiresIn: 900, omitRefresh: true}
		})
		ts := flyerbase.RefreshToken(authSrv.authURL(), staySignedInFromGoRand("rt-precancel"))
		deadCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ts(deadCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled context got %v, want context.Canceled", err)
		}
		liveCtx, liveCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer liveCancel()
		if tok, err := ts(liveCtx); err != nil || tok != at {
			t.Fatalf("live call after canceled call: tok=%q err=%v, want %q", tok, err, at)
		}
	}
}

// TestStaySignedInFromGoNoTokenInErrorsOrLogs checks that no refresh token or
// access token ever appears in any returned error or standard log/slog output,
// including when the Auth API echoes tokens in error bodies or malformed JSON.
func TestStaySignedInFromGoNoTokenInErrorsOrLogs(t *testing.T) {
	var logBuf bytes.Buffer
	oldLogOut := log.Writer()
	oldSlog := slog.Default()
	log.SetOutput(&logBuf)
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		log.SetOutput(oldLogOut)
		slog.SetDefault(oldSlog)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rt1 := staySignedInFromGoRand("SECRET-REFRESH-ONE")
	rt2 := staySignedInFromGoRand("SECRET-REFRESH-TWO")
	at1 := staySignedInFromGoRand("SECRET-ACCESS-ONE")
	at2 := staySignedInFromGoRand("SECRET-ACCESS-TWO")
	secrets := []string{rt1, rt2, at1, at2}

	checkErr := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error, got nil", label)
		}
		msg := err.Error()
		for _, sec := range secrets {
			if strings.Contains(msg, sec) {
				t.Fatalf("%s: error leaked secret token: %q", label, msg)
			}
		}
	}

	// 1. Empty and invalid authURL errors must not contain rt1.
	_, err := flyerbase.RefreshToken("", rt1)(ctx)
	checkErr("empty authURL", err)
	_, err = flyerbase.RefreshToken("://bad-url", rt1)(ctx)
	checkErr("bad authURL", err)

	// 2. Auth API echoes tokens in JSON error_description and plain-text bodies across 401/403/500/503.
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		srv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{
				status:  status,
				errCode: "invalid_grant",
				errDesc: fmt.Sprintf("rejected refresh=%s access=%s", rt1, at1),
			}
		})
		_, err := flyerbase.RefreshToken(srv.authURL(), rt1)(ctx)
		checkErr(fmt.Sprintf("json error %d", status), err)

		plainSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
			return staySignedInFromGoAuthReply{
				status:      status,
				contentType: "text/plain",
				rawBody:     fmt.Sprintf("denied token %s / %s", rt1, at1),
			}
		})
		_, err = flyerbase.RefreshToken(plainSrv.authURL(), rt1)(ctx)
		checkErr(fmt.Sprintf("plain error %d", status), err)
	}

	// 3. Malformed 200 JSON and empty access_token responses containing tokens.
	badJSON := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		return staySignedInFromGoAuthReply{
			status:  http.StatusOK,
			rawBody: fmt.Sprintf(`{"access_token":"%s","refresh_token":"%s"`, at1, rt1),
		}
	})
	_, err = flyerbase.RefreshToken(badJSON.authURL(), rt1)(ctx)
	checkErr("malformed 200 json", err)

	emptyAT := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		return staySignedInFromGoAuthReply{
			status:     http.StatusOK,
			accessTok:  "",
			expiresIn:  900,
			refreshTok: rt2,
		}
	})
	_, err = flyerbase.RefreshToken(emptyAT.authURL(), rt1)(ctx)
	checkErr("empty access_token", err)

	// 4. Redirect whose Location echoes rt1.
	redirSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		return staySignedInFromGoAuthReply{
			status:   http.StatusFound,
			location: "http://127.0.0.1:1/steal?tok=" + rt1,
			rawBody:  "redirecting " + rt1,
		}
	})
	_, err = flyerbase.RefreshToken(redirSrv.authURL(), rt1)(ctx)
	checkErr("redirect with token", err)

	// 5. After rotating rt1 -> rt2 and receiving at1, a later refusal echoes rt2, at1, and at2.
	rotSrv := staySignedInFromGoNewAuth(t, "", func(n int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		if n == 1 {
			return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 1, refreshTok: rt2}
		}
		return staySignedInFromGoAuthReply{
			status:  http.StatusUnauthorized,
			errCode: "invalid_grant",
			errDesc: fmt.Sprintf("rotated %s old %s next %s", rt2, at1, at2),
		}
	})
	tsRot := flyerbase.RefreshToken(rotSrv.authURL(), rt1)
	tok, err := tsRot(ctx)
	started := time.Now()
	if err != nil || tok != at1 {
		t.Fatalf("rotation leak setup failed: tok=%q err=%v", tok, err)
	}
	staySignedInFromGoWaitUntil(t, started, 650*time.Millisecond)
	_, err = tsRot(ctx)
	checkErr("post-rotation refusal", err)

	// 6. Standard log and slog must not contain any token.
	logged := logBuf.String()
	for _, sec := range secrets {
		if strings.Contains(logged, sec) {
			t.Fatalf("standard log/slog leaked secret token: %q", logged)
		}
	}
}

// TestStaySignedInFromGoEmptyAndInvalidInputs verifies that an empty or invalid
// authURL or an empty refresh token returns an error on the first and later
// requests before sending anything to the Auth API or Data API.
func TestStaySignedInFromGoEmptyAndInvalidInputs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, _ staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		return staySignedInFromGoAuthReply{accessTok: staySignedInFromGoRand("at-unused"), expiresIn: 900, omitRefresh: true}
	})
	dataSrv := staySignedInFromGoNewData(t)
	rt := staySignedInFromGoRand("rt-valid")

	cases := []struct {
		name    string
		authURL string
		refresh string
	}{
		{"empty authURL", "", rt},
		{"blank authURL", "   ", rt},
		{"empty refresh", authSrv.authURL(), ""},
		{"blank refresh", authSrv.authURL(), " \t\n "},
		{"both empty", "", ""},
		{"malformed authURL", "://not-a-url", rt},
		{"non-http scheme", "ftp://auth.example.com", rt},
	}

	for _, tc := range cases {
		ts := flyerbase.RefreshToken(tc.authURL, tc.refresh)
		if ts == nil {
			t.Fatalf("%s: RefreshToken returned nil", tc.name)
		}
		client := flyerbase.New(dataSrv.URL, ts)
		for attempt := range 2 {
			_, err := client.Doc("posts/p1").Create(ctx, flyerbase.Data{"k": "v"})
			if err == nil {
				t.Fatalf("%s attempt %d: expected error, got nil", tc.name, attempt+1)
			}
			if tc.refresh != "" && strings.TrimSpace(tc.refresh) != "" && strings.Contains(err.Error(), tc.refresh) {
				t.Fatalf("%s attempt %d: error leaked refresh token: %v", tc.name, attempt+1, err)
			}
		}
	}

	if got := authSrv.callCount(); got != 0 {
		t.Fatalf("invalid inputs contacted Auth API %d times, want 0", got)
	}
	if got := dataSrv.callCount(); got != 0 {
		t.Fatalf("invalid inputs contacted Data API %d times, want 0", got)
	}
}

// TestStaySignedInFromGoBodiesAcrossRefreshes verifies that repeated refreshes
// resend the /v1/token form body cleanly and SDK write operations with bodies
// (Create, Set, Update, Upload) deliver their full payloads intact across
// proactive refreshes, temporary outages, and refresh token rotations.
func TestStaySignedInFromGoBodiesAcrossRefreshes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rt1 := staySignedInFromGoRand("rt-b1")
	rt2 := staySignedInFromGoRand("rt-b2")
	at1 := staySignedInFromGoRand("at-b1")
	at2 := staySignedInFromGoRand("at-b2")
	at3 := staySignedInFromGoRand("at-b3")

	var step atomic.Int32 // 0=at1(2s,rt2), 1=503, 2=at2(1s), 3=at3(900s)
	authSrv := staySignedInFromGoNewAuth(t, "", func(_ int, call staySignedInFromGoAuthCall) staySignedInFromGoAuthReply {
		if call.rawBody == "" || call.grantType != "refresh_token" || call.refreshTok == "" {
			return staySignedInFromGoAuthReply{status: http.StatusBadRequest, errCode: "invalid_request", errDesc: "empty form body"}
		}
		switch step.Load() {
		case 0:
			if call.refreshTok != rt1 {
				return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant"}
			}
			return staySignedInFromGoAuthReply{accessTok: at1, expiresIn: 2, refreshTok: rt2}
		case 1:
			return staySignedInFromGoAuthReply{status: http.StatusServiceUnavailable, errCode: "server_error"}
		case 2:
			if call.refreshTok != rt2 {
				return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant"}
			}
			return staySignedInFromGoAuthReply{accessTok: at2, expiresIn: 1, omitRefresh: true}
		default:
			if call.refreshTok != rt2 {
				return staySignedInFromGoAuthReply{status: http.StatusUnauthorized, errCode: "invalid_grant"}
			}
			return staySignedInFromGoAuthReply{accessTok: at3, expiresIn: 900, omitRefresh: true}
		}
	})
	dataSrv := staySignedInFromGoNewData(t)
	client := flyerbase.New(dataSrv.URL, flyerbase.RefreshToken(authSrv.authURL(), rt1))

	// 1. Initial Create + Upload with at1.
	createPayload := staySignedInFromGoRand("body-create")
	if _, err := client.Doc("notes/n1").Create(ctx, flyerbase.Data{"text": createPayload}); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	t1 := time.Now()
	bin1 := []byte("upload-1-" + staySignedInFromGoRand("bytes"))
	if _, err := client.Bucket("files").Object("a.bin").Upload(ctx, bytes.NewReader(bin1), int64(len(bin1)), "application/octet-stream"); err != nil {
		t.Fatalf("Upload 1 failed: %v", err)
	}

	// 2. Brief 503 outage during proactive refresh of 2s token: Update body must still go through with at1.
	step.Store(1)
	staySignedInFromGoWaitUntil(t, t1, 1200*time.Millisecond)
	updatePayload := staySignedInFromGoRand("body-update-outage")
	if _, err := client.Doc("notes/n1").Update(ctx, flyerbase.Data{"text": updatePayload}); err != nil {
		t.Fatalf("Update during outage failed: %v", err)
	}

	// 3. Auth API recovers -> sends rt2 form body again, gets at2, Set + Upload deliver full bodies.
	step.Store(2)
	setPayload := staySignedInFromGoRand("body-set-at2")
	if _, err := client.Doc("notes/n1").Set(ctx, flyerbase.Data{"text": setPayload}); err != nil {
		t.Fatalf("Set with at2 failed: %v", err)
	}
	t2 := time.Now()
	bin2 := []byte("upload-2-" + staySignedInFromGoRand("bytes"))
	if _, err := client.Bucket("files").Object("b.bin").Upload(ctx, bytes.NewReader(bin2), int64(len(bin2)), "application/octet-stream"); err != nil {
		t.Fatalf("Upload 2 with at2 failed: %v", err)
	}

	// 4. Proactive refresh of at2 -> sends rt2 form body again, gets at3, Update delivers full body.
	step.Store(3)
	staySignedInFromGoWaitUntil(t, t2, 650*time.Millisecond)
	finalPayload := staySignedInFromGoRand("body-update-at3")
	if _, err := client.Doc("notes/n1").Update(ctx, flyerbase.Data{"text": finalPayload}); err != nil {
		t.Fatalf("Update with at3 failed: %v", err)
	}

	dCalls := dataSrv.callList()
	if len(dCalls) != 6 {
		t.Fatalf("expected 6 data/storage calls, got %d", len(dCalls))
	}
	wantAuths := []string{at1, at1, at1, at2, at2, at3}
	wantSubs := []string{createPayload, string(bin1), updatePayload, setPayload, string(bin2), finalPayload}
	for i := range dCalls {
		if dCalls[i].auth != "Bearer "+wantAuths[i] {
			t.Fatalf("call %d auth=%q, want Bearer %s", i+1, dCalls[i].auth, wantAuths[i])
		}
		if !strings.Contains(string(dCalls[i].body), wantSubs[i]) {
			t.Fatalf("call %d body=%q does not contain %q", i+1, string(dCalls[i].body), wantSubs[i])
		}
	}
}
