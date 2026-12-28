package messaging

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"golang.org/x/oauth2"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// linkPush is a stand-in for the three push services, with a device at each. It keeps the bodies as they came.
type linkPush struct {
	t         *testing.T
	providers map[string]Provider
	browser   browser
	apple     string // the token of the device at APNs

	mu   sync.Mutex
	got  map[string][]byte // provider -> the last body, that of a browser as it reads it
	came int
}

func linkWord(prefix string) string { return fmt.Sprintf("%s-%08x", prefix, rand.Uint32()) }

func newLinkPush(t *testing.T) *linkPush {
	t.Helper()
	p := &linkPush{t: t, apple: strings.Repeat("ab", 28) + fmt.Sprintf("%08x", rand.Uint32()), got: map[string][]byte{}}
	keep := func(provider string) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			p.mu.Lock()
			defer p.mu.Unlock()
			if provider == WebPush {
				b = p.browser.decrypt(t, b)
			}
			p.got[provider] = b
			p.came++
			_, _ = io.WriteString(rw, `{"name":"projects/x/messages/1"}`)
		}
	}
	google, web := httptest.NewServer(keep(FCM)), httptest.NewServer(keep(WebPush))
	apple := httptest.NewUnstartedServer(keep(APNs))
	apple.EnableHTTP2 = true
	apple.StartTLS()
	t.Cleanup(func() { google.Close(); web.Close(); apple.Close() })
	p.browser = newBrowser(t, web.URL+"/"+linkWord("sub"))
	key, _ := p8(t)
	vapid, err := ecdsa.GenerateKey(elliptic.P256(), crand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p.providers = map[string]Provider{
		FCM:     &FCMProvider{ProjectID: "x", Endpoint: google.URL, Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "t"})},
		APNs:    &APNsProvider{Key: key, KeyID: "ABC123DEFG", TeamID: "TEAM123456", Topic: "com.example.app", Endpoint: apple.URL, Client: apple.Client()},
		WebPush: &WebPushProvider{Key: vapid, Subject: "mailto:ops@example.com", AllowHTTP: true},
	}
	return p
}

func (p *linkPush) token(provider string) string {
	return map[string]string{FCM: "phone", APNs: p.apple, WebPush: p.browser.token}[provider]
}

// send gives a message, as the API's JSON, to each provider and returns what the devices' services got.
func (p *linkPush) send(id, message string) map[string]string {
	p.t.Helper()
	var m Message
	dec := json.NewDecoder(strings.NewReader(message))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		p.t.Fatalf("the message %s: %v", message, err)
	}
	if err := m.Check(); err != nil {
		p.t.Errorf("the message %.300s: %v", message, err)
	}
	before, _ := json.Marshal(m)
	out := map[string]string{}
	for name, provider := range p.providers {
		if err := provider.Send(context.Background(), Delivery{MessageID: id, Token: Registration{Provider: name, Token: p.token(name)}, Message: m}); err != nil {
			p.t.Errorf("%s: %.300s: %v", name, message, err)
		}
		p.mu.Lock()
		out[name] = string(p.got[name])
		p.mu.Unlock()
	}
	if after, _ := json.Marshal(m); !bytes.Equal(before, after) {
		p.t.Errorf("sending changed the message for the other devices: %s\nwas %s", after, before)
	}
	return out
}

func linkJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSpace(b.String())
}

func linkSame(t *testing.T, what, got string, want map[string]any) {
	t.Helper()
	var g, w any
	_ = json.Unmarshal([]byte(linkJSON(want)), &w)
	if err := json.Unmarshal([]byte(got), &g); err != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n%.1200s\nwant\n%.1200s", what, got, linkJSON(want))
	}
}

// linkAddresses are full https addresses, each to arrive letter by letter.
func linkAddresses() []string {
	name := linkWord("event")
	host := linkWord("Site") + ".example"
	return []string{
		"HTTPS://" + host + "/" + name,
		"Https://example.com/" + name,
		"https://example.com/events/" + name,
		"https://" + host,
		"https://" + host + "?" + name,
		"https://" + host + fmt.Sprintf(":%d/", 1+rand.IntN(65535)) + "A%2Fb/../" + name + "?w=600&h=%20300&sig=a+b/c==#top",
		"https://" + host + "//" + name + "/?next=http://other.example/<&>'\"\\",
		"https://192.0.2.7/" + name,
		"https://[2001:db8::7]:443/" + name,
		"https://bücher.example/Köln/Nächte-🎷/" + name + "?für=ü#ß",
		"https://" + host + "/" + strings.Repeat("x", 2048-len("https://"+host+"/")),
	}
}

