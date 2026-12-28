// Package messaging is the Flyerbase Messaging API (issue #164): a device
// token registry, topics, sends as events, and fan-out workers that deliver
// through push provider adapters and record a receipt per device.
//
// The registry lives on the env's messaging stream, FB_{P}_{E}_MESSAGING,
// with one subject per token, per user's token and per topic membership.
// The last message on a subject is its state; unregistering and
// unsubscribing publish tombstones. Sends and receipts go on a second
// stream, FB_{P}_{E}_MESSAGES, which workers consume.
package messaging

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Providers Flyerbase delivers through.
const (
	FCM     = "fcm"
	APNs    = "apns"
	WebPush = "webpush"
)

// Errors.
var (
	ErrInvalid  = errors.New("invalid")
	ErrNotFound = errors.New("not found")
)

var (
	topicPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	idPattern    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	msgIDPattern = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)
)

// validID checks a token id before it goes into a subject.
func validID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%w: device id %q", ErrInvalid, id)
	}
	return nil
}

// MaxToken bounds a device token; a Web Push subscription is a small JSON
// document.
const MaxToken = 4096

// Registration is a registered device token.
type Registration struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Token    string `json:"token"`
	// UID is the user the device belongs to, if signed in.
	UID string `json:"uid,omitempty"`
	// Removed marks a tombstone.
	Removed bool `json:"removed,omitempty"`
}

// Membership is a token's membership of a topic, or of a user's devices.
type Membership struct {
	TokenID string `json:"tokenId"`
	Topic   string `json:"topic,omitempty"`
	UID     string `json:"uid,omitempty"`
	Removed bool   `json:"removed,omitempty"`
}

// Env is one project env's messaging.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
	// Source is the CloudEvents source of events the env publishes, such
	// as receipts.
	Source string
}

// TokenID is a token's registry id: a hash of its provider and value, so
// registering a token twice is the same registration.
func TokenID(provider, token string) string {
	sum := sha256.Sum256([]byte(provider + "\x00" + token))
	return hex.EncodeToString(sum[:16])
}

func (e Env) root() string {
	return fmt.Sprintf("%s.%s.%s", subject.Root, e.Project, e.Env)
}

// RegistryStream is the registry's stream name.
func (e Env) RegistryStream() string { return subject.EnvStream(e.Project, e.Env, "MESSAGING") }

// MessagesStream is the stream of sends, receipts and progress.
func (e Env) MessagesStream() string { return subject.EnvStream(e.Project, e.Env, "MESSAGES") }

func (e Env) tokenSubject(id string) string { return e.root() + ".messaging.token." + id }

func (e Env) userSubject(uid, id string) string {
	return e.root() + ".messaging.user." + subject.Escape(uid) + "." + id
}

func (e Env) topicSubject(topic, id string) string {
	return e.root() + ".messaging.topic." + topic + "." + id
}

// SendSubject is where sends are published.
func (e Env) SendSubject() string { return e.root() + ".messages.send" }

// ReceiptSubject is where a message's receipts are published.
func (e Env) ReceiptSubject(messageID string) string {
	return e.root() + ".messages.receipt." + messageID
}

// ProgressSubject is where it is published whether a message is finished. The
// last event counts.
func (e Env) ProgressSubject(messageID string) string {
	return e.root() + ".messages.progress." + messageID
}

// Ensure creates or updates both streams.
func (e Env) Ensure(ctx context.Context) error {
	for _, cfg := range e.streamConfigs() {
		if _, err := e.JS.CreateOrUpdateStream(ctx, cfg); err != nil {
			return err
		}
	}
	return nil
}

// Create creates missing streams and leaves existing ones.
func (e Env) Create(ctx context.Context) error {
	for _, cfg := range e.streamConfigs() {
		if _, err := e.JS.CreateStream(ctx, cfg); err != nil && !errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			return err
		}
	}
	return nil
}

