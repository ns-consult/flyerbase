package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// FCMScope is the OAuth scope of the FCM HTTP v1 API.
const FCMScope = "https://www.googleapis.com/auth/firebase.messaging"

// FCMProvider delivers to Android (and other FCM) devices through the FCM
// HTTP v1 API, authenticated as a Google service account.
type FCMProvider struct {
	// ProjectID is the Firebase project the app's tokens belong to.
	ProjectID string
	Tokens    oauth2.TokenSource
	Client    *http.Client
	// Endpoint replaces https://fcm.googleapis.com, for tests.
	Endpoint string
}

// NewFCMProvider authenticates with a service account key, or with
// Application Default Credentials (Workload Identity on GKE) when
// credentialsJSON is empty.
func NewFCMProvider(ctx context.Context, projectID string, credentialsJSON []byte) (*FCMProvider, error) {
	if projectID == "" {
		return nil, fmt.Errorf("fcm: project id is required")
	}
	var creds *google.Credentials
	var err error
	if len(credentialsJSON) > 0 {
		creds, err = google.CredentialsFromJSONWithType(ctx, credentialsJSON, google.ServiceAccount, FCMScope)
	} else {
		creds, err = google.FindDefaultCredentials(ctx, FCMScope)
	}
	if err != nil {
		return nil, fmt.Errorf("fcm credentials: %w", err)
	}
	return &FCMProvider{ProjectID: projectID, Tokens: creds.TokenSource}, nil
}

type fcmAndroid struct {
	Priority    string `json:"priority,omitempty"`
	TTL         string `json:"ttl,omitempty"`
	CollapseKey string `json:"collapse_key,omitempty"`
}

// fcmWebpush is what FCM passes on to browsers only: the page that a tap opens.
type fcmWebpush struct {
	Options struct {
		Link string `json:"link"`
	} `json:"fcm_options"`
}

type fcmMessage struct {
	Token        string            `json:"token"`
	Notification *Notification     `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
	Android      *fcmAndroid       `json:"android,omitempty"`
	Webpush      *fcmWebpush       `json:"webpush,omitempty"`
}

type fcmError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		Details []struct {
			Type      string `json:"@type"`
			ErrorCode string `json:"errorCode"`
		} `json:"details"`
	} `json:"error"`
}

// Send implements Provider.
func (p *FCMProvider) Send(ctx context.Context, d Delivery) error {
	data := make(map[string]string, len(d.Message.Data)+1)
	for k, v := range d.Message.Data {
		data[k] = v
	}
	data["messageId"] = d.MessageID
	m := fcmMessage{Token: d.Token.Token, Notification: d.Message.Notification, Data: data}
	if n := d.Message.Notification; n != nil && n.Link != "" {
		// FCM refuses a field it doesn't know in the notification. The message is
		// shared with the other devices, so this one gets a copy.
		plain := *n
		plain.Link = ""
		m.Notification = &plain
		data["link"] = n.Link // for apps
		m.Webpush = &fcmWebpush{}
		m.Webpush.Options.Link = n.Link
	}
	a := fcmAndroid{CollapseKey: d.Message.CollapseKey}
	if d.Message.Priority == "high" {
		a.Priority = "HIGH"
	}
	if d.Message.TTLSeconds > 0 {
		a.TTL = strconv.Itoa(d.Message.TTLSeconds) + "s"
	}
	if a != (fcmAndroid{}) {
		m.Android = &a
	}
	body, err := json.Marshal(map[string]any{"message": m})
	if err != nil {
		return Permanent{err}
	}
	tok, err := p.Tokens.Token()
	if err != nil {
		return fmt.Errorf("fcm token: %w", err)
	}
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = "https://fcm.googleapis.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint+"/v1/projects/"+p.ProjectID+"/messages:send", bytes.NewReader(body))
	if err != nil {
		return Permanent{err}
	}
	req.Header.Set("Content-Type", "application/json")
	tok.SetAuthHeader(req)
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return unsent("fcm", err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode/100 == 2 {
		return nil
	}
	var fe fcmError
	_ = json.Unmarshal(raw, &fe)
	code := fe.Error.Status
	for _, det := range fe.Error.Details {
		if det.ErrorCode != "" {
			code = det.ErrorCode
		}
	}
	msg := fmt.Errorf("fcm %d %s: %s", res.StatusCode, code, fe.Error.Message)
	switch code {
	case "UNREGISTERED", "SENDER_ID_MISMATCH":
		return fmt.Errorf("%w: %w", ErrUnregistered, msg)
	case "QUOTA_EXCEEDED", "UNAVAILABLE", "INTERNAL":
		return msg
	}
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		return msg
	}
	return Permanent{msg}
}