// Each device gets the link where it looks for it, and all else as before.
func TestMessageLinkArrives(t *testing.T) {
	p := newLinkPush(t)
	for i, link := range linkAddresses() {
		title, body, image, k, v := linkWord("Title <&>"), linkWord("body"), "https://cdn.example/"+linkWord("pic"), linkWord("key"), linkWord("value")
		id := linkWord("m")
		id = strings.ReplaceAll(id, "-", "")
		shown, alert := map[string]any{"title": title}, map[string]any{"title": title}
		if i%2 == 1 {
			shown = map[string]any{"body": body, "image": image}
			alert = map[string]any{"body": body}
		}
		data := map[string]any{k: v, "Link": "L", "links": v}
		if i%3 == 2 {
			data = nil
		}
		asked := map[string]any{"link": link}
		for name, value := range shown {
			asked[name] = value
		}
		target := []string{"uid", "topic", "tokenId"}[i%3]
		message := map[string]any{target: "alice", "notification": asked, "priority": "high", "ttlSeconds": 60}
		android := map[string]any{"priority": "HIGH", "ttl": "60s"}
		if i%4 > 1 {
			message = map[string]any{target: "alice", "notification": asked, "collapseKey": k}
			android = map[string]any{"collapse_key": k}
		}
		if data != nil {
			message["data"] = data
		}
		got := p.send(id, linkJSON(message))
		with := func(more map[string]any) map[string]any {
			for name, value := range data {
				more[name] = value
			}
			return more
		}
		linkSame(t, "FCM gets", got[FCM], map[string]any{"message": map[string]any{"token": "phone", "notification": shown, "data": with(map[string]any{"messageId": id, "link": link}),
			"android": android, "webpush": map[string]any{"fcm_options": map[string]any{"link": link}}}})
		aps := map[string]any{"alert": alert, "sound": "default"}
		apple := with(map[string]any{"messageId": id, "link": link, "aps": aps})
		if shown["image"] != nil {
			aps["mutable-content"], apple["image"] = 1, image
		}
		linkSame(t, "APNs gets", got[APNs], apple)
		browser := map[string]any{"messageId": id, "notification": asked}
		if data != nil {
			browser["data"] = data
		}
		linkSame(t, "a browser gets", got[WebPush], browser)
	}
}

// A message without a link is the same for every device, byte for byte.
func TestMessageLinkNone(t *testing.T) {
	p := newLinkPush(t)
	a := linkWord("a")
	for _, c := range []struct {
		message, fcm, apns, web string
	}{
		{`{"uid":"u","notification":{"title":"` + a + ` <&>","body":"b","image":"https://cdn.example/a?x=1&y=2"},"data":{"z":"1","link":"/own","a":"` + a + `"},"collapseKey":"c"}`,
			`{"message":{"token":"phone","notification":{"title":"` + a + ` \u003c\u0026\u003e","body":"b","image":"https://cdn.example/a?x=1\u0026y=2"},"data":{"a":"` + a + `","link":"/own","messageId":"m1","z":"1"},"android":{"collapse_key":"c"}}}`,
			`{"a":"` + a + `","aps":{"alert":{"title":"` + a + ` \u003c\u0026\u003e","body":"b"},"sound":"default","mutable-content":1},"image":"https://cdn.example/a?x=1\u0026y=2","link":"/own","messageId":"m1","z":"1"}`,
			`{"messageId":"m1","notification":{"title":"` + a + ` \u003c\u0026\u003e","body":"b","image":"https://cdn.example/a?x=1\u0026y=2"},"data":{"a":"` + a + `","link":"/own","z":"1"}}`},
		{`{"uid":"u","notification":{"body":"` + a + `"}}`,
			`{"message":{"token":"phone","notification":{"body":"` + a + `"},"data":{"messageId":"m1"}}}`,
			`{"aps":{"alert":{"body":"` + a + `"},"sound":"default"},"messageId":"m1"}`,
			`{"messageId":"m1","notification":{"body":"` + a + `"}}`},
		{`{"topic":"news","data":{"link":"` + a + `"}}`,
			`{"message":{"token":"phone","data":{"link":"` + a + `","messageId":"m1"}}}`,
			`{"aps":{"content-available":1},"link":"` + a + `","messageId":"m1"}`,
			`{"messageId":"m1","data":{"link":"` + a + `"}}`},
	} {
		got := p.send("m1", c.message)
		for name, want := range map[string]string{FCM: c.fcm, APNs: c.apns, WebPush: c.web} {
			if got[name] != want {
				t.Errorf("%s: %s\ngets %s\nwant %s", name, c.message, got[name], want)
			}
		}
	}
	// One without a link in it is as one that has an empty one.
	with, without := p.send("m1", `{"uid":"u","notification":{"title":"t","link":""},"data":{"link":"x"}}`), p.send("m1", `{"uid":"u","notification":{"title":"t"},"data":{"link":"x"}}`)
	if !reflect.DeepEqual(with, without) {
		t.Errorf("an empty link: %q\nwant what a message without one is: %q", with, without)
	}
}

