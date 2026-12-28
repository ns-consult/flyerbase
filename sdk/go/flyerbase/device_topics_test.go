package flyerbase_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// The tests of the roadmap's item put-devices-in-topics-from-go. The Messaging API that they
// talk to, and the stand-in for one, are those of push_message_test.go.

// deviceTopicsCalls are the four calls, with a device and a topic that the API may know.
func deviceTopicsCalls(provider, token, topic, device string) map[string]func(context.Context, *flyerbase.Client) error {
	return map[string]func(context.Context, *flyerbase.Client) error{
		"RegisterDevice": func(ctx context.Context, db *flyerbase.Client) error {
			id, err := db.RegisterDevice(ctx, provider, token)
			if err != nil && id != "" {
				return fmt.Errorf("RegisterDevice returns the id %q beside the error %w", id, err)
			}
			return err
		},
		"Subscribe":        func(ctx context.Context, db *flyerbase.Client) error { return db.Subscribe(ctx, topic, device) },
		"Unsubscribe":      func(ctx context.Context, db *flyerbase.Client) error { return db.Unsubscribe(ctx, topic, device) },
		"UnregisterDevice": func(ctx context.Context, db *flyerbase.Client) error { return db.UnregisterDevice(ctx, device) },
	}
}

// deviceTopicsReach sends a message and says which tokens it reached, sorted.
func deviceTopicsReach(w *pushMessageWorld, m flyerbase.Message) []string {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m.Title = pushMessageText()
	id, err := w.service().SendMessage(ctx, m)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.service().WaitForMessage(ctx, id); err != nil {
		w.t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(w.delivered(id)))
}

func deviceTopicsSame(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s reaches %v, want %v", what, got, want)
	}
}

// A device that is registered and put in a topic gets the topic's messages, until it is taken
// out again or forgotten.
func TestDeviceTopicsReach(t *testing.T) {
	w := newPushMessageWorld(t)
	ctx, db := context.Background(), w.service()
	register := func(db *flyerbase.Client, token string) string {
		t.Helper()
		id, err := db.RegisterDevice(ctx, messaging.FCM, token)
		if err != nil || id != messaging.TokenID(messaging.FCM, token) {
			t.Fatalf("RegisterDevice: %q, %v, want the API's id %q", id, err, messaging.TokenID(messaging.FCM, token))
		}
		return id
	}
	ok := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	one, two := pushMessageWord("one")+`:"<&>\ü`, pushMessageWord("two")
	first, second := register(db, one), register(db, two)
	jazz, blues := "news", "offers" // the two that the rules open
	for range 2 {                   // twice is as good as once
		ok("Subscribe", db.Subscribe(ctx, jazz, first))
		ok("Subscribe", db.Subscribe(ctx, jazz, second))
		ok("Subscribe", db.Subscribe(ctx, blues, second))
		if again := register(db, one); again != first {
			t.Errorf("the same token has the id %s, and had %s", again, first)
		}
		deviceTopicsSame(t, "the first topic", deviceTopicsReach(w, flyerbase.Message{Topic: jazz}), one, two)
		deviceTopicsSame(t, "the second topic", deviceTopicsReach(w, flyerbase.Message{Topic: blues}), two)
	}
	for range 2 {
		ok("Unsubscribe", db.Unsubscribe(ctx, jazz, second))
		deviceTopicsSame(t, "a topic that a device left", deviceTopicsReach(w, flyerbase.Message{Topic: jazz}), one)
		deviceTopicsSame(t, "the topic that it is still in", deviceTopicsReach(w, flyerbase.Message{Topic: blues}), two)
	}
	ok("Unsubscribe from a topic that it never was in", db.Unsubscribe(ctx, pushMessageWord("never"), first))
	ok("UnregisterDevice", db.UnregisterDevice(ctx, second))
	deviceTopicsSame(t, "the topic of a device that is forgotten", deviceTopicsReach(w, flyerbase.Message{Topic: blues}))
	deviceTopicsSame(t, "a topic without it", deviceTopicsReach(w, flyerbase.Message{Topic: jazz}), one)
	if _, err := db.SendMessage(ctx, flyerbase.Message{Device: second, Title: "t"}); !errors.Is(err, flyerbase.ErrNotFound) {
		t.Errorf("a message to a device that is forgotten: %v", err)
	}

	// A device that somebody registers who is signed in is theirs.
	ana := pushMessageWord("ana")
	mine := w.as(caller.Claims{Sub: ana})
	three := pushMessageWord("three")
	third := register(mine, three)
	ok("UnregisterDevice", db.UnregisterDevice(ctx, first))
	deviceTopicsSame(t, "a message to its person", deviceTopicsReach(w, flyerbase.Message{User: ana}), three)
	ok("Subscribe", mine.Subscribe(ctx, "news", third))
	deviceTopicsSame(t, "a public topic", deviceTopicsReach(w, flyerbase.Message{Topic: "news"}), three)
	ok("UnregisterDevice", mine.UnregisterDevice(ctx, third))
	deviceTopicsSame(t, "a message to a person without a device", deviceTopicsReach(w, flyerbase.Message{User: ana}))

	// A browser's token is its subscription, which is JSON itself.
	key := append([]byte{4}, make([]byte, 64)...)
	browser := fmt.Sprintf(`{"endpoint": "https://push.example/%s?a=1&b=<2>", "keys": {"p256dh": %q, "auth": %q}}`, pushMessageWord("b"),
		base64.RawURLEncoding.EncodeToString(key), base64.RawURLEncoding.EncodeToString(make([]byte, 16)))
	id, err := db.RegisterDevice(ctx, messaging.WebPush, browser)
	ok("RegisterDevice of a browser", err)
	reg, err := w.env.Token(ctx, id)
	if err != nil || reg.Provider != messaging.WebPush {
		t.Errorf("the browser is registered as %+v, %v", reg, err)
	}
	if again, err := db.RegisterDevice(ctx, messaging.WebPush, strings.ReplaceAll(browser, " ", "")); err != nil || again != id {
		t.Errorf("the same browser has the id %q, %v, and had %q", again, err, id)
	}
}

