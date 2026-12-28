package messaging

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Subscription is a browser's push subscription, the Web Push token.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// ParseSubscription reads and checks a Web Push token.
func ParseSubscription(token string) (*Subscription, []byte, []byte, error) {
	var s Subscription
	if err := json.Unmarshal([]byte(token), &s); err != nil {
		return nil, nil, nil, fmt.Errorf("%w: web push token is not a subscription: %w", ErrInvalid, err)
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
		return nil, nil, nil, fmt.Errorf("%w: web push endpoint %q", ErrInvalid, s.Endpoint)
	}
	pub, err1 := b64(s.Keys.P256dh)
	auth, err2 := b64(s.Keys.Auth)
	if err1 != nil || err2 != nil || len(pub) != 65 || len(auth) != 16 {
		return nil, nil, nil, fmt.Errorf("%w: web push keys", ErrInvalid)
	}
	return &s, pub, auth, nil
}

// b64 decodes base64url with or without padding, as browsers vary.
func b64(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// WebPushProvider delivers to browsers: the payload encrypted per RFC 8291
// (aes128gcm, RFC 8188) and the request signed with VAPID (RFC 8292).
type WebPushProvider struct {
	// Key is the VAPID key pair; browsers subscribe with its public key.
	Key *ecdsa.PrivateKey
	// Subject is a contact for push services, mailto: or https:.
	Subject string
	Client  *http.Client
	// AllowHTTP permits http endpoints, for tests only.
	AllowHTTP bool
}

// ParseVAPIDKey reads a VAPID private key: the base64url P-256 scalar, as
// web push libraries print it.
func ParseVAPIDKey(s string) (*ecdsa.PrivateKey, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "-----BEGIN") {
		return parsePEMKey(s)
	}
	raw, err := b64(s)
	if err != nil {
		return nil, fmt.Errorf("vapid key: %w", err)
	}
	return ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
}

// PublicKey is the VAPID public key in the form browsers pass to
// pushManager.subscribe as applicationServerKey.
func (p *WebPushProvider) PublicKey() string {
	pub, _ := p.Key.PublicKey.Bytes()
	return base64.RawURLEncoding.EncodeToString(pub)
}

