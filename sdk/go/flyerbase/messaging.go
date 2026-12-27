package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Message is a push message. Exactly one of User, Topic and Device picks
// who gets it, and it has a title, a text or data.
type Message struct {
	User   string // every device of the user with this uid
	Topic  string // every device that is subscribed to the topic
	Device string // the device with this id

	Title string
	Body  string
	// Data goes to the app with the message.
	Data map[string]string
	// Priority is "high" or "normal". Empty leaves it to the API.
	Priority string
	// TTL is how long the message is worth delivering to a device that is
	// offline, at most 28 days. The API takes whole seconds, so it is
	// rounded up to the next one. 0 leaves it to the push service.
	TTL time.Duration
}

// Receipt says whether one device got a message.
type Receipt struct {
	Device    string // the device's id
	Delivered bool
	Error     string // why the device didn't get it
}

type wireNotification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type wireMessage struct {
	UID          string            `json:"uid,omitempty"`
	Topic        string            `json:"topic,omitempty"`
	TokenID      string            `json:"tokenId,omitempty"`
	Notification *wireNotification `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
	Priority     string            `json:"priority,omitempty"`
	TTLSeconds   int64             `json:"ttlSeconds,omitempty"`
}

func (m Message) wire() (*wireMessage, error) {
	targets := 0
	for _, target := range []string{m.User, m.Topic, m.Device} {
		if target != "" {
			targets++
		}
	}
	if targets != 1 {
		return nil, fmt.Errorf("flyerbase: a message needs exactly one of User, Topic and Device, and this one has %d", targets)
	}
	if m.TTL < 0 {
		return nil, errors.New("flyerbase: a message's TTL can't be negative")
	}
	w := &wireMessage{UID: m.User, Topic: m.Topic, TokenID: m.Device, Data: m.Data, Priority: m.Priority,
		TTLSeconds: int64(m.TTL / time.Second)}
	if m.TTL%time.Second > 0 {
		w.TTLSeconds++
	}
	if m.Title != "" || m.Body != "" {
		w.Notification = &wireNotification{Title: m.Title, Body: m.Body}
	}
	return w, nil
}

// once is the client for a call that is one request: it follows no
// redirect, which would send a message again or not at all. The redirect is
// an *Error then.
func (c *Client) once() *Client {
	one, h := *c, *c.http
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	one.http = &h
	return &one
}

// SendMessage sends a push message through the Messaging API
// (docs/messaging.md) and returns its id, with which MessageReceipts tells
// who got it. The API has accepted the message then, and delivers it after
// that. A message without exactly one target, or with a negative TTL, is
// refused before anything is sent.
func (c *Client) SendMessage(ctx context.Context, m Message) (string, error) {
	w, err := m.wire()
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.once().do(ctx, http.MethodPost, "/v1/messaging/messages", w, nil, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("flyerbase: the Messaging API's answer has no id for the message")
	}
	return out.ID, nil
}

// MessageReceipts returns what became of the message with this id: one
// receipt for each device that it was delivered to or that it couldn't be
// delivered to. A device has none until the API is through with it.
func (c *Client) MessageReceipts(ctx context.Context, id string) ([]Receipt, error) {
	if id == "" {
		return nil, errors.New("flyerbase: a message's receipts need its id")
	}
	var out struct {
		Receipts json.RawMessage `json:"receipts"`
	}
	if err := c.once().do(ctx, http.MethodGet, "/v1/messaging/messages/"+url.PathEscape(id)+"/receipts", nil, nil, &out); err != nil {
		return nil, err
	}
	if out.Receipts == nil {
		return nil, errors.New("flyerbase: the Messaging API's answer has no receipts")
	}
	var list []struct {
		TokenID string `json:"tokenId"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(out.Receipts, &list); err != nil {
		return nil, fmt.Errorf("flyerbase: the Messaging API's receipts: %w", err)
	}
	receipts := make([]Receipt, len(list))
	for i, r := range list {
		receipts[i] = Receipt{Device: r.TokenID, Delivered: r.Error == "", Error: r.Error}
	}
	return receipts, nil
}
