package flyerbase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// TopicMessage is a message for everybody who subscribes to a topic. It has
// Data or Bytes, or Attributes alone.
type TopicMessage struct {
	// Data is a payload that becomes JSON, as encoding/json writes it.
	Data any
	// Bytes is a payload that isn't JSON.
	Bytes []byte
	// Attributes are strings beside the payload: at most 100, with names of
	// up to 256 bytes and values of up to 1024.
	Attributes map[string]string
}

type wireTopicMessage struct {
	JSON       json.RawMessage   `json:"json,omitempty"`
	Data       []byte            `json:"data,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Publish publishes a message to a topic (docs/functions.md) and returns its
// id once it is stored. Each Function that subscribes to the topic gets it.
// The message is sent once, whatever becomes of the answer: a program that
// publishes again after a lost answer may have published twice.
func (c *Client) Publish(ctx context.Context, topic string, m TopicMessage) (string, error) {
	if topic == "" {
		return "", errors.New("flyerbase: a message needs the name of its topic")
	}
	// These could lead to another path on the way, even escaped.
	if topic == "." || topic == ".." || strings.ContainsAny(topic, `/\`) {
		return "", fmt.Errorf("flyerbase: %q can't be the name of a topic", topic)
	}
	if m.Data != nil && len(m.Bytes) > 0 {
		return "", errors.New("flyerbase: a message has Data or Bytes, not both")
	}
	if m.Data == nil && len(m.Bytes) == 0 && len(m.Attributes) == 0 {
		return "", errors.New("flyerbase: a message needs Data, Bytes or Attributes")
	}
	w := wireTopicMessage{Data: m.Bytes, Attributes: m.Attributes}
	var err error
	if m.Data != nil {
		if w.JSON, err = json.Marshal(m.Data); err != nil {
			return "", fmt.Errorf("flyerbase: a message's Data doesn't become JSON: %w", err)
		}
	}
	body, err := json.Marshal(w)
	if err != nil {
		return "", fmt.Errorf("flyerbase: a message doesn't become JSON: %w", err)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.once().do(ctx, http.MethodPost, "/v1/topics/"+url.PathEscape(topic)+"/messages", json.RawMessage(body), nil, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("flyerbase: the Data API's answer has no id for the message")
	}
	return out.ID, nil
}
