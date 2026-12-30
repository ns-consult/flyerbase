package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/drain"
	"github.com/ns-consult/flyerbase/internal/event"
)

// Notification is what the device shows.
type Notification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Image string `json:"image,omitempty"`
	// Link is the full https address of the page that a tap opens. It needs a
	// title or a body beside it, and no "link" in the message's data, where
	// phones get it.
	Link string `json:"link,omitempty"`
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

// MaxLink bounds a notification's link, in bytes.
const MaxLink = 2048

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
	if err := m.checkLink(); err != nil {
		return err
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

// checkLink refuses a link that no device could open, or that would take the
// place of the message's own data.
func (m *Message) checkLink() error {
	n := m.Notification
	if n == nil || n.Link == "" {
		return nil
	}
	if n.Title == "" && n.Body == "" {
		return fmt.Errorf("%w: a link needs a title or a body", ErrInvalid)
	}
	if _, ok := m.Data["link"]; ok {
		return fmt.Errorf("%w: set the notification's link or a link in data, not both", ErrInvalid)
	}
	if len(n.Link) > MaxLink {
		return fmt.Errorf("%w: link is longer than %d bytes", ErrInvalid, MaxLink)
	}
	u, err := url.Parse(n.Link)
	odd := func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || !utf8.ValidString(n.Link) || strings.ContainsFunc(n.Link, odd) {
		return fmt.Errorf("%w: link must be a full https address", ErrInvalid)
	}
	return nil
}

// Send records a send. Workers deliver it; its receipts and progress carry
// the returned event's id as messageId.
func (e Env) Send(ctx context.Context, m Message, o event.Origin) (string, error) {
	if err := m.Check(); err != nil {
		return "", err
	}
	ev, err := e.newEvent(e.SendSubject(), event.MessageSendRequested, o, m)
	if err != nil {
		return "", err
	}
	// First, that it isn't finished: once the send is there, a worker may be
	// through with it before this call goes on.
	if _, err := e.publish(ctx, e.ProgressSubject(ev.ID), event.MessageProgressed, o, Progress{MessageID: ev.ID}); err != nil {
		return "", err
	}
	if err := e.store(ctx, e.SendSubject(), ev); err != nil {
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

// Progress is the data of a progressed event: whether the workers are through
// with a message.
type Progress struct {
	MessageID string `json:"messageId"`
	Finished  bool   `json:"finished"`
	// Devices is how many devices have a receipt, once Finished is set.
	Devices *int `json:"devices,omitempty"`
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

const (
	// ackWait is how long a send may show no sign of its worker before another
	// worker gets it.
	ackWait = 5 * time.Minute
	// storeWait is how long a worker that is told to stop still takes to store
	// what became of a device.
	storeWait = 5 * time.Second
	// pushWait is how long the push services still have to answer for the
	// devices that a worker is at when it is told to stop. A device whose
	// answer it doesn't wait for gets the message from the next worker again.
	pushWait = 2 * time.Second
	// pullWait is how long NATS may hold a worker's request for the next send,
	// and so how long a worker without one takes to stop.
	pullWait = 250 * time.Millisecond
	// backWait is how long NATS keeps a send that a worker hands back. The
	// others that are told to stop with it have no request open any more by
	// then. They would only hand it back again, and each time uses up one of
	// its maxDeliver.
	backWait = 2 * pullWait
)

// Run consumes sends until ctx ends. It takes no other send then, and hands
// back the one that it isn't through with, so that another worker goes on with
// it soon.
func (w *Worker) Run(ctx context.Context) error {
	c, err := w.Env.JS.CreateOrUpdateConsumer(ctx, w.Env.MessagesStream(), jetstream.ConsumerConfig{
		Durable:       Consumer,
		FilterSubject: w.Env.SendSubject(),
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       ackWait,
		MaxDeliver:    5,
	})
	if err != nil {
		return err
	}
	// The program may end right after this, and NATS has to know by then which
	// send is handed back.
	defer func() { _ = w.Env.JS.Conn().FlushTimeout(storeWait) }()
	for ctx.Err() == nil {
		// One at a time: a send that waits here behind a slow one would be given
		// to another worker as well. And NATS always gets to answer, also once
		// ctx has ended: if it gives this worker a send that nobody sees or hands
		// back, that one lies there for ackWait.
		m, err := c.Next(jetstream.FetchMaxWait(pullWait))
		if errors.Is(err, nats.ErrTimeout) {
			continue
		}
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			_ = m.NakWithDelay(backWait)
			break
		}
		var ev event.Event
		var msg Message
		if err := json.Unmarshal(m.Data(), &ev); err != nil || json.Unmarshal(ev.Data, &msg) != nil {
			slog.WarnContext(ctx, "messaging: dropping a send that does not decode", "err", err)
			_ = m.Term()
			continue
		}
		done := keep(m)
		err = w.Deliver(ctx, ev.ID, msg)
		done()
		if err != nil && ctx.Err() != nil {
			_ = m.NakWithDelay(backWait)
			break
		}
		if err != nil {
			slog.ErrorContext(ctx, "messaging: send", "event", ev.ID, "err", err)
			_ = m.NakWithDelay(10 * time.Second)
			continue
		}
		_ = m.Ack()
	}
	return ctx.Err()
}

// keep tells NATS that a worker is at m until done is called, so that a
// message to many devices isn't given to another worker meanwhile.
func keep(m jetstream.Msg) (done func()) {
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(ackWait / 5)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				_ = m.InProgress()
			case <-stop:
				return
			}
		}
	}()
	return func() { close(stop) }
}