// What the rules or the API refuse arrives as from the SDK's other calls.
func TestDeviceTopicsRefused(t *testing.T) {
	w := newPushMessageWorld(t)
	ctx, ana, ben := context.Background(), pushMessageWord("ana"), pushMessageWord("ben")
	mine, theirs, service := w.as(caller.Claims{Sub: ana}), w.as(caller.Claims{Sub: ben}), w.service()
	device, token := w.device(ana, "")
	nobody := flyerbase.New(w.url, flyerbase.StaticToken("%"), flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))

	pushMessageRefusal(t, "a topic that isn't public", mine.Subscribe(ctx, "staff", device), http.StatusForbidden, "denied")
	pushMessageRefusal(t, "somebody else's device in a topic", theirs.Subscribe(ctx, "news", device), http.StatusForbidden, "denied")
	pushMessageRefusal(t, "somebody else's device out of a topic", theirs.Unsubscribe(ctx, "news", device), http.StatusForbidden, "denied")
	pushMessageRefusal(t, "somebody else's device", theirs.UnregisterDevice(ctx, device), http.StatusForbidden, "denied")
	_, err := theirs.RegisterDevice(ctx, messaging.FCM, token)
	pushMessageRefusal(t, "taking over somebody else's device", err, http.StatusForbidden, "denied")
	for name, call := range deviceTopicsCalls(messaging.FCM, token, "news", device) {
		pushMessageRefusal(t, name+" for nobody that the API knows", call(ctx, nobody), http.StatusUnauthorized, "")
	}
	for _, id := range []string{strings.Repeat("0", 32), "not-an-id", "a/b", "ü ?#%2F"} {
		status := http.StatusBadRequest
		if len(id) == 32 {
			status = http.StatusNotFound
		}
		for name, call := range deviceTopicsCalls("", "", "news", id) {
			if name != "RegisterDevice" {
				pushMessageRefusal(t, name+" of the device "+id, call(ctx, service), status, "")
			}
		}
	}
	for _, provider := range []string{"FCM", "pigeon", " fcm"} {
		_, err := service.RegisterDevice(ctx, provider, token)
		pushMessageRefusal(t, "the provider "+provider, err, http.StatusBadRequest, "use fcm, apns or webpush")
	}
	_, err = service.RegisterDevice(ctx, messaging.FCM, strings.Repeat("x", messaging.MaxToken+1))
	pushMessageRefusal(t, "a token that is too long", err, http.StatusBadRequest, "longer")

	// None of this has changed anything.
	deviceTopicsSame(t, "a message to its person", deviceTopicsReach(w, flyerbase.Message{User: ana}), token)
	deviceTopicsSame(t, "a message to the other person", deviceTopicsReach(w, flyerbase.Message{User: ben}))
	if err := mine.UnregisterDevice(ctx, device); err != nil {
		t.Fatal(err)
	}
	pushMessageRefusal(t, "forgetting a device twice", mine.UnregisterDevice(ctx, device), http.StatusNotFound, "")
	pushMessageRefusal(t, "a device that is forgotten", service.Subscribe(ctx, "news", device), http.StatusNotFound, "")
}