// linkWorld is the whole Messaging API with a worker and a device of alice's at each push service.
func linkWorld(t *testing.T) (Env, *linkPush, func(message string) (int, map[string]any)) {
	t.Helper()
	e, p := setup(t), newLinkPush(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = (&Worker{Env: e, Providers: p.providers, Backoff: time.Millisecond}).Run(ctx)
	}()
	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&API{Env: e, Rules: rules.New(rs), Source: "//test/messaging", TrustPayloadHeader: true}).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.Close(); cancel(); <-done })
	for name := range p.providers {
		if _, err := e.Register(ctx, name, p.token(name), "alice", origin); err != nil {
			t.Fatal(err)
		}
	}
	claims, _ := json.Marshal(caller.Claims{Sub: "notifier", Kind: "workload"})
	return e, p, func(message string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messaging/messages", strings.NewReader(message))
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(claims))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
}

// linkWait waits until every device has a receipt, and gives what they got.
func linkWait(t *testing.T, e Env, p *linkPush, id string) map[string]string {
	t.Helper()
	for _, r := range waitReceipts(t, e, id, 3) {
		if r.Error != "" {
			t.Errorf("a device didn't get message %s: %+v", id, r)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]string{}
	for name, b := range p.got {
		if !strings.Contains(string(b), id) {
			t.Errorf("%s has another message than %s: %s", name, id, b)
		}
		out[name] = string(b)
	}
	return out
}

// A link that nothing could open is refused, and nothing is sent. The others go all the way through the API.
func TestMessageLinkAPI(t *testing.T) {
	e, p, post := linkWorld(t)
	stored := func() uint64 {
		t.Helper()
		st, err := e.JS.Stream(context.Background(), e.MessagesStream())
		if err != nil {
			t.Fatal(err)
		}
		info, err := st.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return info.State.LastSeq
	}
	good := "https://example.com/" + linkWord("page")
	note := func(more ...any) string {
		n := map[string]any{}
		for i := 0; i < len(more); i += 2 {
			n[more[i].(string)] = more[i+1]
		}
		return linkJSON(map[string]any{"uid": "alice", "notification": n})
	}
	refused := []string{note("link", good), note("link", good, "title", "", "body", ""), note("link", good, "image", "https://cdn.example/a.png"),
		linkJSON(map[string]any{"uid": "alice", "notification": map[string]any{"link": good}, "data": map[string]any{"a": "b"}}),
		linkJSON(map[string]any{"uid": "alice", "notification": map[string]any{"link": good, "image": "https://cdn.example/a.png"}, "data": map[string]any{"a": "b"}, "priority": "high"})}
	for _, bad := range []string{"http://example.com/x", "HTTP://example.com/x", "example.com/x", "//example.com/x", "/events/abc", "events", "https:", "https://", "https:///x", "https://:443/x", "https://?x", "https://#x",
		"https:example.com/x", "https:/example.com/x", "javascript:alert(1)", "javascript://example.com/%0Aalert(1)", "data:text/html,x", "myapp://example.com/x", "httpss://example.com", "xhttps://example.com", "mailto:a@example.com", "about:blank", "#top", " ",
		good + " ", " " + good, good + "\n", "https://example.com/a b", "https://exam ple.com/", "https://example.com/a\tb", "https://example.com/\x00", "https://example.com/\x7f", good + "\u0085", "https://example.com/a\u0081b", "https://example.com/a\u00a0b", "https://example.com/a\u2028b", "https://example.com/a\u3000b",
		"https://user@/x", "https://user@:443/x", "https://user:word@/", "https://[]/x", "https://[::1/x", "https://example.com:abc/x", "https://example.com/%ZZ", "https://example.com/a%2", "https://%zz.example/",
		"https://example.com/" + strings.Repeat("x", 2049-len("https://example.com/")), "https://example.com/" + strings.Repeat("ü", 1020)} {
		refused = append(refused, note("title", "t", "link", bad))
	}
	for _, own := range []string{good, "", "x"} {
		refused = append(refused, linkJSON(map[string]any{"uid": "alice", "notification": map[string]any{"title": "t", "link": good}, "data": map[string]any{"a": "b", "link": own}}))
	}
	before := stored()
	device := TokenID(FCM, p.token(FCM))
	for _, one := range refused {
		// To a topic or one device it is no better, nor for a caller in Go.
		for _, to := range []string{`"uid":"alice"`, `"topic":"news"`, `"tokenId":"` + device + `"`} {
			message := strings.Replace(one, `"uid":"alice"`, to, 1)
			status, out := post(message)
			if why, _ := out["error"].(string); status != http.StatusBadRequest || !strings.Contains(why, "link") {
				t.Errorf("%.300s: %d %v, want 400 with an error that names the link", message, status, out)
			}
			var m Message
			if err := json.Unmarshal([]byte(message), &m); err != nil {
				t.Fatal(err)
			}
			if err := m.Check(); !errors.Is(err, ErrInvalid) {
				t.Errorf("Check says %v to %.300s, want ErrInvalid", err, message)
			}
			if id, err := e.Send(context.Background(), m, origin); !errors.Is(err, ErrInvalid) {
				t.Errorf("Send of %.300s: %q, %v, want ErrInvalid", message, id, err)
			}
		}
	}
	// It counts for the limit of 4 KiB.
	long := "https://example.com/" + strings.Repeat("x", 1980)
	if status, out := post(note("title", "t", "body", strings.Repeat("b", 2100), "link", long)); status != http.StatusBadRequest {
		t.Errorf("a link and a body of more than 4 KiB: %d %v, want 400", status, out)
	}
	for _, message := range []string{`{"uid":"alice","notification":{"title":"t","link":7}}`, `{"uid":"alice","notification":{"title":"t"},"link":"` + good + `"}`, `{"uid":"alice","notification":{"title":"t","Url":"` + good + `"}}`} {
		if status, out := post(message); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v, want 400", message, status, out)
		}
	}
	if after := stored(); after != before {
		t.Errorf("refused messages have left %d events", after-before)
	}

	for _, link := range append(linkAddresses(), "https://example.com/"+strings.Repeat("ü", 1014), long) {
		status, out := post(note("title", "t", "body", strings.Repeat("b", 1500), "link", link))
		id, _ := out["id"].(string)
		if status != http.StatusAccepted || id == "" {
			t.Errorf("the link %.200q: %d %v, want 202", link, status, out)
			continue
		}
		for name, got := range linkWait(t, e, p, id) {
			var v any
			_ = json.Unmarshal([]byte(got), &v)
			if want := map[string]int{FCM: 2, APNs: 1, WebPush: 1}[name]; linkCount(v, link) != want {
				t.Errorf("%s has the link %.200q %d times, want %d: %.900s", name, link, linkCount(v, link), want, got)
			}
		}
	}
}