// Deliver resolves a message's devices, delivers to each that has no receipt
// yet, publishing one per device, and then publishes that the message is
// finished. A finished message is left alone. It returns an error when it
// isn't through with the message, so the send is retried: the devices can't be
// resolved, something can't be stored, or ctx ended. Once ctx has ended it
// begins with no other device, and gives those that it is at pushWait more.
func (w *Worker) Deliver(ctx context.Context, messageID string, m Message) error {
	last, seq, err := w.Env.progress(ctx, messageID)
	if err != nil {
		return err
	}
	if last != nil && last.Finished {
		return nil
	}
	before, err := w.Env.Receipts(ctx, messageID)
	if err != nil {
		return err
	}
	through := make(map[string]bool, len(before)) // the devices with a receipt
	for _, rc := range before {
		through[rc.TokenID] = true
	}
	var ids []string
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
	ids = slices.DeleteFunc(ids, func(id string) bool { return through[id] })
	conc := w.Concurrency
	if conc <= 0 {
		conc = 16
	}
	push, cancel := drain.Context(ctx, pushWait)
	defer cancel()
	sem := make(chan struct{}, conc)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		failed error
		left   bool // for the next worker, since ctx has ended
	)
	for _, id := range ids {
		sem <- struct{}{}
		if left = ctx.Err() != nil; left {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			ok, err := w.deliverOne(ctx, push, messageID, id, m)
			mu.Lock()
			defer mu.Unlock()
			if ok {
				through[id] = true
			}
			if failed == nil {
				failed = err
			}
		})
	}
	wg.Wait()
	if failed != nil {
		return failed
	}
	if left {
		return ctx.Err()
	}
	// All devices are through, so nobody has to go on with the message, also if
	// ctx has ended since.
	ctx, stored := context.WithTimeout(context.WithoutCancel(ctx), storeWait)
	defer stored()
	devices := len(through)
	ev, err := w.Env.newEvent(w.Env.ProgressSubject(messageID), event.MessageProgressed, w.origin(), Progress{MessageID: messageID, Finished: true, Devices: &devices})
	if err != nil {
		return err
	}
	// Unless another worker has finished it since.
	return w.Env.store(ctx, w.Env.ProgressSubject(messageID), ev, jetstream.WithExpectLastSequencePerSubject(seq))
}

func (w *Worker) origin() event.Origin {
	return event.Origin{Source: w.Env.Source, AuthType: event.AuthSystem, AuthID: "flyerbase-messaging", Sensitivity: event.Internal}
}

// deliverOne delivers to one device and stores its receipt. It reports
// whether the device has one now: a device that is no longer registered gets
// none, and that is no error. An error means that the device needs another try.
// The push service has until the end of push to answer, and is asked for the
// first time or once more only while ctx goes on.
func (w *Worker) deliverOne(ctx, push context.Context, messageID, tokenID string, m Message) (bool, error) {
	o := w.origin()
	rc := Receipt{MessageID: messageID, TokenID: tokenID}
	reg, err := w.Env.Token(ctx, tokenID)
	switch {
	case errors.Is(err, ErrNotFound):
		// Unregistered since it joined a topic or user; nothing to do.
		return false, nil
	case err == nil:
		rc.Provider, rc.UID = reg.Provider, reg.UID
		err = w.attempt(ctx, push, &rc, Delivery{MessageID: messageID, Token: *reg, Message: m})
		var perm Permanent
		if err != nil && ctx.Err() != nil && !errors.Is(err, ErrUnregistered) && !errors.As(err, &perm) {
			return false, ctx.Err() // told to stop, not through with the device
		}
	case !errors.Is(err, ErrInvalid):
		return false, err // the registry can't be read now
	}
	// What the push service said is stored even if ctx has ended since, or the
	// device would get the message again.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeWait)
	defer cancel()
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
		return false, fmt.Errorf("receipt of %s: %w", tokenID, err)
	}
	return true, nil
}

func (w *Worker) attempt(ctx, push context.Context, rc *Receipt, d Delivery) error {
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
		err = p.Send(push, d)
		var perm Permanent
		if err == nil || errors.Is(err, ErrUnregistered) || errors.As(err, &perm) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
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

// progress reads the last progress of a message and its sequence: nil and 0
// if there is none.
func (e Env) progress(ctx context.Context, messageID string) (*Progress, uint64, error) {
	if !msgIDPattern.MatchString(messageID) {
		return nil, 0, fmt.Errorf("%w: message id %q", ErrInvalid, messageID)
	}
	st, err := e.JS.Stream(ctx, e.MessagesStream())
	if err != nil {
		return nil, 0, err
	}
	m, err := st.GetLastMsgForSubject(ctx, e.ProgressSubject(messageID))
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return nil, 0, err
	}
	var p Progress
	if err := json.Unmarshal(ev.Data, &p); err != nil {
		return nil, 0, err
	}
	return &p, m.Sequence, nil
}

// Status reads a message's progress and its receipts so far. The progress is
// nil if nobody knows it: no message has the id, or it was sent before
// progress was kept, or its receipts have begun to age out. If it says
// finished, every receipt is there.
func (e Env) Status(ctx context.Context, messageID string) (*Progress, []Receipt, error) {
	// The progress first: no receipt follows the event that says finished.
	p, _, err := e.progress(ctx, messageID)
	if err != nil {
		return nil, nil, err
	}
	rcs, err := e.Receipts(ctx, messageID)
	if err != nil {
		return nil, nil, err
	}
	if p != nil && p.Finished {
		devices := map[string]bool{}
		for _, rc := range rcs {
			devices[rc.TokenID] = true
		}
		if p.Devices == nil || len(devices) < *p.Devices {
			p = nil
		}
	}
	return p, rcs, nil
}
