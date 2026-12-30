// Package topics is named topics for one project env (issue #1231), the
// counterpart of Pub/Sub and Firebase's onMessagePublished. All topics share
// one stream, one subject per topic, that keeps a message for Retention
// whoever has read it. A dispatcher trigger on a topic's subject is one
// subscriber, with its own position, retries, backoff and dead letters.
package topics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// Retention is how long a message is kept, and so how long a subscriber may
// be behind before it misses some. Pub/Sub's default is the same.
const Retention = 7 * 24 * time.Hour

// Limits on a message's attributes, as in Pub/Sub.
const (
	MaxAttributes     = 100
	MaxAttributeKey   = 256
	MaxAttributeValue = 1024
)

// The names that Pub/Sub allows, so that a topic keeps its name.
var namePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~+%-]*$`)

// ValidName checks a topic's name.
func ValidName(name string) error {
	if len(name) < 3 || len(name) > 255 || !namePattern.MatchString(name) {
		return fmt.Errorf("topic name %q: use 3 to 255 letters, digits and -_.~+%%, a letter first", name)
	}
	return nil
}

// Env is one project env's topics.
type Env struct {
	JS           jetstream.JetStream
	Project, Env string
	Replicas     int
}

// Stream is the stream name.
func (e Env) Stream() string { return subject.EnvStream(e.Project, e.Env, "TOPICS") }

// Subject is where a topic's messages are; a trigger filters on it.
func (e Env) Subject(topic string) string { return subject.Topic(e.Project, e.Env, topic) }

// StreamConfig keeps every message for Retention.
func (e Env) StreamConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:     e.Stream(),
		Subjects: []string{fmt.Sprintf("%s.%s.%s.topic.*", subject.Root, e.Project, e.Env)},
		Storage:  jetstream.FileStorage,
		Replicas: max(e.Replicas, 1),
		MaxAge:   Retention,
	}
}

// Ensure creates or updates the stream.
func (e Env) Ensure(ctx context.Context) error {
	_, err := e.JS.CreateOrUpdateStream(ctx, e.StreamConfig())
	return err
}

// Message is what a publisher sends: JSON or Data, or attributes alone.
type Message struct {
	// JSON is a payload that is JSON.
	JSON json.RawMessage `json:"json,omitempty"`
	// Data is a payload of bytes, base64 in JSON.
	Data []byte `json:"data,omitempty"`
	// Attributes are strings beside the payload.
	Attributes map[string]string `json:"attributes,omitempty"`
}

func (m Message) validate() error {
	if len(m.JSON) > 0 && len(m.Data) > 0 {
		return errors.New("set json or data, not both")
	}
	if len(m.JSON) == 0 && len(m.Data) == 0 && len(m.Attributes) == 0 {
		return errors.New("a message needs json, data or attributes")
	}
	if len(m.Attributes) > MaxAttributes {
		return fmt.Errorf("at most %d attributes", MaxAttributes)
	}
	for k, v := range m.Attributes {
		switch {
		case k == "" || len(k) > MaxAttributeKey:
			return fmt.Errorf("an attribute's name has 1 to %d bytes", MaxAttributeKey)
		case len(v) > MaxAttributeValue:
			return fmt.Errorf("attribute %q: at most %d bytes", k, MaxAttributeValue)
		case !utf8.ValidString(k) || !utf8.ValidString(v):
			return errors.New("attributes have to be valid UTF-8")
		}
	}
	return nil
}

// Published is the data of a topic.v1.published event. Message has the names
// of a Pub/Sub message in Firebase, so a function that reads
// event.data.message.json, .attributes or .messageId goes on reading them.
type Published struct {
	Topic   string           `json:"topic"`
	Message PublishedMessage `json:"message"`
}

// PublishedMessage is a Message as subscribers get it.
type PublishedMessage struct {
	Message
	// MessageID is the event's id too, the same at every delivery.
	MessageID   string    `json:"messageId"`
	PublishTime time.Time `json:"publishTime"`
}

// ErrInvalid is a message or topic that can't be published as it is.
var ErrInvalid = errors.New("invalid message")

// Publish adds a message from o to a topic and returns its id once it is
// stored.
func (e Env) Publish(ctx context.Context, topic string, m Message, o event.Origin) (string, error) {
	err := ValidName(topic)
	if err == nil {
		err = m.validate()
	}
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	ev, err := event.New(event.TopicPublished, "topics/"+topic, o, nil)
	if err != nil {
		return "", err
	}
	if ev.Data, err = json.Marshal(Published{Topic: topic, Message: PublishedMessage{Message: m, MessageID: ev.ID, PublishTime: ev.Time}}); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	msg := nats.NewMsg(e.Subject(topic))
	msg.Data = body
	msg.Header.Set(nats.MsgIdHdr, ev.ID)
	if _, err := e.JS.PublishMsg(ctx, msg); err != nil {
		return "", err
	}
	return ev.ID, nil
}
