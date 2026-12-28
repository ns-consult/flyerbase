package flyerbase_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// pushPictureAddresses are full https addresses, each to be sent letter by letter.
func pushPictureAddresses() []string {
	name := pushMessageWord("jazz")
	host := pushMessageWord("cdn") + "." + pushMessageWord("Pictures") + ".test"
	return []string{
		"https://cdn.example/" + name + ".png",
		"https://cdn.example",
		"https://CDN.Example:8443/A%2Fb/../" + name + ".jpg?w=600&h=%20300&sig=a+b/c==#top",
		"HTTPS://cdn.example/" + name,
		"https://192.0.2.7/" + name + ".png",
		"https://[2001:db8::7]:443/" + name + ".png",
		"https://cdn.example//" + name + "/?next=http://other.example/<&>",
		"https://localhost/" + strings.Repeat("x", 1500),
		"https://" + host + "/" + name + ".png",
		"Https://" + host + "/" + name + ".png",
		"hTTpS://" + strings.ToUpper(host) + fmt.Sprintf(":%d/", 1+rand.IntN(65535)) + name + ".webp",
		fmt.Sprintf("https://10.%d.%d.%d/", rand.IntN(256), rand.IntN(256), rand.IntN(256)) + name,
		fmt.Sprintf("https://[fd00::%x:%x]/", 1+rand.IntN(65535), 1+rand.IntN(65535)) + name,
		"https://" + host + "/Köln/Nächte-🎷/" + name + ".png?für=ü#ß",
		"https://bücher-" + host + "/" + name + ".png",
		"https://" + host + "/" + name + ".png?off=100%&q='\"{}|\\^`~*!$;,",
		"https://" + host + "?" + name,
		"https://" + host + "#" + name,
	}
}

// pushPictureName is a name of so many bytes.
func pushPictureName(n int) string {
	name := pushMessageWord("score-match") + "-"
	return (name + strings.Repeat("x", n))[:n]
}

// TestPushPictureArrives: the devices get the picture and the name as the program gave them, with all else that
// the message has, whoever it is for.
func TestPushPictureArrives(t *testing.T) {
	w := newPushMessageWorld(t)
	uid, topic := pushMessageWord("ana"), pushMessageWord("topic")
	dev, tok := w.device(uid, topic)
	title, body, key := pushMessageText(), pushMessageText(), pushPictureName(12+rand.IntN(40))
	data := map[string]string{"flyer": pushMessageWord("events/abc")}
	var cases []struct {
		m    flyerbase.Message
		want messaging.Message
	}
	add := func(m flyerbase.Message, want messaging.Message) {
		cases = append(cases, struct {
			m    flyerbase.Message
			want messaging.Message
		}{m, want})
	}
	for _, image := range pushPictureAddresses() {
		add(flyerbase.Message{Title: title, Body: body, Image: image}, messaging.Message{Notification: &messaging.Notification{Title: title, Body: body, Image: image}})
	}
	image := pushPictureAddresses()[0]
	add(flyerbase.Message{Title: title, Image: image}, messaging.Message{Notification: &messaging.Notification{Title: title, Image: image}})
	add(flyerbase.Message{Body: body, Image: image, CollapseKey: key}, messaging.Message{Notification: &messaging.Notification{Body: body, Image: image}, CollapseKey: key})
	add(flyerbase.Message{Title: title, Body: body, Image: image, CollapseKey: key, Data: data, Priority: "high", TTL: 90*time.Second + 1},
		messaging.Message{Notification: &messaging.Notification{Title: title, Body: body, Image: image}, CollapseKey: key, Data: maps.Clone(data), Priority: "high", TTLSeconds: 91})
	// The name goes with data alone too, and may be anything of up to 64 bytes.
	for _, k := range []string{key, "x", "Tor für Köln \"3:1\" & <mehr>/#%41 🎷", " ", " two  words ", "a\tb\nc\r\n", "\x00\x01\x1b\x7f", pushPictureName(63), pushPictureName(64), strings.Repeat("ü", 32), strings.Repeat("🎷", 16)} {
		add(flyerbase.Message{Title: title, CollapseKey: k}, messaging.Message{Notification: &messaging.Notification{Title: title}, CollapseKey: k})
		add(flyerbase.Message{Data: data, CollapseKey: k}, messaging.Message{Data: maps.Clone(data), CollapseKey: k})
	}
	// Each of the two goes with whatever else there is.
	for bits := range 16 {
		m := flyerbase.Message{CollapseKey: pushPictureName(1 + rand.IntN(64))}
		want := messaging.Message{CollapseKey: m.CollapseKey}
		if bits&1 != 0 {
			m.Title = title
		}
		if bits&2 != 0 {
			m.Body = body
		}
		if bits&4 != 0 {
			m.Data, want.Data = data, maps.Clone(data)
		}
		if bits&8 != 0 {
			m.Image = image
		}
		if bits&3 != 0 {
			want.Notification = &messaging.Notification{Title: m.Title, Body: m.Body, Image: m.Image}
		} else if bits != 4 {
			continue // nothing to show, or a picture alone
		}
		add(m, want)
		m.CollapseKey, want.CollapseKey = "", ""
		add(m, want)
	}
	for i, c := range cases {
		to := []messaging.Message{{UID: uid}, {Topic: topic}, {TokenID: dev}}[i%3]
		c.m.User, c.m.Topic, c.m.Device = to.UID, to.Topic, to.TokenID
		c.want.UID, c.want.Topic, c.want.TokenID = to.UID, to.Topic, to.TokenID
		before := w.requests.Load()
		id, err := w.service().SendMessage(context.Background(), c.m)
		if err != nil || id == "" {
			t.Errorf("%+v: id %q, %v", c.m, id, err)
			continue
		}
		if n := w.requests.Load() - before; n != 1 {
			t.Errorf("sending one message took %d requests", n)
		}
		w.receipts(w.service(), id, 1)
		got, _ := json.Marshal(w.delivered(id)[tok])
		want, _ := json.Marshal(c.want)
		if string(got) != string(want) {
			t.Errorf("the device got %s\nwant %s", got, want)
		}
	}
}