// What can't be right never leaves the program.
func TestDeviceTopicsSendsNothing(t *testing.T) {
	api := newPushMessageStub(t, http.StatusOK, `{"id": "d1"}`)
	asked := 0
	db := flyerbase.New(api.url, func(context.Context) (string, error) { asked++; return "", nil })
	nothing := func(what string, err error) {
		t.Helper()
		var refused *flyerbase.Error
		if got := api.since(); err == nil || errors.As(err, &refused) || len(got) != 0 || asked != 0 {
			t.Errorf("%s: %v, after %d requests and %d questions for a token, want an error and none of these", what, err, len(got), asked)
		}
		asked = 0
	}
	ctx := context.Background()
	for what, c := range map[string][4]string{
		"RegisterDevice without a provider": {"", "tok", "t", "d"}, "RegisterDevice without a token": {"fcm", "", "t", "d"}, "RegisterDevice without either": {"", "", "t", "d"},
		"Subscribe without a topic": {"fcm", "tok", "", "d"}, "Subscribe without a device": {"fcm", "tok", "t", ""}, "Subscribe without either": {"fcm", "tok", "", ""},
		"Unsubscribe without a topic": {"fcm", "tok", "", "d"}, "Unsubscribe without a device": {"fcm", "tok", "t", ""}, "Unsubscribe without either": {"fcm", "tok", "", ""},
		"UnregisterDevice without a device": {"fcm", "tok", "t", ""},
	} {
		name, _, _ := strings.Cut(what, " ")
		nothing(what, deviceTopicsCalls(c[0], c[1], c[2], c[3])[name](ctx, db))
	}
	topics := []string{strings.Repeat("a", 129), strings.Repeat("a", 5000), "a b", " a", "a\n", "\na", "a/b", "..", ".", "a.b", "*", ">", "a%2Fb", "ä", "a٣", "\u212a", "a\x00", "/topics/a", "a\xff"}
	for r := range rune(0x250) {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-", r) {
			topics = append(topics, "a"+string(r), string(r)+"a")
		}
	}
	for _, topic := range topics {
		if messaging.ValidTopic(topic) == nil {
			t.Fatalf("the API takes the topic %q", topic)
		}
		nothing(fmt.Sprintf("Subscribe to the topic %q", topic), db.Subscribe(ctx, topic, "d"))
		nothing(fmt.Sprintf("Unsubscribe from the topic %q", topic), db.Unsubscribe(ctx, topic, "d"))
	}
	over, cancel := context.WithCancel(ctx)
	cancel()
	for name, call := range deviceTopicsCalls("fcm", "tok", "t", "d") {
		if err := call(over, db); !errors.Is(err, context.Canceled) || len(api.since()) != 0 {
			t.Errorf("%s of a program that has given up: %v, want context.Canceled and no request", name, err)
		}
		if err := call(ctx, db); err != nil || len(api.since()) != 1 {
			t.Errorf("%s: %v, want one request", name, err)
		}
	}
	for _, topic := range []string{"a", "_", "-", "7", strings.Repeat("Z", 128), "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"} {
		if err := errors.Join(db.Subscribe(ctx, topic, "d"), db.Unsubscribe(ctx, topic, "d")); err != nil || len(api.since()) != 2 {
			t.Errorf("the topic %q: %v, want two requests", topic, err)
		}
	}
}

