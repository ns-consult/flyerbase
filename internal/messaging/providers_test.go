package messaging

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestFCM(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/flyer-base/messages:send" || r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Message map[string]any `json:"message"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, body.Message)
		mu.Unlock()
		errBody := func(code int, status, errorCode string) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"error":{"code":`+strconv.Itoa(code)+`,"status":"`+status+`","message":"x","details":[{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"`+errorCode+`"}]}}`)
		}
		switch body.Message["token"] {
		case "gone":
			errBody(404, "NOT_FOUND", "UNREGISTERED")
		case "bad":
			errBody(400, "INVALID_ARGUMENT", "INVALID_ARGUMENT")
		case "busy":
			errBody(503, "UNAVAILABLE", "UNAVAILABLE")
		default:
			_, _ = io.WriteString(w, `{"name":"projects/flyer-base/messages/1"}`)
		}
	}))
	defer srv.Close()
	p := &FCMProvider{ProjectID: "flyer-base", Endpoint: srv.URL,
		Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token", TokenType: "Bearer"})}
	msg := Message{Notification: &Notification{Title: "Jazz night"}, Data: map[string]string{"flyer": "events/1", "messageId": "spoof"},
		Priority: "high", TTLSeconds: 60, CollapseKey: "flyer-1"}
	if err := p.Send(context.Background(), Delivery{MessageID: "m1", Token: Registration{Token: "ok"}, Message: msg}); err != nil {
		t.Fatal(err)
	}
	m := got[0]
	data := m["data"].(map[string]any)
	android := m["android"].(map[string]any)
	if m["notification"].(map[string]any)["title"] != "Jazz night" || data["flyer"] != "events/1" || data["messageId"] != "m1" ||
		android["priority"] != "HIGH" || android["ttl"] != "60s" || android["collapse_key"] != "flyer-1" {
		t.Fatalf("message %v", m)
	}
	checkErrors(t, p, map[string]string{"gone": "gone", "bad": "permanent", "busy": "retry"})

	if _, err := NewFCMProvider(context.Background(), "", nil); err == nil {
		t.Fatal("no project id should fail")
	}
	if _, err := NewFCMProvider(context.Background(), "p", []byte(`{"type":"authorized_user"}`)); err == nil {
		t.Fatal("a non service account key should fail")
	}
}

func checkErrors(t *testing.T, p Provider, cases map[string]string) {
	t.Helper()
	for token, want := range cases {
		err := p.Send(context.Background(), Delivery{MessageID: "m", Token: Registration{Token: token},
			Message: Message{Notification: &Notification{Title: "t"}}})
		var perm Permanent
		var kind string
		switch {
		case err == nil:
			kind = "ok"
		case errors.Is(err, ErrUnregistered):
			kind = "gone"
		case errors.As(err, &perm):
			kind = "permanent"
		default:
			kind = "retry"
		}
		if kind != want {
			t.Errorf("token %s: %s (%v), want %s", token, kind, err, want)
		}
	}
}

func p8(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestAPNs(t *testing.T) {
	key, pemKey := p8(t)
	parsed, err := ParseAPNsKey(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	okTok := strings.Repeat("ab", 32)
	type req struct {
		headers http.Header
		body    map[string]any
	}
	var mu sync.Mutex
	var reqs []req
	var expireOnce sync.Once
	var jwts []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("APNs needs HTTP/2, got %s", r.Proto)
		}
		jwt := strings.TrimPrefix(r.Header.Get("authorization"), "bearer ")
		verifyAPNsJWT(t, &key.PublicKey, jwt)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, req{r.Header.Clone(), body})
		jwts = append(jwts, jwt)
		mu.Unlock()
		reason := func(code int, why string) {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"reason":"`+why+`"}`)
		}
		switch strings.TrimPrefix(r.URL.Path, "/3/device/") {
		case strings.Repeat("0", 64):
			reason(410, "Unregistered")
		case strings.Repeat("1", 64):
			reason(400, "BadDeviceToken")
		case strings.Repeat("2", 64):
			reason(400, "PayloadEmpty")
		case strings.Repeat("3", 64):
			reason(503, "ServiceUnavailable")
		case strings.Repeat("4", 64):
			expired := false
			expireOnce.Do(func() { expired = true })
			if expired {
				reason(403, "ExpiredProviderToken")
			}
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	p := &APNsProvider{Key: parsed, KeyID: "ABC123DEFG", TeamID: "TEAM123456", Topic: "com.example.flyers",
		Endpoint: srv.URL, Client: srv.Client()}
	msg := Message{Notification: &Notification{Title: "Jazz night", Body: "Friday"}, Data: map[string]string{"flyer": "events/1"},
		TTLSeconds: 60, CollapseKey: "flyer-1"}
	if err := p.Send(context.Background(), Delivery{MessageID: "m1", Token: Registration{Token: okTok}, Message: msg}); err != nil {
		t.Fatal(err)
	}
	r := reqs[0]
	aps := r.body["aps"].(map[string]any)
	alert := aps["alert"].(map[string]any)
	if r.headers.Get("apns-topic") != "com.example.flyers" || r.headers.Get("apns-push-type") != "alert" ||
		r.headers.Get("apns-priority") != "10" || r.headers.Get("apns-collapse-id") != "flyer-1" ||
		r.headers.Get("apns-expiration") == "" || len(r.headers.Get("apns-id")) != 36 ||
		alert["title"] != "Jazz night" || r.body["flyer"] != "events/1" || r.body["messageId"] != "m1" {
		t.Fatalf("request %v %v", r.headers, r.body)
	}
	// Data only is a background push at priority 5.
	if err := p.Send(context.Background(), Delivery{MessageID: "m2", Token: Registration{Token: okTok},
		Message: Message{Data: map[string]string{"sync": "1"}}}); err != nil {
		t.Fatal(err)
	}
	r = reqs[1]
	if r.headers.Get("apns-push-type") != "background" || r.headers.Get("apns-priority") != "5" ||
		r.body["aps"].(map[string]any)["content-available"] != float64(1) {
		t.Fatalf("background %v %v", r.headers, r.body)
	}
	checkErrors(t, p, map[string]string{
		strings.Repeat("0", 64): "gone", strings.Repeat("1", 64): "gone", strings.Repeat("2", 64): "permanent",
		strings.Repeat("3", 64): "retry", strings.Repeat("4", 64): "ok", "not-hex": "gone",
	})
	// The provider token is reused, and signed again after ExpiredProviderToken.
	distinct := map[string]bool{}
	for _, j := range jwts {
		distinct[j] = true
	}
	if len(distinct) != 2 {
		t.Fatalf("%d distinct provider tokens over %d requests, want 2", len(distinct), len(jwts))
	}
}