func (e Env) streamConfigs() []jetstream.StreamConfig {
	return []jetstream.StreamConfig{{
		Name:              e.RegistryStream(),
		Subjects:          []string{e.root() + ".messaging.>"},
		Storage:           jetstream.FileStorage,
		Replicas:          max(e.Replicas, 1),
		MaxMsgsPerSubject: 1,
	}, {
		Name:       e.MessagesStream(),
		Subjects:   []string{e.root() + ".messages.>"},
		Storage:    jetstream.FileStorage,
		Replicas:   max(e.Replicas, 1),
		MaxAge:     7 * 24 * time.Hour,
		Duplicates: 10 * time.Minute,
	}}
}

func (e Env) publish(ctx context.Context, subj, typ string, o event.Origin, data any) (*event.Event, error) {
	ev, err := e.newEvent(subj, typ, o, data)
	if err != nil {
		return nil, err
	}
	if err := e.store(ctx, subj, ev); err != nil {
		return nil, err
	}
	return ev, nil
}

func (e Env) newEvent(subj, typ string, o event.Origin, data any) (*event.Event, error) {
	return event.New(typ, strings.TrimPrefix(subj, e.root()+"."), o, data)
}

func (e Env) store(ctx context.Context, subj string, ev *event.Event, opts ...jetstream.PublishOpt) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	msg := nats.NewMsg(subj)
	msg.Data = body
	msg.Header.Set(nats.MsgIdHdr, ev.ID)
	_, err = e.JS.PublishMsg(ctx, msg, opts...)
	return err
}

func decodeLast[T any](ctx context.Context, e Env, subj string) (*T, error) {
	st, err := e.JS.Stream(ctx, e.RegistryStream())
	if err != nil {
		return nil, err
	}
	return lastOf[T](ctx, st, subj)
}