// Each call is one request, with what the API reads and nothing else.
func TestDeviceTopicsRequests(t *testing.T) {
	ctx, bearer := context.Background(), pushMessageWord("bearer")
	token, topic := " "+pushMessageText()+" \n", pushMessageWord("topic")
	for _, d := range [][2]string{{"0f", "0f"}, {"a/b", "a%2Fb"}, {"a b?c#d", "a%20b%3Fc%23d"}, {"100%", "100%25"}} {
		for name, want := range map[string]string{
			"RegisterDevice":   "POST /base/v1/messaging/devices",
			"Subscribe":        "PUT /base/v1/messaging/topics/" + topic + "/devices/" + d[1],
			"Unsubscribe":      "DELETE /base/v1/messaging/topics/" + topic + "/devices/" + d[1],
			"UnregisterDevice": "DELETE /base/v1/messaging/devices/" + d[1],
		} {
			for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent} {
				if name == "RegisterDevice" && status == http.StatusNoContent {
					continue
				}
				var got []string
				srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					if name == "RegisterDevice" {
						var b map[string]any
						if err := json.Unmarshal(body, &b); err != nil || !maps.Equal(b, map[string]any{"provider": "apns", "token": token}) || r.Header.Get("Content-Type") != "application/json" {
							t.Errorf("RegisterDevice sends %s as %q", body, r.Header.Get("Content-Type"))
						}
					} else if len(body) != 0 {
						t.Errorf("%s sends the body %s", name, body)
					}
					if r.Header.Get("Authorization") != "Bearer "+bearer {
						t.Errorf("%s is authorized by %q", name, r.Header.Get("Authorization"))
					}
					got = append(got, r.Method+" "+r.RequestURI)
					rw.WriteHeader(status)
					if status != http.StatusNoContent {
						_, _ = io.WriteString(rw, `{"id": "`+topic+`", "provider": "apns", "uid": ""}`)
					}
				}))
				program := &pushMessageTransport{}
				db := flyerbase.New(srv.URL+"/base/", flyerbase.StaticToken(bearer), flyerbase.WithHTTPClient(&http.Client{Transport: program}))
				var err error
				if name == "RegisterDevice" {
					var id string
					if id, err = db.RegisterDevice(ctx, "apns", token); id != topic {
						t.Errorf("RegisterDevice returns the id %q, want %q", id, topic)
					}
				} else {
					err = deviceTopicsCalls("", "", topic, d[0])[name](ctx, db)
				}
				srv.Close()
				if err != nil || !slices.Equal(got, []string{want}) || program.open.Load() != 0 {
					t.Errorf("%s, and the API says %d: %v after %q, want %q. %d answers are left open", name, status, err, got, want, program.open.Load())
				}
			}
		}
	}
	// Without an id nobody could go on.
	for _, answer := range []string{`{}`, `{"id": ""}`, ``, `null`, `{"id": 7}`, `<html>`, `{"ID`} {
		api := newPushMessageStub(t, http.StatusCreated, answer)
		if id, err := flyerbase.New(api.url, nil).RegisterDevice(ctx, "fcm", "tok"); err == nil || id != "" {
			t.Errorf("RegisterDevice, and the API answers %q: the id %q, %v, want an error", answer, id, err)
		}
	}
}

