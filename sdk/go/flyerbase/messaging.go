package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Message is a push message. Exactly one of User, Topic and Device picks
// who gets it, and it has a title, a text or data.
type Message struct {
	User   string // every device of the user with this uid
	Topic  string // every device that is subscribed to the topic
	Device string // the device with this id

	Title string
	Body  string
	// Image is the full https address of a picture that the device shows with
	// the title and the text, as far as it can. It needs one of the two.
	Image string
	// Link is the full https address of the page that opens when somebody taps
	// the message, in at most 2,048 bytes. It needs a Title or a Body, and Data
	// can't have a "link" of its own beside it.
	Link string
	// Data goes to the app with the message.
	Data map[string]string
	// Priority is "high" or "normal". Empty leaves it to the API.
	Priority string
	// TTL is how long the message is worth delivering to a device that is
	// offline, at most 28 days. The API takes whole seconds, so it is
	// rounded up to the next one. 0 leaves it to the push service.
	TTL time.Duration
	// CollapseKey names what the message is about, such as score-match-12, in
	// at most 64 bytes. While a message waits for a device that is offline, a
	// newer one with the same key replaces it.
	CollapseKey string
}

// maxCollapseKey is what Apple's push service takes.
const maxCollapseKey = 64

// maxLink is how many bytes of a link the API takes.
const maxLink = 2048

// Receipt says whether one device got a message.
type Receipt struct {
	Device    string // the device's id
	Delivered bool
	Error     string // why the device didn't get it
}

// MessageStatus says how far a message is.
type MessageStatus struct {
	// Receipts are the receipts so far, and all of them once Finished is set.
	Receipts []Receipt
	// Known is whether the API can say if the message is finished. It can't for
	// an id that no message has, nor for a message from before the API kept
	// track, and an older API never can.
	Known bool
	// Finished is whether the API is through with every device.
	Finished bool
	// Devices is how many devices have a receipt, once Finished is set. It is 0
	// if nobody got the message.
	Devices int
}

type wireNotification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Image string `json:"image,omitempty"`
	Link  string `json:"link,omitempty"`
}

