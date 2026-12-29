package flyerbase_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"maps"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// pushLinkBody sends a message and returns the JSON that the API got.
func pushLinkBody(t *testing.T, s *pushMessageStub, m flyerbase.Message) string {
	t.Helper()
	data := maps.Clone(m.Data)
	id, err := flyerbase.New(s.url, flyerbase.StaticToken("tok")).SendMessage(context.Background(), m)
	asked := s.since()
	if err != nil || id != "m1" || len(asked) != 1 || asked[0].what != "POST /v1/messaging/messages" {
		t.Errorf("a message with the link %.200q: %q, %v, and %d requests, want m1 with one", m.Link, id, err, len(asked))
		return ""
	}
	if !maps.Equal(data, m.Data) {
		t.Errorf("SendMessage changed the program's Data to %v", m.Data)
	}
	return asked[0].body
}

// The API gets the link as the program gave it, and nothing new without one.
func TestPushLinkArrives(t *testing.T) {
	s := newPushMessageStub(t, 202, `{"id":"m1"}`)
	host := "https://" + pushMessageWord("Site") + ".example"
	for i, link := range append(pushPictureAddresses(), host+"/"+strings.Repeat("x", 2048-len(host)-1)) {
		title, body, image := pushMessageWord("title"), pushMessageWord("body"), "https://cdn.example/"+pushMessageWord("pic")
		m := flyerbase.Message{User: "alice", Title: title, Link: link}
		n := map[string]any{"title": title, "link": link}
		want := map[string]any{"uid": "alice", "notification": n}
		if i%2 == 1 {
			m = flyerbase.Message{Topic: "news", Body: body, Image: image, Link: link, Data: map[string]string{"Link": "own", "a": "b"}, CollapseKey: "c"}
			n = map[string]any{"body": body, "image": image, "link": link}
			want = map[string]any{"topic": "news", "notification": n, "data": map[string]any{"Link": "own", "a": "b"}, "collapseKey": "c"}
		}
		var got map[string]any
		if b := pushLinkBody(t, s, m); json.Unmarshal([]byte(b), &got) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("the link %.200q: the API gets %.900s\nwant %.900v", link, b, want)
		}
		var api messaging.Message
		b, _ := json.Marshal(want)
		if err := errors.Join(json.Unmarshal(b, &api), api.Check()); err != nil {
			t.Errorf("the API doesn't take the link %.200q: %v", link, err)
		}
	}
	for m, want := range map[string]flyerbase.Message{
		`{"uid":"alice","notification":{"title":"t","body":"b","image":"https://cdn.example/a"},"data":{"link":"/own"},"priority":"high"}`: {User: "alice", Title: "t", Body: "b", Image: "https://cdn.example/a", Data: map[string]string{"link": "/own"}, Priority: "high"},
		`{"topic":"news","data":{"link":""}}`: {Topic: "news", Data: map[string]string{"link": ""}},
	} {
		if got := pushLinkBody(t, s, want); strings.TrimSpace(got) != m {
			t.Errorf("a message without a Link: the API gets %s, want %s", got, m)
		}
	}
}

// What the API would refuse is refused before anything is sent, and before a token is asked for.
func TestPushLinkRefused(t *testing.T) {
	s := newPushMessageStub(t, 202, `{"id":"m1"}`)
	var tokens atomic.Int64
	db := flyerbase.New(s.url, func(context.Context) (string, error) { tokens.Add(1); return "tok", nil })
	good := "https://example.com/" + pushMessageWord("page")
	refused := []flyerbase.Message{{Link: good}, {Link: good, Data: map[string]string{"a": "b"}}, {Link: good, Image: "https://cdn.example/a.png"},
		{Link: good, Image: "https://cdn.example/a.png", Data: map[string]string{"a": "b"}},
		{Title: "t", Link: good, Data: map[string]string{"link": good}}, {Title: "t", Image: "https://cdn.example/a.png", Link: good, Data: map[string]string{"link": "x"}}, {Body: "b", Link: good, Data: map[string]string{"link": "", "a": "b"}}}
	for _, bad := range []string{"http://example.com/x", "example.com/x", "//example.com/x", "/events/abc", "https:", "https://", "https:///x", "https://:443/x", "https://?x", "https:example.com/x", "https:/example.com/x",
		"javascript:alert(1)", "javascript://example.com/%0Aalert(1)", "myapp://example.com/x", "httpss://example.com", "#top", " ", good + " ", " " + good, good + "\n", "https://example.com/a b", "https://example.com/a\tb", "https://example.com/\x00", "https://example.com/a\u00a0b", good + "\u0085", "https://example.com/a\u0081b", "https://example.com/a\u2028b", "https://example.com/\x7f",
		"https://user@/x", "https://user@:443/x", "https://[]/x", "https://[::1/x", "https://example.com:abc/x", "https://example.com/%ZZ", "https://example.com/a%2",
		"https://example.com/" + strings.Repeat("x", 2049-len("https://example.com/")), "https://example.com/" + strings.Repeat("ü", 1020)} {
		refused = append(refused, flyerbase.Message{Title: "t", Link: bad}, flyerbase.Message{Body: "b", Image: "https://cdn.example/a.png", Link: bad})
	}
	for i, m := range refused {
		switch i % 3 {
		case 0:
			m.User = "alice"
		case 1:
			m.Topic = "news"
		case 2:
			m.Device = "0123456789abcdef0123456789abcdef"
		}
		id, err := db.SendMessage(context.Background(), m)
		var api *flyerbase.Error
		if err == nil || id != "" || errors.As(err, &api) || !strings.HasPrefix(err.Error(), "flyerbase: ") || !strings.Contains(err.Error(), "Link") && (m.Image == "" || m.Title+m.Body != "" || !strings.Contains(err.Error(), "Image")) {
			t.Errorf("%.300v: %q, %v, want an error of the SDK's own that names Link", m, id, err)
		}
	}
	if asked := s.since(); len(asked) > 0 || tokens.Load() > 0 {
		t.Errorf("%d requests went out for refused messages, and a token was asked for %d times", len(asked), tokens.Load())
	}
	if _, err := db.SendMessage(context.Background(), flyerbase.Message{User: "alice", Title: "t", Link: good}); err != nil {
		t.Errorf("a message with a good link after these: %v", err)
	}
	// A picture's address is still refused as a picture's.
	if _, err := db.SendMessage(context.Background(), flyerbase.Message{User: "alice", Title: "t", Link: good, Image: "http://cdn.example/a"}); err == nil || !strings.Contains(err.Error(), "Image") {
		t.Errorf("a wrong Image beside a good Link: %v, want an error that names Image", err)
	}
}

