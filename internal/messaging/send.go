package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Notification is what the device shows.
type Notification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Image string `json:"image,omitempty"`
}

// Message is a send: exactly one of TokenID, Topic and UID picks the
// devices.
type Message struct {
	TokenID string `json:"tokenId,omitempty"`
	Topic   string `json:"topic,omitempty"`
	UID     string `json:"uid,omitempty"`

	Notification *Notification     `json:"notification,omitempty"`
	Data         map[string]string `json:"data,omitempty"`
	// TTLSeconds is how long the provider may hold the message for an
	// offline device; 0 means the provider's default.
	TTLSeconds int `json:"ttlSeconds,omitempty"`
	// Priority is "high" or "normal" (the default).
	Priority string `json:"priority,omitempty"`
	// CollapseKey lets a newer message replace an undelivered older one.
	CollapseKey string `json:"collapseKey,omitempty"`
}

// MaxPayload bounds a message's notification and data, as FCM does.
const MaxPayload = 4096

// Check validates a message.
func (m *Message) Check() error {
	n := 0
	for _, s := range []string{m.TokenID, m.Topic, m.UID} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("%w: set exactly one of tokenId, topic and uid", ErrInvalid)
	}
	if m.Topic != "" {
		if err := ValidTopic(m.Topic); err != nil {
			return err
		}
	}
	if m.Notification == nil && len(m.Data) == 0 {
		return fmt.Errorf("%w: a message needs a notification or data", ErrInvalid)
	}
	if m.Priority != "" && m.Priority != "high" && m.Priority != "normal" {
		return fmt.Errorf("%w: priority must be high or normal", ErrInvalid)
	}
	if m.TTLSeconds < 0 || m.TTLSeconds > 28*24*3600 {
		return fmt.Errorf("%w: ttlSeconds must be between 0 and 28 days", ErrInvalid)
	}
	raw, _ := json.Marshal(struct {
		N *Notification     `json:"n"`
		D map[string]string `json:"d"`
	}{m.Notification, m.Data})
	if len(raw) > MaxPayload {
		return fmt.Errorf("%w: notification and data are larger than %d bytes", ErrInvalid, MaxPayload)
	}
	return nil
}

// Send records a send. Workers deliver it; its receipts carry the
// returned event's id as messageId.
func (e Env) Send(ctx context.Context, m Message, o event.Origin) (string, error) {
	if err := m.Check(); err != nil {
		return "", err
	}
	ev, err := e.publish(ctx, e.SendSubject(), event.MessageSendRequested, o, m)
	if err != nil {
		return "", err
	}
	return ev.ID, nil
}

// Delivery is one message to one device.
type Delivery struct {
	MessageID string
	Token     Registration
	Message   Message
}

// ErrUnregistered is what a provider returns when the device token is no
// longer valid; the worker then unregisters it.
var ErrUnregistered = errors.New("device token is no longer registered")

// Permanent marks a provider error that retrying won't fix, such as a
// malformed message.
type Permanent struct{ Err error }

func (p Permanent) Error() string { return p.Err.Error() }
func (p Permanent) Unwrap() error { return p.Err }

// Provider delivers to one push service.
type Provider interface {
	Send(ctx context.Context, d Delivery) error
}

// Receipt is the data of a delivered or failed event, one per device.
type Receipt struct {
	MessageID string `json:"messageId"`
	TokenID   string `json:"tokenId"`
	Provider  string `json:"provider,omitempty"`
	UID       string `json:"uid,omitempty"`
	Attempts  int    `json:"attempts"`
	Error     string `json:"error,omitempty"`
	// Unregistered is set when the provider said the token is gone and
	// it was removed from the registry.
	Unregistered bool `json:"unregistered,omitempty"`
}

// Worker delivers sends. Several workers share one durable consumer.
type Worker struct {
	Env       Env
	Providers map[string]Provider
	// Concurrency bounds deliveries in flight per message. Default 16.
	Concurrency int
	// Attempts per device for errors that may pass. Default 3.
	Attempts int
	// Backoff between attempts. Default 1s, doubling.
	Backoff time.Duration
}

// Consumer is the durable consumer name workers share.
const Consumer = "messaging-workers"