type wireMessage struct {
	UID          string            `json:"uid,omitempty"`
	Topic        string            `json:"topic,omitempty"`
	TokenID      string            `json:"tokenId,omitempty"`
	Notification *wireNotification `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
	Priority     string            `json:"priority,omitempty"`
	TTLSeconds   int64             `json:"ttlSeconds,omitempty"`
	CollapseKey  string            `json:"collapseKey,omitempty"`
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
	if m.Image != "" {
		if m.Title == "" && m.Body == "" {
			return nil, errors.New("flyerbase: a message with an Image needs a Title or a Body")
		}
		if err := checkImage(m.Image); err != nil {
			return nil, err
		}
	}
	if err := m.checkLink(); err != nil {
		return nil, err
	}
	if len(m.CollapseKey) > maxCollapseKey {
		return nil, fmt.Errorf("flyerbase: a message's CollapseKey has at most %d bytes, and this one has %d", maxCollapseKey, len(m.CollapseKey))
	}
	w := &wireMessage{UID: m.User, Topic: m.Topic, TokenID: m.Device, Data: m.Data, Priority: m.Priority,
		TTLSeconds: int64(m.TTL / time.Second), CollapseKey: m.CollapseKey}
	if m.TTL%time.Second > 0 {
		w.TTLSeconds++
	}
	if m.Title != "" || m.Body != "" {
		w.Notification = &wireNotification{Title: m.Title, Body: m.Body, Image: m.Image, Link: m.Link}
	}
	return w, nil
}

// checkImage refuses a picture's address that isn't a full https one. A push
// service may take any address, and the device then shows no picture.
func checkImage(address string) error {
	if !fullHTTPS(address) {
		return fmt.Errorf("flyerbase: a message's Image has to be a full https address, and %q isn't one", address)
	}
	return nil
}

// checkLink refuses what the API would refuse about the message's Link.
func (m Message) checkLink() error {
	if m.Link == "" {
		return nil
	}
	if m.Title == "" && m.Body == "" {
		return errors.New("flyerbase: a message with a Link needs a Title or a Body")
	}
	if _, ok := m.Data["link"]; ok {
		return errors.New(`flyerbase: a message has a Link or a "link" in its Data, and not both`)
	}
	if len(m.Link) > maxLink {
		return fmt.Errorf("flyerbase: a message's Link has at most %d bytes, and this one has %d", maxLink, len(m.Link))
	}
	if !utf8.ValidString(m.Link) || !fullHTTPS(m.Link) {
		return fmt.Errorf("flyerbase: a message's Link has to be a full https address, and %q isn't one", m.Link)
	}
	return nil
}

func fullHTTPS(address string) bool {
	u, err := url.Parse(address)
	odd := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && !strings.ContainsFunc(address, odd)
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
// (docs/messaging.md) and returns its id, with which MessageStatus tells who
// got it so far, and WaitForMessage once it is finished. The API has accepted the message then, and delivers it after
// that. A message without exactly one target, with a negative TTL, with an
// Image or a Link that isn't a full https address or has no Title or Body beside
// it, with a Link of more than 2,048 bytes or beside a "link" in its Data, or
// with a CollapseKey of more than 64 bytes is refused before anything is sent.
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
// delivered to. A device has none until the API is through with it;
// MessageStatus says whether more may come.
func (c *Client) MessageReceipts(ctx context.Context, id string) ([]Receipt, error) {
	s, err := c.MessageStatus(ctx, id)
	return s.Receipts, err
}

// MessageStatus returns how far the message with this id is: its receipts so
// far, and whether it is finished.
func (c *Client) MessageStatus(ctx context.Context, id string) (MessageStatus, error) {
	if id == "" {
		return MessageStatus{}, errors.New("flyerbase: a message's receipts need its id")
	}
	var out struct {
		Receipts json.RawMessage `json:"receipts"`
		Finished *bool           `json:"finished"`
		Devices  int             `json:"devices"`
	}
	if err := c.once().do(ctx, http.MethodGet, "/v1/messaging/messages/"+url.PathEscape(id)+"/receipts", nil, nil, &out); err != nil {
		return MessageStatus{}, err
	}
	if out.Receipts == nil {
		return MessageStatus{}, errors.New("flyerbase: the Messaging API's answer has no receipts")
	}
	var list []struct {
		TokenID string `json:"tokenId"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(out.Receipts, &list); err != nil {
		return MessageStatus{}, fmt.Errorf("flyerbase: the Messaging API's receipts: %w", err)
	}
	s := MessageStatus{Receipts: make([]Receipt, len(list)), Known: out.Finished != nil}
	for i, r := range list {
		s.Receipts[i] = Receipt{Device: r.TokenID, Delivered: r.Error == "", Error: r.Error}
	}
	if s.Known && *out.Finished {
		s.Finished, s.Devices = true, out.Devices
	}
	return s, nil
}

// How long WaitForMessage waits before it asks again: a little at first, for
// a message to a few devices, and then longer each time.
const (
	firstMessagePause = 150 * time.Millisecond
	maxMessagePause   = 2 * time.Second
)

// WaitForMessage waits until the message with this id is finished, asking the
// API again and again, and returns its status. If it can't, it returns the
// last status that it saw with the error: at once if the API refuses, or
// can't say whether the message is finished, and ctx's error when ctx ends.
func (c *Client) WaitForMessage(ctx context.Context, id string) (MessageStatus, error) {
	var last MessageStatus
	for pause := firstMessagePause; ; pause = min(pause*3/2, maxMessagePause) {
		s, err := c.MessageStatus(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return last, err
		}
		if s.Finished {
			return s, nil
		}
		if !s.Known {
			return s, fmt.Errorf("flyerbase: the Messaging API can't say whether message %s is finished", id)
		}
		last = s
		t := time.NewTimer(pause)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return last, ctx.Err()
		}
	}
}