// TestPushPictureRefused: a picture without a full https address or without a text beside it, and a name that is
// too long, never leave the program. It isn't even asked for a token.
func TestPushPictureRefused(t *testing.T) {
	w := newPushMessageWorld(t)
	uid, topic := pushMessageWord("ana"), pushMessageWord("topic")
	dev, _ := w.device(uid, topic)
	tokens := 0
	db := flyerbase.New(w.url, func(context.Context) (string, error) { tokens++; return "", nil }, flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))
	good := pushPictureAddresses()[0]
	type refused struct {
		m     flyerbase.Message
		names string // the field that the error names
	}
	var all []refused
	for _, image := range []string{
		"http://cdn.example/a.png", "HTTP://cdn.example/a.png", "//cdn.example/a.png", "/a.png", "a.png", "cdn.example/a.png", "cdn.example:443/a.png",
		"https:", "https:/", "https://", "https:///a.png", "https:/cdn.example/a.png", "https:cdn.example/a.png", "https://:443/a.png", "https://?a=b", "https://#a",
		"httpsx://cdn.example/a.png", "xhttps://cdn.example/a.png", "ftp://cdn.example/a.png", "gs://bucket/a.png", "file:///a.png", "data:image/png;base64,iVBORw0KGgo=",
		"javascript:https://cdn.example/a.png", "http://cdn.example/?u=https://cdn.example/a.png",
		" " + good, good + " ", good + "\n", "\t" + good, "https://cdn.example/a b.png", "https://cdn .example/a.png", "https://cdn.example/a\nb.png", "https://cdn.example/a\x7f.png", " ", "\n",
		"https://cdn.example:port/a.png", "https://[2001:db8::7/a.png", pushMessageWord("picture"),
		"https://ana@/a.png", "https://ana:pw@:443/a.png", "https:\\\\cdn.example\\a.png", "HTTPS:///a.png", "https://:/a.png",
		// net/url can't parse these.
		"https://cdn.example/a%zz.png", "https://cdn.example/100%", "https://cdn.example/%4", "https://cdn.example/a.png#%zz", "https://cdn%zz.example/a.png",
		"https://[2001:db8::7]x/a.png", "https://cdn.example:44x/a.png", "https://cdn.example:-1/a.png", "https://a b@cdn.example/a.png",
	} {
		all = append(all, refused{flyerbase.Message{Title: "t", Body: "b", Image: image}, "Image"}, refused{flyerbase.Message{Body: "b", Image: image, Data: map[string]string{"a": "b"}, CollapseKey: "k"}, "Image"})
	}
	// A space or a control character is refused wherever it is.
	for _, c := range " \t\n\v\f\r\x00\x01\x08\x1b\x1f\x7f" {
		for _, where := range []string{"_%s", "https:_//cdn.example/a.png", "https://_cdn.example/a.png", "https://cdn_.example/a.png", "https://cdn.example_/a.png", "https://cdn.example:443_/a.png", "https://cdn.example/_a.png",
			"https://cdn.example/a_b.png", "https://cdn.example/a.png?q=jazz_night", "https://cdn.example/a.png?_", "https://cdn.example/a.png#a_b", "https://cdn.example/a.png_"} {
			image := strings.ReplaceAll(strings.ReplaceAll(where, "%s", good), "_", string(c))
			all = append(all, refused{flyerbase.Message{Title: "t", Image: image}, "Image"})
		}
	}
	all = append(all, refused{flyerbase.Message{Image: good}, "Image"}, refused{flyerbase.Message{Image: good, Data: map[string]string{"a": "b"}}, "Image"},
		refused{flyerbase.Message{Image: good, CollapseKey: "k", Priority: "high", TTL: time.Hour}, "Image"}, refused{flyerbase.Message{Image: "a.png"}, "Image"})
	// It is the bytes that count, not the letters.
	for _, key := range []string{pushPictureName(65), pushPictureName(66 + rand.IntN(1000)), pushPictureName(70000), strings.Repeat("ü", 32) + "x", strings.Repeat("ü", 33), strings.Repeat("🎷", 17), strings.Repeat(" ", 65)} {
		all = append(all, refused{flyerbase.Message{Title: "t", CollapseKey: key}, "CollapseKey"}, refused{flyerbase.Message{Data: map[string]string{"a": "b"}, CollapseKey: key}, "CollapseKey"},
			refused{flyerbase.Message{Title: "t", Image: good, CollapseKey: key}, "CollapseKey"}, refused{flyerbase.Message{Body: "b", CollapseKey: key}, "CollapseKey"},
			refused{flyerbase.Message{Body: "b", Image: good, Data: map[string]string{"a": "b"}, CollapseKey: key}, "CollapseKey"}, refused{flyerbase.Message{CollapseKey: key}, "CollapseKey"})
	}
	for i, c := range all {
		switch i % 3 {
		case 0:
			c.m.User = uid
		case 1:
			c.m.Topic = topic
		default:
			c.m.Device = dev
		}
		id, err := db.SendMessage(context.Background(), c.m)
		var fromAPI *flyerbase.Error
		if err == nil || id != "" || errors.As(err, &fromAPI) || !strings.Contains(err.Error(), c.names) {
			t.Errorf("a message with the picture %q and a name of %d bytes: id %q, %.300v, want an error of the SDK's own that names %s", c.m.Image, len(c.m.CollapseKey), id, err, c.names)
		}
	}
	if n := w.requests.Load(); n != 0 || tokens != 0 {
		t.Errorf("%d requests were sent and %d tokens asked for, want none", n, tokens)
	}
	// Neither of them stands in for a target.
	for _, m := range []flyerbase.Message{{Title: "t", Image: good, CollapseKey: "k"}, {Title: "t", Image: good, CollapseKey: "k", User: uid, Topic: topic}} {
		if id, err := db.SendMessage(context.Background(), m); err == nil || id != "" || w.requests.Load() != 0 {
			t.Errorf("%+v was sent: id %q, %v", m, id, err)
		}
	}
	// And a message that is fine is sent by the same client's API.
	if _, err := w.service().SendMessage(context.Background(), flyerbase.Message{User: uid, Title: "t", Image: good, CollapseKey: pushPictureName(64)}); err != nil {
		t.Errorf("a message with a picture and a name: %v", err)
	}
	// What the API refuses still comes back from there: a name is nothing to show, and the picture counts for the size.
	for what, m := range map[string]flyerbase.Message{"a name alone": {User: uid, CollapseKey: "k"}, "a long address": {User: uid, Title: "t", Image: "https://cdn.example/" + strings.Repeat("x", messaging.MaxPayload)}} {
		_, err := w.service().SendMessage(context.Background(), m)
		var fromAPI *flyerbase.Error
		if !errors.As(err, &fromAPI) || fromAPI.Status != http.StatusBadRequest {
			t.Errorf("%s: %.300v, want the API's own refusal, a 400", what, err)
		}
	}
}