// A refusal is an *Error and nothing is asked again, also not somewhere else: whoever gets a
// device's token can send to it.
func TestDeviceTopicsErrors(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		elsewhere++
		_, _ = io.WriteString(rw, `{"id": "x"}`)
	}))
	defer other.Close()
	for _, status := range []int{300, 301, 302, 303, 307, 308, 400, 401, 403, 404, 409, 429, 500, 502, 503} {
		for _, says := range []string{"", pushMessageWord("because")} {
			asked := 0
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				asked++
				if status < 400 {
					rw.Header().Set("Location", other.URL+"/v1/messaging/devices")
				}
				rw.WriteHeader(status)
				if says != "" {
					_, _ = fmt.Fprintf(rw, `{"error": %q}`, says)
				} else {
					_, _ = io.WriteString(rw, "<html>no</html>")
				}
			}))
			for name, call := range deviceTopicsCalls("fcm", "tok-1234", "t", "d") {
				asked = 0
				err := call(ctx, flyerbase.New(srv.URL, nil))
				pushMessageRefusal(t, fmt.Sprintf("%s, and the API says %d %s", name, status, says), err, status, says)
				if asked != 1 || strings.Contains(fmt.Sprint(err), "tok-") {
					t.Errorf("%s, and the API says %d: it is asked %d times, and the error is %v", name, status, asked, err)
				}
			}
			srv.Close()
		}
	}
	// So it is with a program's own http.Client, whatever that does with a redirect. It stays as it is.
	for _, status := range []int{301, 302, 303, 307, 308} {
		srv := httptest.NewServer(http.RedirectHandler(other.URL+"/v1/messaging/devices", status))
		for name, call := range deviceTopicsCalls("fcm", "tok-1234", "t", "d") {
			own, asked := &http.Client{Transport: &pushMessageTransport{}, Timeout: time.Minute}, 0
			pushMessageRefusal(t, fmt.Sprintf("%s with an http.Client of its own, and the API says %d", name, status), call(ctx, flyerbase.New(srv.URL, nil, flyerbase.WithHTTPClient(own))), status, "")
			if own.CheckRedirect != nil {
				t.Fatalf("%s changes the program's own http.Client, which others may use at the same time", name)
			}
			follows := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { asked++; return nil }}
			pushMessageRefusal(t, fmt.Sprintf("%s with an http.Client that follows redirects, and the API says %d", name, status), call(ctx, flyerbase.New(srv.URL, nil, flyerbase.WithHTTPClient(follows))), status, "")
			if follows.CheckRedirect == nil || follows.CheckRedirect(nil, nil) != nil || asked != 1 {
				t.Fatalf("%s asks or changes what the program's own http.Client does with a redirect", name)
			}
		}
		srv.Close()
	}
	if http.DefaultClient.CheckRedirect != nil || http.DefaultClient.Transport != nil {
		t.Error("the calls change http.DefaultClient, which the whole program uses")
	}
	if elsewhere != 0 {
		t.Errorf("%d requests went where a redirect points to", elsewhere)
	}
}

// Without a token for the API nothing is sent, and the error is the TokenSource's own.
func TestDeviceTopicsAsksForAToken(t *testing.T) {
	type who struct{}
	api, ana := newPushMessageStub(t, http.StatusOK, `{"id": "d1"}`), pushMessageWord("ana")
	ctx := context.WithValue(context.Background(), who{}, ana)
	no := errors.New(pushMessageWord("signed out"))
	for name, call := range deviceTopicsCalls("fcm", pushMessageWord("phone"), "t", "d") {
		var asked []any
		say := error(nil)
		db := flyerbase.New(api.url, func(ctx context.Context) (string, error) {
			asked = append(asked, ctx.Value(who{}))
			return "bearer", say
		})
		if err := call(ctx, db); err != nil || !slices.Equal(asked, []any{ana}) || len(api.since()) != 1 {
			t.Errorf("%s asks for a token with the contexts of %v, %v, want one question with the caller's context and one request", name, asked, err)
		}
		asked, say = nil, no
		if err := call(ctx, db); !errors.Is(err, no) || len(asked) != 1 || len(api.since()) != 0 {
			t.Errorf("%s, and there is no token for the API: %v after %d questions, want %v and no request", name, err, len(asked), no)
		}
	}
}

// deviceTopicsHides checks that nothing of an error has one of the secrets in it.
func deviceTopicsHides(t *testing.T, what string, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s succeeds", what)
		return
	}
	said := []string{err.Error(), fmt.Sprintf("%+v %#v %q", err, err, err)}
	for e := err; e != nil; e = errors.Unwrap(e) {
		said = append(said, e.Error(), fmt.Sprintf("%#v", e))
	}
	var refused *flyerbase.Error
	if errors.As(err, &refused) {
		said = append(said, refused.Message, refused.Path)
	}
	for _, s := range secrets {
		if slices.ContainsFunc(said, func(in string) bool { return strings.Contains(in, s) }) {
			t.Errorf("%s: the error %q has %q in it", what, err, s)
		}
	}
}