// The way from a program to a device, with the API and a worker in between.
func TestPushLinkDelivered(t *testing.T) {
	w := newPushMessageWorld(t)
	_, tok := w.device("alice", "news")
	link := "https://example.com/events/" + pushMessageWord("abc") + "?a=1&b=<2>"
	db := w.service()
	id, err := db.SendMessage(context.Background(), flyerbase.Message{User: "alice", Title: "Jazz night", Link: link})
	if err != nil {
		t.Fatal(err)
	}
	w.receipts(db, id, 1)
	b, _ := json.Marshal(w.delivered(id)[tok])
	var got struct{ Notification struct{ Title, Link string } }
	if err := json.Unmarshal(b, &got); err != nil || got.Notification.Link != link || got.Notification.Title != "Jazz night" {
		t.Errorf("the device's push service gets %s, want the link %s", b, link)
	}
}

// docs/sdk-go.md shows a message with a Link, as Go that sends it.
func TestPushLinkDocs(t *testing.T) {
	b, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	page := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(b), "")
	_, push, _ := strings.Cut(page, "\n## Push messages\n")
	push, _, _ = strings.Cut(push, "\n## ")
	shown, text := false, ""
	for i, block := range strings.Split(push, "```") {
		if i%2 == 0 {
			text += block
			continue
		}
		if code, ok := strings.CutPrefix(block, "go\n"); ok && strings.Contains(code, "Link:") {
			shown = pushLinkExample(t, code) || shown
		}
	}
	if !shown {
		t.Error("docs/sdk-go.md, under \"Push messages\", has no Go example that sends a flyerbase.Message with an https Link and a Title or a Body")
	}
	if !strings.Contains(text, "`Link`") || !regexp.MustCompile(`2,?048 bytes`).MatchString(text) {
		t.Error("docs/sdk-go.md, under \"Push messages\", needs a text about `Link` that says that it can have 2,048 bytes")
	}
}

// pushLinkExample says if the code gives SendMessage a message with a Link that it takes.
func pushLinkExample(t *testing.T, code string) (sent bool) {
	t.Helper()
	if !strings.Contains("\n"+code, "\npackage ") {
		code = "package p\nfunc f() {\n" + regexp.MustCompile(`(?m)^import (\((?s:.*?)^\)|.*)$`).ReplaceAllString(code, "") + "\n}"
	}
	f, err := parser.ParseFile(gotoken.NewFileSet(), "example.go", code, 0)
	if err != nil {
		t.Errorf("the example with a Link isn't Go: %v", err)
		return false
	}
	calls := false
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SendMessage" {
				calls = true
			}
		}
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Message" {
			return true
		}
		link, words := "", false
		for _, e := range lit.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			switch name, _ := kv.Key.(*ast.Ident); {
			case name == nil:
			case name.Name == "Title" || name.Name == "Body":
				words = true
			case name.Name == "Link":
				if v, ok := kv.Value.(*ast.BasicLit); ok {
					link, _ = strconv.Unquote(v.Value)
				}
			}
		}
		u, err := url.Parse(link)
		sent = sent || words && err == nil && u.Scheme == "https" && u.Hostname() != ""
		return true
	})
	return sent && calls
}