// TestPushPictureOnTheWire: the API gets the two in its own fields, and a message without them is sent as it was
// before there were any, byte by byte.
func TestPushPictureOnTheWire(t *testing.T) {
	api := newPushMessageStub(t, http.StatusAccepted, `{"id": "01ABC"}`)
	db := flyerbase.New(api.url, nil)
	word, image, key := pushMessageWord("jazz"), "https://cdn.example/"+pushMessageWord("p")+".png", pushPictureName(20)
	for _, c := range []struct {
		m    flyerbase.Message
		want string
	}{
		{flyerbase.Message{User: word, Title: word, Body: "b"}, `{"uid":"WORD","notification":{"title":"WORD","body":"b"}}`},
		{flyerbase.Message{Topic: word, Title: word}, `{"topic":"WORD","notification":{"title":"WORD"}}`},
		{flyerbase.Message{Device: word, Data: map[string]string{"b": word, "a": ""}}, `{"tokenId":"WORD","data":{"a":"","b":"WORD"}}`},
		{flyerbase.Message{User: word, Body: word, Data: map[string]string{"k": "v"}, Priority: "high", TTL: time.Minute}, `{"uid":"WORD","notification":{"body":"WORD"},"data":{"k":"v"},"priority":"high","ttlSeconds":60}`},
		{flyerbase.Message{User: word}, `{"uid":"WORD"}`},
	} {
		if _, err := db.SendMessage(context.Background(), c.m); err != nil {
			t.Errorf("%+v: %v", c.m, err)
		}
		asked := api.since()
		if want := strings.ReplaceAll(c.want, "WORD", word); len(asked) != 1 || strings.TrimSpace(asked[0].body) != want || asked[0].what != "POST /v1/messaging/messages" {
			t.Errorf("%+v went as %+v, want %s", c.m, asked, want)
		}
	}
	if _, err := db.SendMessage(context.Background(), flyerbase.Message{User: word, Title: "t", Image: image, CollapseKey: key}); err != nil {
		t.Fatal(err)
	}
	asked := api.since()
	var got any
	if len(asked) != 1 || json.Unmarshal([]byte(asked[0].body), &got) != nil {
		t.Fatalf("a message with a picture and a name went as %+v", asked)
	}
	raw, _ := json.Marshal(got)
	if want := fmt.Sprintf(`{"collapseKey":%q,"notification":{"image":%q,"title":"t"},"uid":%q}`, key, image, word); string(raw) != want {
		t.Errorf("a message with a picture and a name went as %s, want %s", raw, want)
	}

	// One client sends many at the same time, and none has the picture or the name of another.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 100 {
				m := flyerbase.Message{User: fmt.Sprintf("%d-%d", i, j), Title: "t"}
				if j%2 == 0 {
					m.Image = "https://cdn.example/" + m.User
				}
				if j%3 == 0 {
					m.CollapseKey = m.User
				}
				if _, err := db.SendMessage(context.Background(), m); err != nil {
					t.Errorf("%+v: %v", m, err)
				}
			}
		})
	}
	wg.Wait()
	pictures, names := 0, 0
	for _, a := range api.since() {
		var m messaging.Message
		if err := json.Unmarshal([]byte(a.body), &m); err != nil || m.Notification == nil || m.Notification.Image != "" && m.Notification.Image != "https://cdn.example/"+m.UID || m.CollapseKey != "" && m.CollapseKey != m.UID {
			t.Fatalf("one of many messages went as %s (%v)", a.body, err)
		}
		if m.Notification.Image != "" {
			pictures++
		}
		if m.CollapseKey != "" {
			names++
		}
	}
	if pictures != 8*50 || names != 8*34 {
		t.Errorf("%d pictures and %d names were sent, want %d and %d", pictures, names, 8*50, 8*34)
	}
}