// payload is what the service worker receives as the push event's data.
type payload struct {
	MessageID    string            `json:"messageId"`
	Notification *Notification     `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
}

// Send implements Provider.
func (p *WebPushProvider) Send(ctx context.Context, d Delivery) error {
	sub, uaPub, auth, err := ParseSubscription(d.Token.Token)
	if err != nil {
		return Permanent{err}
	}
	endpoint, _ := url.Parse(sub.Endpoint)
	if endpoint.Scheme != "https" && !p.AllowHTTP {
		return Permanent{fmt.Errorf("%w: web push endpoint must be https", ErrInvalid)}
	}
	plain, err := json.Marshal(payload{MessageID: d.MessageID, Notification: d.Message.Notification, Data: d.Message.Data})
	if err != nil {
		return Permanent{err}
	}
	body, err := encrypt(plain, uaPub, auth, rand.Reader)
	if err != nil {
		return Permanent{err}
	}
	jwt, err := p.vapid(endpoint)
	if err != nil {
		return Permanent{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return Permanent{unsent("web push", err)}
	}
	ttl := d.Message.TTLSeconds
	if ttl == 0 {
		ttl = 4 * 7 * 24 * 3600
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(ttl))
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+p.PublicKey())
	if d.Message.Priority == "high" {
		req.Header.Set("Urgency", "high")
	} else {
		req.Header.Set("Urgency", "normal")
	}
	if k := d.Message.CollapseKey; k != "" {
		// Topic is at most 32 base64url characters.
		sum := sha256.Sum256([]byte(k))
		req.Header.Set("Topic", base64.RawURLEncoding.EncodeToString(sum[:24]))
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return unsent("web push", err)
	}
	defer func() { _ = res.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
	return httpResult("web push", res.StatusCode, msg, func(code int) bool {
		return code == http.StatusNotFound || code == http.StatusGone
	})
}

// unsent says why a request to a provider got no answer, without its address:
// that has the device's token in it, and the error ends up in a receipt.
func unsent(name string, err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		err = u.Err
	}
	return fmt.Errorf("%s: %w", name, err)
}

// httpResult maps a provider's HTTP status: 2xx is delivered, gone(code)
// unregisters the token, 429 and 5xx may pass, other 4xx are permanent.
func httpResult(name string, code int, body []byte, gone func(int) bool) error {
	switch {
	case code >= 200 && code < 300:
		return nil
	case gone(code):
		return fmt.Errorf("%w: %s %d %s", ErrUnregistered, name, code, bytes.TrimSpace(body))
	case code == http.StatusTooManyRequests || code >= 500:
		return fmt.Errorf("%s %d %s", name, code, bytes.TrimSpace(body))
	default:
		return Permanent{fmt.Errorf("%s %d %s", name, code, bytes.TrimSpace(body))}
	}
}

// vapid signs the JWT for an endpoint's origin, valid for 12 hours.
func (p *WebPushProvider) vapid(endpoint *url.URL) (string, error) {
	if p.Key == nil || p.Subject == "" {
		return "", errors.New("web push: VAPID key and subject are required")
	}
	return signES256(p.Key, map[string]string{"typ": "JWT", "alg": "ES256"}, map[string]any{
		"aud": endpoint.Scheme + "://" + endpoint.Host,
		"exp": time.Now().Add(12 * time.Hour).Unix(),
		"sub": p.Subject,
	})
}

// signES256 makes a compact JWS with an ES256 signature (r || s).
func signES256(key *ecdsa.PrivateKey, header map[string]string, claims map[string]any) (string, error) {
	h, _ := json.Marshal(header)
	c, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// recordSize is the aes128gcm record size; a push payload is one record.
const recordSize = 4096

// encrypt encrypts plaintext for a subscription per RFC 8291: an ephemeral
// ECDH key with the browser's key, mixed with its auth secret, keys one
// aes128gcm record (RFC 8188) whose header carries the ephemeral key.
func encrypt(plain, uaPub, auth []byte, random io.Reader) ([]byte, error) {
	if len(plain)+1+16+86 > recordSize {
		return nil, fmt.Errorf("%w: payload too large for web push", ErrInvalid)
	}
	curve := ecdh.P256()
	ua, err := curve.NewPublicKey(uaPub)
	if err != nil {
		return nil, fmt.Errorf("%w: browser key: %w", ErrInvalid, err)
	}
	as, err := curve.GenerateKey(random)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(random, salt); err != nil {
		return nil, err
	}
	return encryptWith(plain, ua, auth, as, salt)
}

// encryptWith is encrypt with a given ephemeral key and salt.
func encryptWith(plain []byte, ua *ecdh.PublicKey, auth []byte, as *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	uaPub := ua.Bytes()
	asPub := as.PublicKey().Bytes()
	secret, err := as.ECDH(ua)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := deriveKeys(secret, auth, uaPub, asPub, salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	header := make([]byte, 0, 16+4+1+len(asPub))
	header = append(header, salt...)
	header = binary.BigEndian.AppendUint32(header, recordSize)
	header = append(header, byte(len(asPub)))
	header = append(header, asPub...)
	// The last (only) record ends with the 0x02 delimiter.
	record := append(append([]byte{}, plain...), 0x02)
	return gcm.Seal(header, nonce, record, nil), nil
}

// parsePEMKey reads a P-256 key in PEM, SEC 1 ("EC PRIVATE KEY", what
// `openssl ecparam -genkey` prints) or PKCS #8.
func parsePEMKey(s string) (*ecdsa.PrivateKey, error) {
	var block *pem.Block
	rest := []byte(s)
	for {
		if block, rest = pem.Decode(rest); block == nil {
			return nil, errors.New("vapid key: no private key in PEM")
		}
		if strings.HasSuffix(block.Type, "PRIVATE KEY") {
			break
		}
	}
	var key any
	var err error
	if block.Type == "EC PRIVATE KEY" {
		key, err = x509.ParseECPrivateKey(block.Bytes)
	} else {
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	}
	if err != nil {
		return nil, fmt.Errorf("vapid key: %w", err)
	}
	k, ok := key.(*ecdsa.PrivateKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, errors.New("vapid key: not a P-256 key")
	}
	return k, nil
}

// DecryptWebPush is the browser's side of RFC 8291: it opens a payload
// encrypted for the subscription with private key ua and secret auth. It is
// for tests and fake push services.
func DecryptWebPush(ua *ecdh.PrivateKey, auth, body []byte) ([]byte, error) {
	if len(body) < 86 || binary.BigEndian.Uint32(body[16:20]) != recordSize || body[20] != 65 {
		return nil, errors.New("webpush: bad aes128gcm header")
	}
	salt, asPub, ct := body[:16], body[21:86], body[86:]
	as, err := ecdh.P256().NewPublicKey(asPub)
	if err != nil {
		return nil, err
	}
	secret, err := ua.ECDH(as)
	if err != nil {
		return nil, err
	}
	cek, nonce, err := deriveKeys(secret, auth, ua.PublicKey().Bytes(), asPub, salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("webpush: decrypt: %w", err)
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		return nil, errors.New("webpush: missing last-record delimiter")
	}
	return plain[:len(plain)-1], nil
}

// deriveKeys is RFC 8291 section 3.4 and RFC 8188 section 2.2.
func deriveKeys(secret, auth, uaPub, asPub, salt []byte) (cek, nonce []byte, err error) {
	info := append(append([]byte("WebPush: info\x00"), uaPub...), asPub...)
	ikm, err := hkdf.Key(sha256.New, secret, auth, string(info), 32)
	if err != nil {
		return nil, nil, err
	}
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, nil, err
	}
	if cek, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16); err != nil {
		return nil, nil, err
	}
	nonce, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	return cek, nonce, err
}