// Run consumes sends until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	c, err := w.Env.JS.CreateOrUpdateConsumer(ctx, w.Env.MessagesStream(), jetstream.ConsumerConfig{
		Durable:       Consumer,
		FilterSubject: w.Env.SendSubject(),
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       5 * time.Minute,
		MaxDeliver:    5,
	})
	if err != nil {
		return err
	}
	it, err := c.Messages()
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		it.Stop()
	}()
	for {
		m, err := it.Next()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				return ctx.Err()
			}
			return err
		}
		var ev event.Event
		var msg Message
		if err := json.Unmarshal(m.Data(), &ev); err != nil || json.Unmarshal(ev.Data, &msg) != nil {
			slog.Warn("messaging: dropping a send that does not decode", "err", err)
			_ = m.Term()
			continue
		}
		if err := w.Deliver(ctx, ev.ID, msg); err != nil {
			slog.Error("messaging: send", "message", ev.ID, "err", err)
			_ = m.NakWithDelay(10 * time.Second)
			continue
		}
		_ = m.Ack()
	}
}

// Deliver resolves a message's devices and delivers to each, publishing a
// receipt per device. It returns an error only when the devices can't be
// resolved, so the send is retried.
func (w *Worker) Deliver(ctx context.Context, messageID string, m Message) error {
	var ids []string
	var err error
	switch {
	case m.TokenID != "":
		ids = []string{m.TokenID}
	case m.Topic != "":
		ids, err = w.Env.TopicMembers(ctx, m.Topic)
	default:
		ids, err = w.Env.UserTokens(ctx, m.UID)
	}
	if err != nil {
		return err
	}
	conc := w.Concurrency
	if conc <= 0 {
		conc = 16
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			w.deliverOne(ctx, messageID, id, m)
		}()
	}
	wg.Wait()
	return nil
}

func (w *Worker) deliverOne(ctx context.Context, messageID, tokenID string, m Message) {
	o := event.Origin{Source: w.Env.Source, AuthType: event.AuthSystem, AuthID: "flyerbase-messaging", Sensitivity: event.Internal}
	rc := Receipt{MessageID: messageID, TokenID: tokenID}
	reg, err := w.Env.Token(ctx, tokenID)
	if errors.Is(err, ErrNotFound) {
		// Unregistered since it joined a topic or user; nothing to do.
		return
	}
	if err == nil {
		rc.Provider, rc.UID = reg.Provider, reg.UID
		err = w.attempt(ctx, &rc, Delivery{MessageID: messageID, Token: *reg, Message: m})
	}
	typ := event.MessageDelivered
	if err != nil {
		typ = event.MessageFailed
		rc.Error = err.Error()
		if errors.Is(err, ErrUnregistered) {
			if uerr := w.Env.Unregister(ctx, tokenID, o); uerr == nil || errors.Is(uerr, ErrNotFound) {
				rc.Unregistered = true
			}
		}
	}
	if _, err := w.Env.publish(ctx, w.Env.ReceiptSubject(messageID), typ, o, rc); err != nil {
		slog.Error("messaging: receipt", "message", messageID, "token", tokenID, "err", err)
	}
}

func (w *Worker) attempt(ctx context.Context, rc *Receipt, d Delivery) error {
	p := w.Providers[d.Token.Provider]
	if p == nil {
		return fmt.Errorf("no %s provider is configured", d.Token.Provider)
	}
	attempts := w.Attempts
	if attempts <= 0 {
		attempts = 3
	}
	backoff := w.Backoff
	if backoff <= 0 {
		backoff = time.Second
	}
	var err error
	for rc.Attempts < attempts {
		rc.Attempts++
		err = p.Send(ctx, d)
		var perm Permanent
		if err == nil || errors.Is(err, ErrUnregistered) || errors.As(err, &perm) {
			return err
		}
		if rc.Attempts < attempts {
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			backoff *= 2
		}
	}
	return err
}

// Receipts reads a message's receipts so far.
func (e Env) Receipts(ctx context.Context, messageID string) ([]Receipt, error) {
	if !msgIDPattern.MatchString(messageID) {
		return nil, fmt.Errorf("%w: message id %q", ErrInvalid, messageID)
	}
	st, err := e.JS.Stream(ctx, e.MessagesStream())
	if err != nil {
		return nil, err
	}
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(e.ReceiptSubject(messageID)))
	if err != nil {
		return nil, err
	}
	n := info.State.Subjects[e.ReceiptSubject(messageID)]
	if n == 0 {
		return nil, nil
	}
	c, err := e.JS.OrderedConsumer(ctx, e.MessagesStream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{e.ReceiptSubject(messageID)}})
	if err != nil {
		return nil, err
	}
	out := make([]Receipt, 0, n)
	for uint64(len(out)) < n {
		m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			return nil, err
		}
		var ev event.Event
		var rc Receipt
		if err := json.Unmarshal(m.Data(), &ev); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ev.Data, &rc); err != nil {
			return nil, err
		}
		out = append(out, rc)
	}
	return out, nil
}