// linkCount is how often a JSON value has this text as a whole one.
func linkCount(v any, text string) (n int) {
	switch v := v.(type) {
	case string:
		if v == text {
			n++
		}
	case map[string]any:
		for _, one := range v {
			n += linkCount(one, text)
		}
	}
	return n
}

// A message that was sent by the version before this one still goes out, as it did then.
func TestMessageLinkSentBefore(t *testing.T) {
	e, p, post := linkWorld(t)
	link := linkWord("/events/")
	for _, data := range []string{
		`{"uid":"alice","notification":{"title":"Jazz night","image":"http://cdn.example/a.png"},"data":{"link":"` + link + `","n":"1"},"priority":"high"}`,
		`{"uid":"alice","notification":{},"data":{"link":"` + link + `"}}`,
	} {
		ev, err := event.New(event.MessageSendRequested, "messages.send", origin, json.RawMessage(data))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(ev)
		msg := nats.NewMsg(e.SendSubject())
		msg.Data = b
		msg.Header.Set(nats.MsgIdHdr, ev.ID)
		if _, err := e.JS.PublishMsg(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		for name, got := range linkWait(t, e, p, ev.ID) {
			var v any
			_ = json.Unmarshal([]byte(got), &v)
			if linkCount(v, link) != 1 || strings.Contains(got, "fcm_options") {
				t.Errorf("%s got %s, want the link once, in the message's own data", name, got)
			}
		}
	}
	// The next one, with a link of the new kind, goes out after them.
	status, out := post(`{"uid":"alice","notification":{"title":"Jazz night","link":"https://example.com` + link + `"}}`)
	id, _ := out["id"].(string)
	if status != http.StatusAccepted || id == "" {
		t.Fatalf("a message with a link after them: %d %v, want 202", status, out)
	}
	linkWait(t, e, p, id)
}

// linkBlocks are the examples of a page by their language, without what a comment hides, and the text around them.
func linkBlocks(page string) (code map[string][]string, text string) {
	page = regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(page, "")
	code = map[string][]string{}
	for i, block := range strings.Split(page, "```") {
		if i%2 == 0 {
			text += block
			continue
		}
		lang, sample, _ := strings.Cut(block, "\n")
		lang = strings.TrimSpace(lang)
		code[lang] = append(code[lang], sample)
	}
	return code, text
}

// docs/messaging.md says where each device has the link, and shows how to open it.
func TestMessageLinkDocs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "messaging.md"))
	if err != nil {
		t.Fatal(err)
	}
	code, text := linkBlocks(string(b))
	sent := false
	for _, sample := range code["json"] {
		var m Message
		if json.Unmarshal([]byte(sample), &m) != nil || m.Notification == nil {
			continue
		}
		u, err := url.Parse(m.Notification.Link)
		sent = sent || err == nil && u.Scheme == "https" && u.Hostname() != "" && m.Notification.Title+m.Notification.Body != "" && m.Check() == nil
	}
	if !sent {
		t.Error("docs/messaging.md shows no whole message as JSON (```json) that has a link and that the API takes")
	}
	for what, c := range map[string]struct {
		langs []string
		words []string
	}{
		"a service worker (```js)": {[]string{"js", "javascript", "ts", "typescript"}, []string{"notificationclick", "openWindow(", "link"}},
		"iOS (```swift)":           {[]string{"swift"}, []string{`userInfo["link"]`, "open"}},
		"Android (```kotlin)":      {[]string{"kotlin", "java"}, []string{`getStringExtra("link")`, "Intent"}},
	} {
		shown := false
		for _, lang := range c.langs {
			for _, sample := range code[lang] {
				all := strings.Count(sample, "(") == strings.Count(sample, ")") && strings.Count(sample, "{") == strings.Count(sample, "}")
				for _, w := range c.words {
					all = all && strings.Contains(sample, w)
				}
				shown = shown || all
			}
		}
		if !shown {
			t.Errorf("docs/messaging.md has no example for %s that has %q in it", what, c.words)
		}
	}
	for _, word := range []string{"`notification.link`", "fcm_options.link", "`aps`", "Android", "iOS", "https"} {
		if !strings.Contains(text, word) {
			t.Errorf("docs/messaging.md doesn't say %s outside of its examples", word)
		}
	}
	if !regexp.MustCompile(`2,?048 bytes`).MatchString(text) {
		t.Error("docs/messaging.md doesn't say how long a link can be, as 2,048 bytes")
	}
}