func TestDeviceTopicsHidesTheToken(t *testing.T) {
	ctx := context.Background()
	word := func() string { return strconv.FormatUint(rand.Uint64()|1<<63, 36) } // nothing says that it is a secret
	quoted := func(s string) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	path, more := word(), word()
	plain, odd := word(), word()+`"\&`+more
	host := word() + ".example"
	point, key, auth := "https://"+host+"/"+path+"?x=1&y=<2>", word(), word()+"_-"+word()
	browser := fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, point, key, auth)
	oddQuoted, _ := json.Marshal(odd)
	for _, c := range []struct {
		provider, token string
		repeats         []string // what the API might say of it
		secrets         []string
	}{
		{"fcm", plain, []string{plain}, []string{plain}},
		{"apns", odd, []string{odd, fmt.Sprintf("%q", odd), string(oddQuoted)}, []string{odd, strings.Trim(fmt.Sprintf("%q", odd), `"`), strings.Trim(string(oddQuoted), `"`)}},
		{"fcm", "é" + plain + "\u2028\t'", []string{"é" + plain + "\u2028\t'", quoted("é" + plain + "\u2028\t'"), fmt.Sprintf("%q", "é"+plain+"\u2028\t'")}, []string{plain}},
		{"webpush", browser, []string{browser, quoted(browser), fmt.Sprintf("%q", browser), point, quoted(point), fmt.Sprintf("%q", point), key, quoted(key), auth, quoted(auth)}, []string{browser, point, path, key, auth}},
	} {
		for _, repeated := range c.repeats {
			for _, status := range []int{400, 401, 403, 404, 500, 503, 307} {
				answer, _ := json.Marshal(map[string]string{"error": "invalid: " + repeated + " and " + repeated + ": no"})
				api := newPushMessageStub(t, status, string(answer))
				_, err := flyerbase.New(api.url, nil).RegisterDevice(ctx, c.provider, c.token)
				what := fmt.Sprintf("RegisterDevice for %s, and the API says %d %s", c.provider, status, answer)
				deviceTopicsHides(t, what, err, c.secrets...)
				pushMessageRefusal(t, what, err, status, "")
			}
		}
		// Nor when there is no answer, or none that makes sense.
		for _, answer := range []string{c.token, `{"id": ` + c.token, `{"id": {"` + plain + `": 1}}`, `{}`} {
			api := newPushMessageStub(t, http.StatusCreated, answer)
			_, err := flyerbase.New(api.url, nil).RegisterDevice(ctx, c.provider, c.token)
			deviceTopicsHides(t, "RegisterDevice, and the API answers "+answer, err, c.secrets...)
		}
		gone := httptest.NewServer(http.NotFoundHandler())
		gone.Close()
		_, err := flyerbase.New(gone.URL, nil).RegisterDevice(ctx, c.provider, c.token)
		deviceTopicsHides(t, "RegisterDevice without an API", err, c.secrets...)
		_, err = flyerbase.New(gone.URL, nil).RegisterDevice(ctx, "", c.token)
		deviceTopicsHides(t, "RegisterDevice without a provider", err, c.secrets...)
	}
	// The Messaging API itself repeats an address that it doesn't take.
	w := newPushMessageWorld(t)
	secret := "ftp://push.example/" + pushMessageWord("secret")
	_, err := w.service().RegisterDevice(ctx, messaging.WebPush, fmt.Sprintf(`{"endpoint":%q,"keys":{}}`, secret))
	deviceTopicsHides(t, "a browser with an odd address", err, secret)
	pushMessageRefusal(t, "a browser with an odd address", err, http.StatusBadRequest, "")
	_, err = w.service().RegisterDevice(ctx, messaging.WebPush, plain)
	deviceTopicsHides(t, "a browser without a subscription", err, plain)
	pushMessageRefusal(t, "a browser without a subscription", err, http.StatusBadRequest, "not a subscription")
}