// TestPushPictureDocs: the SDK's page has an example with both, and says what each kind of device does with them.
// That the example compiles is what TestPushMessageDocs looks at.
func TestPushPictureDocs(t *testing.T) {
	page, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	shown := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(page), "")
	_, part, ok := strings.Cut(shown, "\n## Push messages\n")
	if !ok {
		t.Fatal("docs/sdk-go.md has no part \"Push messages\"")
	}
	part, _, _ = strings.Cut(part, "\n## ")
	examples, prose := map[string]bool{}, ""
	for i, block := range strings.Split(part, "```") {
		code, isGo := strings.CutPrefix(block, "go\n")
		if i%2 == 0 {
			prose += block
		} else if isGo && strings.Contains(code, ".SendMessage(") {
			pushPictureExample(t, code, examples)
		}
	}
	for _, field := range []string{"Image", "CollapseKey"} {
		if !examples[field] {
			t.Errorf("under \"Push messages\" docs/sdk-go.md has no Go example that sends a message with %s", field)
		}
		if !strings.Contains(prose, "`"+field+"`") {
			t.Errorf("under \"Push messages\" docs/sdk-go.md doesn't say what `%s` is", field)
		}
	}
	for what, word := range map[string]string{"Android": `Android`, "Apple's devices": `Apple|iPhone|iOS|APNs`, "browsers": `(?i)\bbrowsers?\b`, "the extension that an app needs on Apple's devices": `(?i)notification\s+service\s+extension`, "the service worker, which shows it in a browser": `(?i)service\s+worker`,
		"what a name does to an older message": `(?i)\breplac`, "that the address is an https one": `https`, "how long a name can be": `\b64 bytes`} {
		if !regexp.MustCompile(word).MatchString(prose) {
			t.Errorf("under \"Push messages\" docs/sdk-go.md says nothing about %s", what)
		}
	}
}