// The demo: one message with a link, and where each device finds it.
func TestMessageLinkDemo(t *testing.T) {
	e, p, post := linkWorld(t)
	const link = "https://example.com/events/abc"
	message := `{"uid": "alice", "notification": {"title": "Jazz night", "link": "` + link + `"}}`
	status, out := post(message)
	fmt.Printf("POST /v1/messaging/messages %s\n%d\n", message, status)
	id, _ := out["id"].(string)
	if status != http.StatusAccepted || id == "" {
		fmt.Printf("%v\n", out["error"])
		t.Fatalf("%d %v, want 202", status, out)
	}
	got := linkWait(t, e, p, id)
	var google struct {
		Message struct {
			Data    map[string]string
			Webpush struct {
				Options struct{ Link string } `json:"fcm_options"`
			}
		}
	}
	var apple struct{ Link string }
	var web struct{ Notification struct{ Link string } }
	for name, v := range map[string]any{FCM: &google, APNs: &apple, WebPush: &web} {
		if err := json.Unmarshal([]byte(got[name]), v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, d := range [][2]string{{"a tap in a browser, through FCM, opens", google.Message.Webpush.Options.Link}, {"the Android app gets the link", google.Message.Data["link"]},
		{"the iOS app gets the link", apple.Link}, {"a browser with Web Push gets the link", web.Notification.Link}} {
		fmt.Printf("%s %s\n", d[0], d[1])
		if d[1] != link {
			t.Errorf("%s %q, want %s", d[0], d[1], link)
		}
	}
	bad := `{"uid": "alice", "notification": {"title": "Jazz night", "link": "http://example.com/events/abc"}}`
	status, out = post(bad)
	fmt.Printf("POST /v1/messaging/messages %s\n%d\n", bad, status)
	if status != http.StatusBadRequest {
		t.Errorf("an http address: %d %v, want 400", status, out)
	}
}