func TestAPNsTokenRefresh(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Unix(1_800_000_000, 0)
	p := &APNsProvider{Key: key, KeyID: "K", TeamID: "T", now: func() time.Time { return now }}
	a, _ := p.providerToken(false)
	now = now.Add(49 * time.Minute)
	if b, _ := p.providerToken(false); b != a {
		t.Fatal("token refreshed before 50 minutes")
	}
	now = now.Add(2 * time.Minute)
	if c, _ := p.providerToken(false); c == a {
		t.Fatal("token not refreshed after 50 minutes")
	}
	if _, err := ParseAPNsKey([]byte("not pem")); err == nil {
		t.Fatal("bad key should fail")
	}
}

func verifyAPNsJWT(t *testing.T, pub *ecdsa.PublicKey, jwt string) {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Errorf("jwt %q", jwt)
		return
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Errorf("provider token signature does not verify")
	}
	h, _ := base64.RawURLEncoding.DecodeString(parts[0])
	c, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var hdr map[string]string
	var claims map[string]any
	_ = json.Unmarshal(h, &hdr)
	_ = json.Unmarshal(c, &claims)
	if hdr["alg"] != "ES256" || hdr["kid"] != "ABC123DEFG" || claims["iss"] != "TEAM123456" || claims["iat"] == nil {
		t.Errorf("jwt header %v claims %v", hdr, claims)
	}
}
