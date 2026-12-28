package flyerbase

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// RegisterDevice makes a device known to the Messaging API (docs/messaging.md) and
// returns its id, with which Subscribe puts it in a topic and a Message goes to it.
// provider is the push service, "fcm", "apns" or "webpush", and token what that
// has given to the app for this device; for a browser it is the JSON of its push
// subscription. Registering a device again gives the same id.
//
// Whoever has the token can send to the device, so no error has it in it.
func (c *Client) RegisterDevice(ctx context.Context, provider, token string) (string, error) {
	switch {
	case provider == "":
		return "", errors.New("flyerbase: a device needs its push service, the provider")
	case token == "":
		return "", errors.New("flyerbase: a device needs the token that its push service gave it")
	case !utf8.ValidString(provider) || !utf8.ValidString(token):
		return "", errors.New("flyerbase: a device's provider and token have to be UTF-8")
	}
	in := struct {
		Provider string `json:"provider"`
		Token    string `json:"token"`
	}{provider, token}
	var out struct {
		ID string `json:"id"`
	}
	if err := c.once().do(ctx, http.MethodPost, "/v1/messaging/devices", in, nil, &out); err != nil {
		return "", withoutDeviceToken(err, token)
	}
	if out.ID == "" {
		return "", errors.New("flyerbase: the Messaging API's answer has no id for the device")
	}
	return out.ID, nil
}

// UnregisterDevice forgets the device with this id, which RegisterDevice gave. No
// message reaches it any more. If there is no such device, the error is ErrNotFound.
func (c *Client) UnregisterDevice(ctx context.Context, device string) error {
	if device == "" {
		return errNoDevice
	}
	return c.once().do(ctx, http.MethodDelete, "/v1/messaging/devices/"+segment(device), nil, nil, nil)
}

// Subscribe puts the device with this id in a topic, so that it gets the messages to
// that. A topic has 1 to 128 letters, digits, _ and -, and needs nothing but its
// devices. It is no error if the device is in it already.
func (c *Client) Subscribe(ctx context.Context, topic, device string) error {
	return c.topicDevice(ctx, http.MethodPut, topic, device)
}

// Unsubscribe takes the device with this id out of a topic. It is no error if it
// isn't in it.
func (c *Client) Unsubscribe(ctx context.Context, topic, device string) error {
	return c.topicDevice(ctx, http.MethodDelete, topic, device)
}

var errNoDevice = errors.New("flyerbase: want the id of a device, which RegisterDevice gives")

func (c *Client) topicDevice(ctx context.Context, method, topic, device string) error {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	if topic == "" || len(topic) > 128 || strings.ContainsFunc(topic, func(r rune) bool { return !strings.ContainsRune(letters, r) }) {
		return fmt.Errorf("flyerbase: a topic has 1 to 128 letters, digits, _ and -, and %q isn't one", topic)
	}
	if device == "" {
		return errNoDevice
	}
	return c.once().do(ctx, method, "/v1/messaging/topics/"+topic+"/devices/"+segment(device), nil, nil, nil)
}

// segment is s as one segment of a path. A dot or two would lead to another path.
func segment(s string) string {
	if s == "." || s == ".." {
		return strings.ReplaceAll(s, ".", "%2E")
	}
	return url.PathEscape(s)
}

// withoutDeviceToken is err without a device's token, which the API or a proxy can
// have repeated.
func withoutDeviceToken(err error, token string) error {
	hide := func(text string) string {
		for _, secret := range deviceSecrets(token) {
			text = strings.ReplaceAll(text, secret, "***")
		}
		return text
	}
	if e := (*Error)(nil); errors.As(err, &e) {
		refused := *e
		refused.Message, refused.Path = hide(e.Message), hide(e.Path)
		return &refused
	}
	if text := err.Error(); hide(text) != text {
		return errors.New(hide(text))
	}
	return err
}

// deviceSecrets has what of a token nobody else may see, the longest first: the token
// itself and, if it is a browser's subscription, its endpoint and keys, each as it is and as
// JSON and Go quote it.
func deviceSecrets(token string) []string {
	secrets := []string{token, strings.TrimSpace(token)}
	var add func(v any)
	add = func(v any) {
		switch v := v.(type) {
		case string:
			secrets = append(secrets, v)
		case []any:
			for _, one := range v {
				add(one)
			}
		case map[string]any:
			for _, one := range v {
				add(one)
			}
		}
	}
	var subscription map[string]any
	if json.Unmarshal([]byte(token), &subscription) == nil {
		for name, v := range subscription {
			if strings.EqualFold(name, "endpoint") || strings.EqualFold(name, "keys") {
				add(v)
			}
		}
	}
	// Twice, for a quoted text that is quoted once more with the text around it.
	for range 2 {
		for _, s := range slices.Clone(secrets) {
			var plain strings.Builder
			enc := json.NewEncoder(&plain)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(s) // a string always can be
			html, _ := json.Marshal(s)
			for _, quoted := range []string{strings.TrimSpace(plain.String()), string(html), strconv.Quote(s), strconv.QuoteToASCII(s)} {
				quoted = quoted[1 : len(quoted)-1]
				secrets = append(secrets, quoted, strings.ReplaceAll(quoted, "/", `\/`))
			}
		}
		slices.Sort(secrets)
		secrets = slices.Compact(secrets)
	}
	secrets = slices.DeleteFunc(secrets, func(s string) bool { return s == "" })
	slices.SortStableFunc(secrets, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return secrets
}