// pushPictureExample notes which of the two fields an example gives. It has to be one that the SDK sends.
func pushPictureExample(t *testing.T, code string, has map[string]bool) {
	t.Helper()
	if !strings.Contains("\n"+code, "\npackage ") {
		code = "package p\nfunc f() {\n" + regexp.MustCompile(`(?m)^import (\((?s:.*?)^\)|.*)$`).ReplaceAllString(code, "") + "\n}"
	}
	f, err := parser.ParseFile(gotoken.NewFileSet(), "example.go", code, 0)
	if err != nil {
		t.Errorf("the example isn't Go: %v", err)
		return
	}
	// look takes one field's value, and says so if the SDK would refuse it.
	look := func(field string, value ast.Expr) {
		text, written := "", false
		if lit, ok := value.(*ast.BasicLit); ok && lit.Kind == gotoken.STRING {
			text, _ = strconv.Unquote(lit.Value)
			written = true
		}
		switch field {
		case "Image":
			u, err := url.Parse(text)
			if !written || err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.ContainsAny(text, " \t\r\n") {
				t.Errorf("an example's Image is %q, and not an https address that is written out", text)
				return
			}
		case "CollapseKey":
			if written && (text == "" || len(text) > 64) {
				t.Errorf("an example's CollapseKey is %q, of %d bytes", text, len(text))
				return
			}
		}
		has[field] = true
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			fields := map[string]ast.Expr{}
			for _, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if name, ok := kv.Key.(*ast.Ident); ok {
						fields[name.Name] = kv.Value
					}
				}
			}
			for name, value := range fields {
				look(name, value)
			}
			if fields["Image"] != nil && fields["Title"] == nil && fields["Body"] == nil {
				t.Error("an example's message has an Image without a Title or a Body")
			}
		case *ast.AssignStmt: // m.Image = "..."
			for i, to := range n.Lhs {
				if field, ok := to.(*ast.SelectorExpr); ok && len(n.Rhs) == len(n.Lhs) {
					look(field.Sel.Name, n.Rhs[i])
				}
			}
		}
		return true
	})
}

// TestPushPictureDemo shows what a program sees, and what the phone gets.
func TestPushPictureDemo(t *testing.T) {
	w := newPushMessageWorld(t)
	_, tok := w.device("ana", "match-12")
	db := w.service()
	for _, c := range []struct {
		says string
		m    flyerbase.Message
		want string // "" if it is refused
	}{
		{`Topic: "match-12", Title: "2:1", Image: "https://cdn.example/goal.png", CollapseKey: "score-match-12"`,
			flyerbase.Message{Topic: "match-12", Title: "2:1", Image: "https://cdn.example/goal.png", CollapseKey: "score-match-12"},
			"the title 2:1, the picture https://cdn.example/goal.png, in place of an older score-match-12"},
		{`Topic: "match-12", Title: "2:1", Image: "goal.png"`, flyerbase.Message{Topic: "match-12", Title: "2:1", Image: "goal.png"}, ""},
		{`Topic: "match-12", Image: "https://cdn.example/goal.png"`, flyerbase.Message{Topic: "match-12", Image: "https://cdn.example/goal.png"}, ""},
	} {
		fmt.Printf("db.SendMessage(ctx, flyerbase.Message{%s})\n", c.says)
		id, err := db.SendMessage(context.Background(), c.m)
		if err != nil {
			fmt.Println("  not sent:", err)
			if c.want != "" {
				t.Errorf("it isn't sent: %v", err)
			}
			continue
		}
		w.receipts(db, id, 1)
		got := w.delivered(id)[tok]
		if got.Notification == nil {
			t.Fatalf("Ana's phone got %+v", got)
		}
		line := fmt.Sprintf("the title %s, the picture %s, in place of an older %s", got.Notification.Title, got.Notification.Image, got.CollapseKey)
		fmt.Println("  Ana's phone gets", line)
		if line != c.want {
			t.Errorf("the phone gets %s, want %q", line, c.want)
		}
	}
}