func TestDeviceTopicsDocs(t *testing.T) {
	TestPushMessageImports(t) // the SDK's files import nothing but the standard library
	page, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	build.Default.CgoEnabled = false // no C is needed to know the types
	fset := gotoken.NewFileSet()
	std := importer.ForCompiler(fset, "source", nil)
	var files []*ast.File
	for _, name := range pushMessageFiles(t) {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	sdk, err := (&types.Config{Importer: std}).Check("github.com/ns-consult/flyerbase/sdk/go/flyerbase", fset, files, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"RegisterDevice": 3, "Subscribe": 3, "Unsubscribe": 3, "UnregisterDevice": 2}
	shown := regexp.MustCompile("(?s)<!--.*?-->").ReplaceAllString(string(page), "")
	for _, m := range regexp.MustCompile("(?ms)^```go\n(.*?)^```").FindAllStringSubmatch(shown, -1) {
		code := m[1]
		if !regexp.MustCompile(`\b(RegisterDevice|Subscribe|Unsubscribe|UnregisterDevice)\(`).MatchString(code) {
			continue
		}
		if !strings.Contains("\n"+code, "\npackage ") { // a few lines, and not a whole program
			imports := "\"context\"\n\"github.com/ns-consult/flyerbase/sdk/go/flyerbase\"\n"
			for _, name := range []string{"errors", "fmt", "log", "os", "strings", "time"} {
				if regexp.MustCompile(`\b` + name + `\.`).MatchString(code) {
					imports += strconv.Quote(name) + "\n"
				}
			}
			code = "package p\nimport (\n" + imports + ")\nfunc f(ctx context.Context, db *flyerbase.Client) {\n" + pushMessageImport.ReplaceAllString(code, "") + "\n}"
		}
		f, err := parser.ParseFile(fset, "example.go", code, 0)
		if err != nil {
			t.Errorf("the example isn't Go: %v\n%s", err, m[1])
			continue
		}
		conf := types.Config{Importer: pushMessageSDK{std, sdk}, Error: func(err error) {
			var e types.Error
			// An example can leave a result alone, and use what another one has made, such as the device.
			if !errors.As(err, &e) || !e.Soft && !strings.HasPrefix(e.Msg, "undefined: ") {
				t.Errorf("the example doesn't compile: %v\n%s", err, m[1])
			}
		}}
		_, _ = conf.Check("p", fset, []*ast.File{f}, nil)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || want[sel.Sel.Name] == 0 {
				return true
			}
			if len(call.Args) != want[sel.Sel.Name] || fmt.Sprint(call.Args[0]) != "ctx" {
				t.Errorf("an example of %s has %d arguments, want %d with ctx first", sel.Sel.Name, len(call.Args), want[sel.Sel.Name])
			}
			delete(want, sel.Sel.Name)
			return true
		})
	}
	if len(want) > 0 {
		t.Errorf("docs/sdk-go.md has no Go example of %v", slices.Sorted(maps.Keys(want)))
	}
}

func TestDeviceTopicsDemo(t *testing.T) {
	w := newPushMessageWorld(t)
	ctx, db := context.Background(), w.service()
	names := map[string]string{"token-of-ana": "Ana's phone", "token-of-ben": "Ben's phone"}
	ids := map[string]string{}
	step := func(call string, err error) {
		t.Helper()
		fmt.Println(call)
		if err != nil {
			t.Fatal(err)
		}
	}
	goal := func(want ...string) {
		t.Helper()
		var got []string
		for _, token := range deviceTopicsReach(w, flyerbase.Message{Topic: "offers"}) {
			got = append(got, names[token])
		}
		fmt.Printf("  a message to the topic offers reaches: %s\n", strings.Join(append(got, map[bool]string{true: "nobody"}[len(got) == 0]), " "))
		if !slices.Equal(got, want) {
			t.Fatalf("it reaches %v, want %v", got, want)
		}
	}
	for _, who := range []string{"ana", "ben"} {
		id, err := db.RegisterDevice(ctx, "fcm", "token-of-"+who)
		step(who+`, err := db.RegisterDevice(ctx, "fcm", tokenOf`+who+`)`, err)
		ids[who] = id
	}
	goal()
	step(`db.Subscribe(ctx, "offers", ana)`, db.Subscribe(ctx, "offers", ids["ana"]))
	step(`db.Subscribe(ctx, "offers", ben)`, db.Subscribe(ctx, "offers", ids["ben"]))
	goal("Ana's phone", "Ben's phone")
	step(`db.Unsubscribe(ctx, "offers", ana)`, db.Unsubscribe(ctx, "offers", ids["ana"]))
	goal("Ben's phone")
	step(`db.UnregisterDevice(ctx, ben)`, db.UnregisterDevice(ctx, ids["ben"]))
	goal()
}