func lastOf[T any](ctx context.Context, st jetstream.Stream, subj string) (*T, error) {
	m, err := st.GetLastMsgForSubject(ctx, subj)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var ev event.Event
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		return nil, err
	}
	var v T
	if err := json.Unmarshal(ev.Data, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// Register records a device token, for a user if uid is set. Registering
// it again for another user moves it.
func (e Env) Register(ctx context.Context, provider, token, uid string, o event.Origin) (*Registration, error) {
	switch provider {
	case FCM, APNs, WebPush:
	default:
		return nil, fmt.Errorf("%w: provider %q: use fcm, apns or webpush", ErrInvalid, provider)
	}
	if token == "" || len(token) > MaxToken {
		return nil, fmt.Errorf("%w: token is empty or longer than %d bytes", ErrInvalid, MaxToken)
	}
	if len(uid) > 128 {
		return nil, fmt.Errorf("%w: uid is too long", ErrInvalid)
	}
	if provider == WebPush {
		// The subscription in one form, so the same browser has one id.
		sub, _, _, err := ParseSubscription(token)
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(sub)
		token = string(raw)
	}
	r := &Registration{ID: TokenID(provider, token), Provider: provider, Token: token, UID: uid}
	prev, err := e.Token(ctx, r.ID)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return nil, err
	case prev.UID == uid:
		return r, nil
	case prev.UID != "":
		if err := e.unlinkUser(ctx, prev, o); err != nil {
			return nil, err
		}
	}
	if _, err := e.publish(ctx, e.tokenSubject(r.ID), event.TokenRegistered, o, r); err != nil {
		return nil, err
	}
	if uid != "" {
		if _, err := e.publish(ctx, e.userSubject(uid, r.ID), event.TokenRegistered, o, Membership{TokenID: r.ID, UID: uid}); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (e Env) unlinkUser(ctx context.Context, r *Registration, o event.Origin) error {
	_, err := e.publish(ctx, e.userSubject(r.UID, r.ID), event.TokenUnregistered, o, Membership{TokenID: r.ID, UID: r.UID, Removed: true})
	return err
}

// Token reads a registration; tombstones read as ErrNotFound.
func (e Env) Token(ctx context.Context, id string) (*Registration, error) {
	if err := validID(id); err != nil {
		return nil, err
	}
	r, err := decodeLast[Registration](ctx, e, e.tokenSubject(id))
	if err != nil {
		return nil, err
	}
	if r.Removed {
		return nil, ErrNotFound
	}
	return r, nil
}

// Unregister removes a token and its user link. Topic memberships of a
// removed token are skipped at send time.
func (e Env) Unregister(ctx context.Context, id string, o event.Origin) error {
	r, err := e.Token(ctx, id)
	if err != nil {
		return err
	}
	if r.UID != "" {
		if err := e.unlinkUser(ctx, r, o); err != nil {
			return err
		}
	}
	_, err = e.publish(ctx, e.tokenSubject(id), event.TokenUnregistered, o, Registration{ID: id, Provider: r.Provider, Removed: true})
	return err
}

// ValidTopic checks a topic name.
func ValidTopic(topic string) error {
	if !topicPattern.MatchString(topic) {
		return fmt.Errorf("%w: topic %q: use 1 to 128 letters, digits, _ and -", ErrInvalid, topic)
	}
	return nil
}

// Subscribe adds a registered token to a topic.
func (e Env) Subscribe(ctx context.Context, topic, tokenID string, o event.Origin) error {
	if err := ValidTopic(topic); err != nil {
		return err
	}
	if _, err := e.Token(ctx, tokenID); err != nil {
		return err
	}
	_, err := e.publish(ctx, e.topicSubject(topic, tokenID), event.TopicSubscribed, o, Membership{TokenID: tokenID, Topic: topic})
	return err
}

// Unsubscribe removes a token from a topic.
func (e Env) Unsubscribe(ctx context.Context, topic, tokenID string, o event.Origin) error {
	if err := ValidTopic(topic); err != nil {
		return err
	}
	if err := validID(tokenID); err != nil {
		return err
	}
	_, err := e.publish(ctx, e.topicSubject(topic, tokenID), event.TopicUnsubscribed, o, Membership{TokenID: tokenID, Topic: topic, Removed: true})
	return err
}

// members lists the token ids whose last message under prefix.* is not a
// tombstone.
func (e Env) members(ctx context.Context, filter string) ([]string, error) {
	st, err := e.JS.Stream(ctx, e.RegistryStream())
	if err != nil {
		return nil, err
	}
	info, err := st.Info(ctx, jetstream.WithSubjectFilter(filter))
	if err != nil {
		return nil, err
	}
	if len(info.State.Subjects) == 0 {
		return nil, nil
	}
	c, err := e.JS.OrderedConsumer(ctx, e.RegistryStream(), jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter}, DeliverPolicy: jetstream.DeliverLastPerSubjectPolicy})
	if err != nil {
		return nil, err
	}
	var ids []string
	for {
		m, err := c.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			return nil, err
		}
		var ev event.Event
		var mb Membership
		if err := json.Unmarshal(m.Data(), &ev); err == nil && json.Unmarshal(ev.Data, &mb) == nil && !mb.Removed {
			ids = append(ids, mb.TokenID)
		}
		md, err := m.Metadata()
		if err != nil {
			return nil, err
		}
		if md.NumPending == 0 {
			return ids, nil
		}
	}
}

// TopicMembers lists the token ids subscribed to a topic.
func (e Env) TopicMembers(ctx context.Context, topic string) ([]string, error) {
	if err := ValidTopic(topic); err != nil {
		return nil, err
	}
	return e.members(ctx, e.topicSubject(topic, "*"))
}

// UserTokens lists the token ids registered for a user.
func (e Env) UserTokens(ctx context.Context, uid string) ([]string, error) {
	if uid == "" {
		return nil, fmt.Errorf("%w: empty uid", ErrInvalid)
	}
	return e.members(ctx, e.userSubject(uid, "*"))
}
