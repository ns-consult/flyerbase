package messaging

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// APNs hosts.
const (
	APNsProduction = "https://api.push.apple.com"
	APNsSandbox    = "https://api.sandbox.push.apple.com"
)

// APNsProvider delivers to Apple devices over APNs' HTTP/2 API with
// token-based (.p8 key) authentication.
type APNsProvider struct {
	Key    *ecdsa.PrivateKey
	KeyID  string
	TeamID string
	// Topic is the app's bundle id.
	Topic string
	// Endpoint is APNsProduction (the default) or APNsSandbox.
	Endpoint string
	Client   *http.Client

	mu       sync.Mutex
	jwt      string
	issuedAt time.Time
	now      func() time.Time
}

// ParseAPNsKey reads the .p8 key file Apple issues (PKCS #8 PEM).
func ParseAPNsKey(p8 []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(p8)
	if block == nil {
		return nil, errors.New("apns key: no PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("apns key: %w", err)
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("apns key: not an EC key")
	}
	return ec, nil
}

// providerToken returns the signed JWT. Apple accepts one for an hour and
// throttles refreshing more than every 20 minutes, so it is reused for 50.
func (p *APNsProvider) providerToken(force bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now
	if p.now != nil {
		now = p.now
	}
	if p.jwt != "" && !force && now().Sub(p.issuedAt) < 50*time.Minute {
		return p.jwt, nil
	}
	if p.Key == nil || p.KeyID == "" || p.TeamID == "" {
		return "", errors.New("apns: key, key id and team id are required")
	}
	jwt, err := signES256(p.Key, map[string]string{"alg": "ES256", "kid": p.KeyID},
		map[string]any{"iss": p.TeamID, "iat": now().Unix()})
	if err != nil {
		return "", err
	}
	p.jwt, p.issuedAt = jwt, now()
	return jwt, nil
}

type apnsAlert struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type apnsAps struct {
	Alert            *apnsAlert `json:"alert,omitempty"`
	Sound            string     `json:"sound,omitempty"`
	ContentAvailable int        `json:"content-available,omitempty"`
	MutableContent   int        `json:"mutable-content,omitempty"`
}

// Send implements Provider.
func (p *APNsProvider) Send(ctx context.Context, d Delivery) error {
	if _, err := hex.DecodeString(d.Token.Token); err != nil || len(d.Token.Token) < 64 || len(d.Token.Token) > 200 {
		return fmt.Errorf("%w: apns device token is not hex", ErrUnregistered)
	}
	payload := map[string]any{}
	for k, v := range d.Message.Data {
		payload[k] = v
	}
	payload["messageId"] = d.MessageID
	aps := apnsAps{}
	pushType, priority := "alert", "10"
	if n := d.Message.Notification; n != nil {
		aps.Alert = &apnsAlert{Title: n.Title, Body: n.Body}
		aps.Sound = "default"
		if n.Image != "" {
			// A notification service extension can fetch it.
			aps.MutableContent = 1
			payload["image"] = n.Image
		}
		if n.Link != "" {
			payload["link"] = n.Link
		}
		if d.Message.Priority == "normal" {
			priority = "5"
		}
	} else {
		// Data only: a background push, which Apple requires at priority 5.
		aps.ContentAvailable = 1
		pushType, priority = "background", "5"
	}
	payload["aps"] = aps
	body, err := json.Marshal(payload)
	if err != nil {
		return Permanent{err}
	}
	if len(body) > 4096 {
		return Permanent{fmt.Errorf("%w: apns payload is larger than 4 KiB", ErrInvalid)}
	}
	err = p.post(ctx, d, body, pushType, priority, false)
	if errors.Is(err, errProviderTokenExpired) {
		err = p.post(ctx, d, body, pushType, priority, true)
	}
	return err
}

var errProviderTokenExpired = errors.New("apns: ExpiredProviderToken")

func (p *APNsProvider) post(ctx context.Context, d Delivery, body []byte, pushType, priority string, refresh bool) error {
	jwt, err := p.providerToken(refresh)
	if err != nil {
		return Permanent{err}
	}
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = APNsProduction
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/3/device/"+d.Token.Token, bytes.NewReader(body))
	if err != nil {
		return Permanent{unsent("apns", err)}
	}
	req.Header.Set("authorization", "bearer "+jwt)
	req.Header.Set("apns-topic", p.Topic)
	req.Header.Set("apns-push-type", pushType)
	req.Header.Set("apns-priority", priority)
	req.Header.Set("apns-id", apnsID(d.MessageID))
	if d.Message.TTLSeconds > 0 {
		req.Header.Set("apns-expiration", strconv.FormatInt(time.Now().Unix()+int64(d.Message.TTLSeconds), 10))
	}
	if k := d.Message.CollapseKey; k != "" && len(k) <= 64 {
		req.Header.Set("apns-collapse-id", k)
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return unsent("apns", err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode == http.StatusOK {
		return nil
	}
	var r struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &r)
	msg := fmt.Errorf("apns %d %s", res.StatusCode, r.Reason)
	switch {
	case res.StatusCode == http.StatusGone, r.Reason == "BadDeviceToken", r.Reason == "DeviceTokenNotForTopic", r.Reason == "Unregistered":
		return fmt.Errorf("%w: %w", ErrUnregistered, msg)
	case r.Reason == "ExpiredProviderToken" && !refresh:
		return errProviderTokenExpired
	case res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500:
		return msg
	default:
		return Permanent{msg}
	}
}

// apnsID makes a UUID-shaped apns-id from a message id, so Apple's logs
// can be matched to receipts.
func apnsID(messageID string) string {
	b := []byte(fmt.Sprintf("%032x", []byte(messageID)))[:32]
	return string(b[0:8]) + "-" + string(b[8:12]) + "-" + string(b[12:16]) + "-" + string(b[16:20]) + "-" + string(b[20:32])
}
