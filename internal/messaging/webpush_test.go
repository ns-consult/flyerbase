package messaging

import (
	"context"
	"crypto/ecdh"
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
	"strings"
	"sync"
	"testing"
	"time"
)

// RFC 8291 Appendix A: the same keys and salt give the same message.
func TestEncryptRFC8291Vector(t *testing.T) {
	d := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	as, err := ecdh.P256().NewPrivateKey(d("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	ua, err := ecdh.P256().NewPublicKey(d("BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := encryptWith([]byte("When I grow up, I want to be a watermelon"), ua, d("BTBZMqHH6r4Tts7J_aSIgg"), as, d("DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	const want = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if got := base64.RawURLEncoding.EncodeToString(out); got != want {
		t.Fatalf("got %s", got)
	}
}

type browser struct {
	token string
	key   *ecdh.PrivateKey
	auth  []byte
}

func newBrowser(t *testing.T, endpoint string) browser {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	var s Subscription
	s.Endpoint = endpoint
	s.Keys.P256dh = base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
	s.Keys.Auth = base64.URLEncoding.EncodeToString(auth) // padded, as some browsers send it
	raw, _ := json.Marshal(s)
	return browser{token: string(raw), key: key, auth: auth}
}

// decrypt is the browser's side of RFC 8291.
func (b browser) decrypt(t *testing.T, body []byte) []byte {
	t.Helper()
	plain, err := DecryptWebPush(b.key, b.auth, body)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// verifyVAPID checks the Authorization header the way a push service does.
func verifyVAPID(t *testing.T, h string, aud string) {
	t.Helper()
	jwt, k, ok := strings.Cut(strings.TrimPrefix(h, "vapid t="), ", k=")
	if !ok {
		t.Fatalf("authorization %q", h)
	}
	pubRaw, _ := base64.RawURLEncoding.DecodeString(k)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubRaw)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatalf("VAPID signature does not verify")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(raw, &claims)
	if claims.Aud != aud || claims.Sub != "mailto:ops@example.com" || claims.Exp < time.Now().Unix() {
		t.Fatalf("claims %+v", claims)
	}
}

func TestWebPush(t *testing.T) {
	type got struct {
		path    string
		headers http.Header
		body    []byte
	}
	var mu sync.Mutex
	var reqs []got
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, got{r.URL.Path, r.Header.Clone(), b})
		mu.Unlock()
		switch r.URL.Path {
		case "/gone":
			w.WriteHeader(http.StatusGone)
		case "/bad":
			w.WriteHeader(http.StatusBadRequest)
		case "/busy":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	vk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	raw, _ := vk.Bytes()
	key, err := ParseVAPIDKey(base64.RawURLEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	p := &WebPushProvider{Key: key, Subject: "mailto:ops@example.com", AllowHTTP: true}
	ok := newBrowser(t, srv.URL+"/ok")
	msg := Message{Notification: &Notification{Title: "Jazz night"}, Data: map[string]string{"flyer": "events/1"},
		Priority: "high", TTLSeconds: 60, CollapseKey: "flyer-1"}
	if err := p.Send(context.Background(), Delivery{MessageID: "m1", Token: Registration{Provider: WebPush, Token: ok.token}, Message: msg}); err != nil {
		t.Fatal(err)
	}
	r := reqs[0]
	verifyVAPID(t, r.headers.Get("Authorization"), srv.URL)
	if r.headers.Get("Content-Encoding") != "aes128gcm" || r.headers.Get("TTL") != "60" || r.headers.Get("Urgency") != "high" ||
		len(r.headers.Get("Topic")) != 32 {
		t.Fatalf("headers %v", r.headers)
	}
	var pl payload
	if err := json.Unmarshal(ok.decrypt(t, r.body), &pl); err != nil || pl.MessageID != "m1" ||
		pl.Notification.Title != "Jazz night" || pl.Data["flyer"] != "events/1" {
		t.Fatalf("payload %+v %v", pl, err)
	}

	for path, check := range map[string]func(error) bool{
		"/gone": func(err error) bool { return errors.Is(err, ErrUnregistered) },
		"/bad":  func(err error) bool { var p Permanent; return errors.As(err, &p) },
		"/busy": func(err error) bool {
			var p Permanent
			return err != nil && !errors.As(err, &p) && !errors.Is(err, ErrUnregistered)
		},
	} {
		b := newBrowser(t, srv.URL+path)
		if err := p.Send(context.Background(), Delivery{MessageID: "m", Token: Registration{Token: b.token}, Message: msg}); !check(err) {
			t.Errorf("%s: %v", path, err)
		}
	}
	strict := &WebPushProvider{Key: key, Subject: "mailto:ops@example.com"}
	var perm Permanent
	if err := strict.Send(context.Background(), Delivery{Token: Registration{Token: ok.token}, Message: msg}); !errors.As(err, &perm) {
		t.Fatalf("http endpoint without AllowHTTP: %v", err)
	}
	if _, _, _, err := ParseSubscription(`{"endpoint":"https://x"}`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("subscription without keys: %v", err)
	}
}

// The worker delivers through Web Push end to end, and a browser that
// unsubscribed (410) leaves the registry.
func TestWorkerWebPush(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	bodies := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies[r.URL.Path] = b
		mu.Unlock()
		if r.URL.Path == "/left" {
			w.WriteHeader(http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	vk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	w := &Worker{Env: e, Providers: map[string]Provider{WebPush: &WebPushProvider{Key: vk, Subject: "mailto:ops@example.com", AllowHTTP: true}}}
	go func() { _ = w.Run(ctx) }()

	stay, left := newBrowser(t, srv.URL+"/stay"), newBrowser(t, srv.URL+"/left")
	rs, err := e.Register(ctx, WebPush, stay.token, "erin", origin)
	if err != nil {
		t.Fatal(err)
	}
	// The same subscription with other formatting is the same device.
	var anyJSON map[string]any
	_ = json.Unmarshal([]byte(stay.token), &anyJSON)
	pretty, _ := json.MarshalIndent(anyJSON, "", "  ")
	if again, err := e.Register(ctx, WebPush, string(pretty), "erin", origin); err != nil || again.ID != rs.ID {
		t.Fatalf("reformatted subscription: %+v %v", again, err)
	}
	rl, _ := e.Register(ctx, WebPush, left.token, "erin", origin)
	id, err := e.Send(ctx, Message{UID: "erin", Notification: &Notification{Title: "hello"}}, origin)
	if err != nil {
		t.Fatal(err)
	}
	rcs := waitReceipts(t, e, id, 2)
	for _, rc := range rcs {
		switch rc.TokenID {
		case rs.ID:
			if rc.Error != "" {
				t.Errorf("stay: %+v", rc)
			}
		case rl.ID:
			if !rc.Unregistered {
				t.Errorf("left: %+v", rc)
			}
		}
	}
	mu.Lock()
	body := bodies["/stay"]
	mu.Unlock()
	var pl payload
	if err := json.Unmarshal(stay.decrypt(t, body), &pl); err != nil || pl.MessageID != id || pl.Notification.Title != "hello" {
		t.Fatalf("payload %+v %v", pl, err)
	}
	if ids, _ := e.UserTokens(ctx, "erin"); len(ids) != 1 || ids[0] != rs.ID {
		t.Fatalf("erin's devices: %v", ids)
	}
}

func TestParseVAPIDKeyPEM(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sec1, _ := x509.MarshalECPrivateKey(key)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	for name, s := range map[string]string{
		// openssl ecparam -genkey prints the parameters first.
		"sec1":  "-----BEGIN EC PARAMETERS-----\nBggqhkjOPQMBBw==\n-----END EC PARAMETERS-----\n" + string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1})),
		"pkcs8": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})),
	} {
		got, err := ParseVAPIDKey(s)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !got.Equal(key) {
			t.Fatalf("%s: different key", name)
		}
	}
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(p384)
	if _, err := ParseVAPIDKey(string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))); err == nil {
		t.Fatal("P-384 key accepted")
	}
}
