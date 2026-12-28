package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item send-a-push-message-from-a-terminal: flyerbase messages.
// The Messaging API behind them is the real one, with its worker, and in front of it is a
// pushCallWorld, where a test can look at what the command asks for and answer instead.

// pushCall is a request that the command made.
type pushCall struct {
	at     time.Time
	send   bool // it sends a message, or else it looks what became of one
	id     string
	token  string // of whoever is signed in
	signed bool
	body   []byte
}

type pushCallWorld struct {
	*testing.T
	*httptest.Server
	a      *stayAuth // tokens that somebody gets with a refresh token
	env    messaging.Env
	api    http.Handler
	under  string // the path that the API is under, or nothing
	phones *pushPhones

	most int // this many looks or messages are too many

	mu     sync.Mutex
	people map[string]caller.Claims // whose token each is
	over   map[string]bool          // tokens that the API takes no more
	calls  []pushCall
	// instead can do something, or answer, before the API does. nth counts from 0 the requests
	// that send, or those that look.
	instead func(rw http.ResponseWriter, r *http.Request, c pushCall, nth int) (answered bool)
}

var pushCallOrigin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "tester"}

func newPushCallWorld(t *testing.T) *pushCallWorld {
	t.Helper()
	_, js := testenv.NATS(t)
	w := &pushCallWorld{T: t, most: 500, a: newStayAuth(t, 900), env: messaging.Env{JS: js, Project: lookDataWord("p"), Env: "dev", Source: "//test/messaging"},
		phones: &pushPhones{fails: map[string]error{}, got: map[string][]messaging.Delivery{}}, people: map[string]caller.Claims{}, over: map[string]bool{}}
	w.a.refresh = w.a.word([]string{"1//", "rt-", ""}[rand.IntN(3)], []string{"+/=", "&a=%2B", "~.-_"})
	if err := w.env.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir("../../internal/messaging/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&messaging.API{Env: w.env, Rules: rules.New(rs), Source: "//test/messaging", Verifier: w}).Register(mux)
	if w.api = mux; rand.IntN(2) == 0 {
		w.under = "/" + lookDataWord("")
	}
	w.Server = httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(func() {
		w.CloseClientConnections()
		w.Close()
	})
	return w
}

// works starts a worker, which sends to the phones until the test is over.
func (w *pushCallWorld) works() {
	w.Helper()
	it := &messaging.Worker{Env: w.env, Providers: map[string]messaging.Provider{messaging.FCM: w.phones}, Backoff: time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = it.Run(ctx)
	}()
	w.Cleanup(func() {
		cancel()
		<-done
	})
}

// pushPhones stand in for a push service.
type pushPhones struct {
	mu    sync.Mutex
	fails map[string]error // what becomes of a message to the phone with this token
	got   map[string][]messaging.Delivery
	held  chan struct{} // if it is set, each message waits until this is closed
}

func (p *pushPhones) Send(ctx context.Context, d messaging.Delivery) error {
	p.mu.Lock()
	held := p.held
	p.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.fails[d.Token.Token]; err != nil {
		return err
	}
	p.got[d.Token.Token] = append(p.got[d.Token.Token], d)
	return nil
}

// hold has each message wait until go is called.
func (p *pushPhones) hold() (goOn func()) {
	held := make(chan struct{})
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = held
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.held = nil
		close(held)
	})
}

// phone registers one for uid that follows topic, if there is one. Its push service fails with
// this error, if there is one.
func (w *pushCallWorld) phone(uid, topic string, fails error) (id, token string) {
	w.Helper()
	token = lookDataWord("phone")
	w.phones.mu.Lock()
	w.phones.fails[token] = fails
	w.phones.mu.Unlock()
	reg, err := w.env.Register(w.Context(), messaging.FCM, token, uid, pushCallOrigin)
	if err == nil && topic != "" {
		err = w.env.Subscribe(w.Context(), topic, reg.ID, pushCallOrigin)
	}
	if err != nil {
		w.Fatal(err)
	}
	return reg.ID, token
}

// is a token for somebody. What it begins with says nothing.
func (w *pushCallWorld) is(who caller.Claims) (token string) {
	w.a.set(func() {
		token = w.a.word([]string{"eyJ", "", "fbt_", "k-", "7."}[rand.IntN(5)], []string{"", "+/", "-._~", ".x."})
		w.a.good[token] = time.Now().Add(15 * time.Minute)
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	w.people[token] = who
	return token
}

// sees looks at each request to the Messaging API: a refresh token isn't for it.
func (w *pushCallWorld) sees(r *http.Request, c pushCall) {
	said := fmt.Sprint(r.URL, r.Header, string(c.body))
	w.a.set(func() {
		_, given := w.a.good[c.token]
		for _, s := range w.a.secrets {
			if strings.Contains(said, s) && (!given || !strings.Contains(c.token, s)) {
				w.Errorf("a token that isn't for the Messaging API goes there: %s", said)
				return
			}
		}
	})
}

var pushService = caller.Claims{Sub: "notifier", Kind: "workload"} // it may do everything

// Verify is how the API knows whose token it is. One that came from the Auth API is that service's.
func (w *pushCallWorld) Verify(_ context.Context, token string) (json.RawMessage, error) {
	var known bool
	w.a.set(func() { _, known = w.a.good[token] })
	w.mu.Lock()
	defer w.mu.Unlock()
	if !known || w.over[token] {
		return nil, errors.New("not a token")
	}
	who, other := w.people[token]
	if !other {
		who = pushService
	}
	return json.Marshal(who)
}

func (w *pushCallWorld) serve(rw http.ResponseWriter, r *http.Request) {
	c := pushCall{at: time.Now()}
	c.body, _ = io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(c.body))
	c.token, c.signed = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	at, under := strings.CutPrefix(r.URL.EscapedPath(), w.under+"/v1/messaging/messages")
	id, looks := strings.CutSuffix(strings.TrimPrefix(at, "/"), "/receipts")
	id, err := url.PathUnescape(id)
	switch {
	case under && at == "" && r.Method == http.MethodPost && r.URL.RawQuery == "":
		c.send = true
	case under && looks && strings.Count(at, "/") == 2 && err == nil && r.Method == http.MethodGet && r.URL.RawQuery == "" && len(c.body) == 0:
		c.id = id
	default:
		w.Errorf("the command asks for %s %s, want POST %s/v1/messaging/messages or GET %[3]s/v1/messaging/messages/ID/receipts", r.Method, r.URL, w.under)
		lookDataReply(rw, http.StatusNotFound, map[string]string{"error": "no such page"})
		return
	}
	w.sees(r, c)
	var kept, last string
	w.a.set(func() { kept, last = w.a.kept, w.a.last })
	if c.token == last && kept != "" && !w.a.saved(kept) {
		w.Error("the command asks the Messaging API before the file has the new refresh token")
	}
	w.mu.Lock()
	nth := 0
	for _, before := range w.calls {
		if before.send == c.send {
			nth++
		}
	}
	w.calls = append(w.calls, c)
	instead := w.instead
	w.mu.Unlock()
	if nth > w.most { // or else a command that never gives up goes on for ever
		lookDataReply(rw, http.StatusBadRequest, map[string]string{"error": "asked too often"})
		return
	}
	if instead != nil && instead(rw, r, c, nth) {
		return
	}
	http.StripPrefix(w.under, w.api).ServeHTTP(rw, r)
}

// does lets something else answer first, from now on.
func (w *pushCallWorld) does(instead func(rw http.ResponseWriter, r *http.Request, c pushCall, nth int) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.instead = instead
}

// asked are the requests since the last call: those that send, and those that look.
func (w *pushCallWorld) asked() (sends, looks []pushCall) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.calls {
		if c.send {
			sends = append(sends, c)
		} else {
			looks = append(looks, c)
		}
	}
	w.calls = nil
	return sends, looks
}

// at has where the API is and a token for it in the environment.
func (w *pushCallWorld) at(token string) []string {
	return []string{"FLYERBASE_MESSAGING_URL=" + w.URL + w.under, "FLYERBASE_TOKEN=" + token}
}

// run does what flyerbase messages does with these arguments, and of FLYERBASE_* with only these
// variables: in this process, or as a program of its own.
func (w *pushCallWorld) run(program bool, env []string, args ...string) (r lookDataRun) {
	w.Helper()
	if program {
		p := startStayProgram(w.T, env, append([]string{"messages"}, args...)...)
		r = w.ends(p, 30*time.Second)
	} else {
		r = w.here(env, args)
	}
	return w.looks(r)
}

// ends waits until a program has ended.
func (w *pushCallWorld) ends(p *stayProgram, within time.Duration) lookDataRun {
	w.Helper()
	select {
	case err := <-p.ended:
		if p.cmd.ProcessState == nil {
			w.Fatal(err)
		}
	case <-time.After(within):
		_ = p.cmd.Process.Kill()
		w.Fatalf("after %v flyerbase %q still goes on: %q %q", within, p.cmd.Args[1:], p.out.String(), p.errOut.String())
	}
	return lookDataRun{args: p.cmd.Args[1:], stdout: p.out.String(), stderr: p.errOut.String(), exit: p.cmd.ProcessState.ExitCode()}
}

// pushActs has every character that a terminal acts on: the control characters, and those that turn
// the direction of a text.
var pushActs = func() string {
	acts := []rune("\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069")
	for c := range rune(0xa0) {
		if c < ' ' || c >= 0x7f {
			acts = append(acts, c)
		}
	}
	return string(acts)
}()

// looks at what every run has to keep to.
func (w *pushCallWorld) looks(r lookDataRun) lookDataRun {
	w.Helper()
	r.quiet(w.T)
	if r.exit != 0 && strings.TrimSpace(r.stderr) == "" {
		w.Errorf("it ends with an error and doesn't say why: %v", r)
	}
	w.a.keeps(r.String())
	for _, c := range r.stdout + r.stderr {
		if c != '\n' && c != '\t' && strings.ContainsRune(pushActs, c) {
			w.Errorf("the output has the character %q, which a terminal acts on: %q %q", c, r.stdout, r.stderr)
			break
		}
	}
	return r
}

func (w *pushCallWorld) here(env, args []string) lookDataRun {
	w.Helper()
	for _, kv := range os.Environ() {
		if k, v, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "FLYERBASE_") {
			_ = os.Unsetenv(k)
			defer func() { _ = os.Setenv(k, v) }()
		}
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		_ = os.Setenv(k, v)
		defer func() { _ = os.Unsetenv(k) }()
	}
	// These stand in for the program's own outputs, so that whatever is printed is seen.
	var files [2]*os.File
	for i := range files {
		f, err := os.Create(filepath.Join(w.TempDir(), "out"))
		if err != nil {
			w.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		files[i] = f
	}
	r := lookDataRun{args: append([]string{"messages"}, args...)}
	func() {
		stdout, stderr := os.Stdout, os.Stderr
		defer func() { os.Stdout, os.Stderr = stdout, stderr }()
		os.Stdout, os.Stderr = files[0], files[1]
		ended := make(chan error, 1)
		go func() { ended <- messagesCmd(slices.Clone(args), files[0], files[1]) }()
		select {
		case err := <-ended:
			if err != nil { // as in main
				_, _ = fmt.Fprintln(os.Stderr, "flyerbase messages:", err)
				r.exit = 1
			}
		case <-time.After(time.Minute): // nothing here can stop it, and it would hold up the tests until their time is over
			panic(fmt.Sprintf("after a minute flyerbase %q still goes on", r.args))
		}
	}()
	for i, to := range []*string{&r.stdout, &r.stderr} {
		b, err := os.ReadFile(files[i].Name())
		if err != nil {
			w.Fatal(err)
		}
		*to = string(b)
	}
	return r
}

// pushArgs puts flags in any order after the command, and what else it takes anywhere between them.
// A flag's value is in one word with it or in the next.
func pushArgs(command string, others []string, flags ...[]string) []string {
	var words [][]string
	for _, f := range flags {
		f = slices.Clone(f)
		if rand.IntN(3) == 0 {
			f[0] = "-" + f[0]
		}
		if len(f) == 2 && rand.IntN(2) == 0 {
			f = []string{f[0] + "=" + f[1]}
		}
		words = append(words, f)
	}
	for _, o := range others {
		words = append(words, []string{o})
	}
	rand.Shuffle(len(words), func(i, j int) { words[i], words[j] = words[j], words[i] })
	return append([]string{command}, slices.Concat(words...)...)
}

// pushObject is what a program reads of a message.
type pushObject struct {
	ID        string
	Finished  any
	Devices   any
	Delivered any
	Failed    []struct{ Device, Error string }
}

// object reads the one object that -json prints, on a line of its own.
func (w *pushCallWorld) object(r lookDataRun) (o pushObject) {
	w.Helper()
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &fields); err != nil || strings.Count(r.stdout, "\n") != 1 || !strings.HasSuffix(r.stdout, "\n") {
		w.Fatalf("with -json it doesn't print one object on one line: %v: %v", err, r)
	}
	if err := dec.Decode(&o); err != nil {
		w.Fatalf("with -json it prints something else: %v: %v", err, r)
	}
	// Go takes a name in any letters, and other programs don't.
	var failed []map[string]any
	if raw, there := fields["failed"]; there && json.Unmarshal(raw, &failed) != nil {
		w.Errorf("with -json \"failed\" isn't a list of objects: %v", r)
	}
	for _, f := range append(failed, map[string]any{"device": "", "error": ""}) {
		if _, device := f["device"]; !device || f["error"] == nil {
			w.Errorf("with -json one of \"failed\" is %v, want its \"device\" and \"error\": %v", f, r)
		}
	}
	for name := range fields {
		if want := strings.ToLower(name); name != want && slices.Contains([]string{"id", "finished", "devices", "delivered", "failed"}, want) {
			w.Errorf("with -json a field is called %s, want %s: %v", name, want, r)
		}
	}
	return o
}

// known says whether the API has a message with this id.
func (w *pushCallWorld) known(id string) bool {
	w.Helper()
	p, _, err := w.env.Status(w.Context(), id)
	return err == nil && p != nil
}

// through waits until the worker is through with a message.
func (w *pushCallWorld) through(id string) {
	w.Helper()
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if p, _, err := w.env.Status(w.Context(), id); err != nil || time.Now().After(end) {
			w.Fatalf("message %s isn't finished: %+v, %v", id, p, err)
		} else if p != nil && p.Finished {
			return
		}
	}
}

// pushText is what somebody may write.
func pushText() string {
	return []string{"It works", "Jazz night, 8 pm", "  two \"quotes\" & <b>a tag</b>  ", "-5 °C tonight", "Zürich 🎷 で", "line one\nline two\t\\n", "a=b", "%d%s\u2028", "'$HOME'"}[rand.IntN(9)]
}

// Each message goes once to whom it is for, with the texts as they were given, and its id is printed.
func TestPushFromTerminalSend(t *testing.T) {
	w := newPushCallWorld(t)
	device, _ := w.phone("alice", "", nil)
	for i, to := range []struct {
		flag, value string
		want        messaging.Message
	}{
		{"-to-user", "alice", messaging.Message{UID: "alice"}},
		{"-to-user", "Bob O'Hara/42 é", messaging.Message{UID: "Bob O'Hara/42 é"}},
		{"-to-user", "-", messaging.Message{UID: "-"}},
		{"-to-topic", "match-12", messaging.Message{Topic: "match-12"}},
		{"-to-topic", "News_2027", messaging.Message{Topic: "News_2027"}},
		{"-to-device", device, messaging.Message{TokenID: device}},
	} {
		for _, texts := range [][2]string{{pushText(), pushText()}, {pushText(), ""}, {"", pushText()}} {
			flags := [][]string{{to.flag, to.value}}
			for j, name := range []string{"-title", "-body"} {
				if texts[j] != "" || rand.IntN(3) == 0 {
					flags = append(flags, []string{name, texts[j]})
				}
			}
			asJSON := rand.IntN(3) == 0
			if asJSON {
				flags = append(flags, []string{"-json"})
			}
			r := w.run(i%2 == 0 && texts[1] == "", w.at(w.is(pushService)), pushArgs("send", nil, flags...)...)
			sends, looks := w.asked()
			if r.exit != 0 || len(sends) != 1 || len(looks) != 0 {
				t.Errorf("it sends %d times and looks %d times, want once and not at all: %v", len(sends), len(looks), r)
				continue
			}
			var got messaging.Message
			if err := json.Unmarshal(sends[0].body, &got); err != nil || got.Notification == nil {
				t.Fatalf("it sends %s: %v", sends[0].body, err)
			}
			want := to.want
			want.Notification = &messaging.Notification{Title: texts[0], Body: texts[1]}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%v\nand sends %s, want %+v with %+q", r, sends[0].body, to.want, texts)
			}
			id := strings.TrimSuffix(r.stdout, "\n")
			if asJSON {
				id = w.object(r).ID
				var fields map[string]any
				if _ = json.Unmarshal([]byte(r.stdout), &fields); len(fields) != 1 {
					t.Errorf("without -wait nothing is known yet but the id: %v", r)
				}
			}
			if !w.known(id) {
				t.Errorf("%q isn't the id of the message: %v", id, r)
			}
		}
	}
}

// What can't be meant is refused, and then nothing is asked for: no message is sent by mistake.
func TestPushFromTerminalRefused(t *testing.T) {
	w := newPushCallWorld(t)
	dir := t.TempDir()
	file := func(name, text string) string {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, name)
	}
	token := file("token", w.is(pushService))
	user, title := []string{"-to-user", "alice"}, []string{"-title", "Hello"}
	for i, c := range []struct {
		command string
		others  []string
		flags   [][]string
		says    []string
	}{
		{"send", nil, [][]string{title}, []string{"-to-user", "-to-topic", "-to-device"}},
		{"send", nil, [][]string{user, {"-to-topic", "news"}, title}, []string{"-to-user", "-to-topic"}},
		{"send", nil, [][]string{{"-to-device", "d1"}, {"-to-topic", "news"}, title}, []string{"-to-device", "-to-topic"}},
		{"send", nil, [][]string{{"-to-device", "d1"}, user, title}, []string{"-to-device", "-to-user"}},
		{"send", nil, [][]string{user, {"-to-topic", "news"}, {"-to-device", "d1"}, title}, []string{"-to-"}},
		// A variable in a script can have nothing in it.
		{"send", nil, [][]string{{"-to-user", ""}, title}, []string{"-to-user"}},
		{"send", nil, [][]string{{"-to-topic", ""}, title}, []string{"-to-topic"}},
		{"send", nil, [][]string{{"-to-device", ""}, title}, []string{"-to-device"}},
		{"send", nil, [][]string{{"-to-device", ""}, user, title}, []string{"-to-device"}},
		{"send", nil, [][]string{user}, []string{"-title", "-body"}},
		{"send", nil, [][]string{user, {"-wait"}}, []string{"-title", "-body"}},
		{"send", nil, [][]string{user, {"-title", ""}, {"-body", ""}}, []string{"-title", "-body"}},
		{"send", []string{"night"}, [][]string{user, title}, []string{"night"}},
		{"send", nil, [][]string{user, title, {"-timeout", "5s"}}, []string{"-timeout", "-wait"}},
		{"send", nil, [][]string{user, title, {"-wait"}, {"-timeout", "0s"}}, []string{"-timeout"}},
		{"send", nil, [][]string{user, title, {"-wait"}, {"-timeout", "-5s"}}, []string{"-timeout"}},
		{"send", nil, [][]string{user, title, {"-wait"}, {"-timeout", "soon"}}, []string{"-timeout"}},
		{"send", nil, [][]string{user, title, {"-wait"}, {"-timeout", ""}}, []string{"-timeout"}},
		{"send", nil, [][]string{user, title, {"-text", "x"}}, []string{"-text"}},
		{"show", nil, nil, []string{"id"}},
		{"show", []string{""}, nil, []string{"id"}},
		{"show", []string{"01MAX", "01MAY"}, nil, []string{"id"}},
		{"show", []string{"01MAX"}, [][]string{user}, []string{"-to-user"}},
		{"show", []string{"01MAX"}, [][]string{{"-to-topic", "news"}}, []string{"-to-topic"}},
		{"show", []string{"01MAX"}, [][]string{{"-to-device", "d1"}}, []string{"-to-device"}},
		{"show", []string{"01MAX"}, [][]string{title}, []string{"-title"}},
		{"show", []string{"01MAX"}, [][]string{{"-body", "x"}}, []string{"-body"}},
		{"show", []string{"01MAX"}, [][]string{{"-wait"}}, []string{"-wait"}},
		{"show", []string{"01MAX"}, [][]string{{"-timeout", "5s"}}, []string{"-timeout"}},
		{"push", nil, [][]string{user, title}, []string{"flyerbase messages send", "flyerbase messages show"}},
		// The address and the sign-in, as with flyerbase data.
		{"send", nil, [][]string{user, title, {"-url", ""}}, []string{"address"}},
		{"send", nil, [][]string{user, title, {"-url", "localhost:8080"}}, []string{"localhost:8080"}},
		{"show", []string{"01MAX"}, [][]string{{"-url", "ftp://localhost"}}, []string{"ftp://localhost"}},
		{"send", nil, [][]string{user, title, {"-token-file", token}, {"-refresh-token-file", token}, {"-auth-url", w.a.URL}}, []string{"-token-file", "-refresh-token-file"}},
		{"show", []string{"01MAX"}, [][]string{{"-auth-url", w.a.URL}}, []string{"-auth-url", "-refresh-token-file"}},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", token}}, []string{"-auth-url"}},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", token}, {"-auth-url", ""}}, []string{"-auth-url"}},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", filepath.Join(dir, "none")}, {"-auth-url", w.a.URL}}, []string{filepath.Join(dir, "none")}},
		{"show", []string{"01MAX"}, [][]string{{"-token-file", filepath.Join(dir, "none")}}, []string{filepath.Join(dir, "none")}},
		{"send", nil, [][]string{user, title, {"-token-file", file("empty", " \n")}}, []string{filepath.Join(dir, "empty")}},
		{"send", nil, [][]string{user, title, {"-token-file", file("words", "not a token")}}, []string{filepath.Join(dir, "words")}},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", filepath.Join(dir, "words")}, {"-auth-url", w.a.URL}}, []string{filepath.Join(dir, "words")}},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", filepath.Join(dir, "empty")}, {"-auth-url", w.a.URL}}, []string{filepath.Join(dir, "empty")}},
		{"show", []string{"01MAX"}, [][]string{{"-refresh-token-file", ""}, {"-auth-url", w.a.URL}}, nil},
		{"send", nil, [][]string{user, title, {"-refresh-token-file", token}, {"-auth-url", "ftp://localhost"}}, []string{"ftp://localhost"}},
	} {
		r := w.run(i%6 == 0, w.at(w.is(pushService)), pushArgs(c.command, c.others, c.flags...)...)
		if r.exit == 0 || r.stdout != "" {
			t.Errorf("that isn't refused: %v", r)
		}
		for _, says := range c.says {
			if !strings.Contains(r.stderr, says) {
				t.Errorf("the error doesn't say %q: %v", says, r)
			}
		}
		sends, looks := w.asked()
		if n := len(w.a.all()); len(sends)+len(looks)+n != 0 {
			t.Errorf("it is refused, and the command has sent %d messages, looked %d times and asked for %d tokens: %v", len(sends), len(looks), n, r)
			w.a.set(func() { w.a.asked = nil })
		}
	}
	if r := w.run(true, w.at("")); r.exit == 0 || !strings.Contains(r.stderr, "flyerbase messages send") {
		t.Errorf("without a command: %v", r)
	}
	// What is in the environment can be as wrong as a flag.
	for _, c := range []struct{ name, value, says string }{
		{"FLYERBASE_TOKEN", "not a token", "$FLYERBASE_TOKEN"}, {"FLYERBASE_MESSAGING_URL", "localhost:8080", "localhost:8080"}, {"FLYERBASE_MESSAGING_URL", "ftp://localhost", "ftp://localhost"},
	} {
		for _, args := range [][]string{{"send", "-to-user=alice", "-title=Hello"}, {"show", "01MAX"}} {
			r := w.run(false, append(w.at(w.is(pushService)), c.name+"="+c.value), args...)
			sends, looks := w.asked()
			if r.exit == 0 || r.stdout != "" || !strings.Contains(r.stderr, c.says) || len(sends)+len(looks) != 0 {
				t.Errorf("with %s=%q it sends %d messages and looks %d times, want an error with %q: %v", c.name, c.value, len(sends), len(looks), c.says, r)
			}
		}
	}
}

// pushFailed is a push service's no.
func pushFailed(words string) error { return messaging.Permanent{Err: errors.New(words)} }

// pushLines are the lines about a message that has these devices, of which these failed.
func pushLines(first string, failed map[string]string) []string {
	lines := []string{first}
	for id, why := range failed {
		lines = append(lines, id+"\t"+why)
	}
	slices.Sort(lines[1:])
	return lines
}

// says wants exactly these lines. Those about devices can have any order.
func (w *pushCallWorld) says(r lookDataRun, exit int, want ...string) {
	w.Helper()
	got := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	from := len(got)
	for i, line := range got {
		if strings.Contains(line, "\t") {
			from = min(from, i)
		}
	}
	slices.Sort(got[from:])
	if r.exit != exit || !slices.Equal(got, want) || !strings.HasSuffix(r.stdout, "\n") {
		w.Errorf("%v\nwant exit status %d and\n%s", r, exit, strings.Join(want, "\n"))
	}
}

// With -wait the command stays until the message is finished, and says who got it.
func TestPushFromTerminalWait(t *testing.T) {
	w := newPushCallWorld(t)
	w.works()
	gone, large := messaging.ErrUnregistered, pushFailed("413 the message is too large")
	for i, c := range []struct {
		to    string
		fails []error // of each of its devices
	}{
		{"-to-user", []error{nil}},
		{"-to-topic", []error{nil, nil, nil, nil}},
		{"-to-user", []error{nil, large, gone, nil, nil}},
		{"-to-topic", []error{gone, large}},
		{"-to-device", []error{large}},
		{"-to-device", []error{nil}},
		{"-to-user", nil},
		{"-to-topic", nil},
	} {
		for _, asJSON := range [][]bool{{false}, {true}, {false, true}, {false}, {true}, {false}, {true, false}, {false}}[i] {
			to, failed := lookDataWord("to"), map[string]string{}
			var phones []string
			for _, err := range c.fails {
				uid, topic := to, ""
				if c.to == "-to-topic" {
					uid, topic = lookDataWord("u"), to
				}
				id, token := w.phone(uid, topic, err)
				if err != nil {
					failed[id] = err.Error()
				} else {
					phones = append(phones, token)
				}
				if c.to == "-to-device" {
					to = id
				}
			}
			flags := [][]string{{c.to, to}, {"-title", "Book fair"}, {"-wait"}}
			if asJSON {
				flags = append(flags, []string{"-json"})
			}
			if rand.IntN(2) == 0 {
				flags = append(flags, []string{"-timeout", "45s"})
			}
			n, exit := len(c.fails), min(len(failed), 1)
			began := time.Now()
			r := w.run(i%4 == 2, w.at(w.is(pushService)), pushArgs("send", nil, flags...)...)
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("the message is finished at once, and the command stays for %v: %v", took, r)
			}
			if sends, _ := w.asked(); len(sends) != 1 || exit == 1 && !strings.Contains(r.stderr, "sent") {
				t.Errorf("it sends %d times, want once, and that an error says that the message was sent: %v", len(sends), r)
			}
			var id string
			if asJSON {
				o := w.object(r)
				id = o.ID
				for _, f := range o.Failed {
					if why, there := failed[f.Device]; !there || f.Error != why {
						t.Errorf("%v\nand %s failed with %q", r, f.Device, failed[f.Device])
					}
				}
				if r.exit != exit || o.Finished != true || o.Devices != float64(n) || o.Delivered != float64(n-len(failed)) || len(o.Failed) != len(failed) || !strings.Contains(r.stdout, `"failed":[`) {
					t.Errorf("%v\nwant finished, %d devices, %d delivered, and exit status %d", r, n, n-len(failed), exit)
				}
			} else {
				id, _, _ = strings.Cut(r.stdout, "\n")
				first := fmt.Sprintf("finished: %d of %d devices got it", n-len(failed), n)
				if n == 0 {
					first = "finished: there was nobody to send it to"
				}
				w.says(r, exit, append([]string{id}, pushLines(first, failed)...)...)
			}
			if !w.known(id) {
				t.Errorf("%q isn't the message's id: %v", id, r)
			}
			w.phones.mu.Lock()
			for _, token := range phones {
				if d := w.phones.got[token]; len(d) != 1 || d[0].MessageID != id || d[0].Message.Notification.Title != "Book fair" {
					t.Errorf("a phone got %+v, want message %s once", d, id)
				}
			}
			w.phones.mu.Unlock()
		}
	}

	// A device can have two receipts, and has got the message if one of them has no error.
	for _, asJSON := range []bool{false, true} {
		for _, both := range [][2]string{{"503 try again", ""}, {"", "503 try again"}, {"503 try again", "503 try again"}} {
			w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, nth int) bool {
				if !c.send {
					lookDataReply(rw, http.StatusOK, pushLook(nth > 0, nil, messaging.Receipt{TokenID: "d1", Attempts: 1, Error: both[0]},
						messaging.Receipt{TokenID: "d2", Attempts: 1}, messaging.Receipt{TokenID: "d1", Attempts: 2, Error: both[1]}))
				}
				return !c.send
			})
			got, failed := 2, map[string]string{}
			if both[0] == both[1] {
				got, failed["d1"] = 1, both[0]
			}
			args := []string{"send", "-to-user=nobody", "-title=x", "-wait"}
			if asJSON {
				args = append(args, "-json")
			}
			r := w.run(false, w.at(w.is(pushService)), args...)
			if id, _, _ := strings.Cut(r.stdout, "\n"); !asJSON {
				w.says(r, 2-got, append([]string{id}, pushLines(fmt.Sprintf("finished: %d of 2 devices got it", got), failed)...)...)
			} else if o := w.object(r); r.exit != 2-got || o.Finished != true || o.Devices != 2.0 || o.Delivered != float64(got) || len(o.Failed) != 2-got {
				t.Errorf("one of two devices has the receipts %q: %v\nwant that %d got it", both, r, got)
			}
		}
	}
	w.does(nil)
	w.asked()

	// The id is there as soon as the message is sent, for whoever doesn't want to wait any more.
	goOn := w.phones.hold()
	defer goOn()
	uid := lookDataWord("to")
	device, _ := w.phone(uid, "", large)
	w.phone(uid, "", nil)
	p := startStayProgram(t, w.at(w.is(pushService)), "messages", "send", "-to-user", uid, "-body", "x", "-wait")
	var id string
	for end := time.Now().Add(15 * time.Second); id == ""; time.Sleep(10 * time.Millisecond) {
		if line, _, whole := strings.Cut(p.out.String(), "\n"); whole {
			id = line
		} else if time.Now().After(end) {
			t.Fatalf("15 s after it was started the command hasn't printed the message's id: %q %q", p.out.String(), p.errOut.String())
		}
	}
	if status, _, err := w.env.Status(t.Context(), id); err != nil || status == nil || status.Finished {
		t.Errorf("before the message is finished the command prints %q, want its id: %+v, %v", id, status, err)
	}
	goOn()
	w.says(w.looks(w.ends(p, 20*time.Second)), 1, id, "finished: 1 of 2 devices got it", device+"\t"+large.Error())
}

// pushLook is an answer to somebody who looks what became of a message.
func pushLook(finished any, devices any, receipts ...messaging.Receipt) map[string]any {
	a := map[string]any{"receipts": append([]messaging.Receipt{}, receipts...)}
	if finished != nil {
		a["finished"] = finished
	}
	if devices != nil {
		a["devices"] = devices
	}
	return a
}

// pushOdd are answers that can come from a service that is restarted, or from what is in front of it.
var pushOdd = []struct {
	name   string
	answer func(rw http.ResponseWriter, r *http.Request)
}{
	{"503", func(rw http.ResponseWriter, _ *http.Request) {
		lookDataReply(rw, http.StatusServiceUnavailable, map[string]string{"error": "try again later"})
	}},
	{"502 with a page", func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(rw, "<html>\x1b[31mbad gateway</html>")
	}},
	{"500", func(rw http.ResponseWriter, _ *http.Request) {
		lookDataReply(rw, http.StatusInternalServerError, map[string]string{"error": "internal error"})
	}},
	{"no answer", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
	{"half an answer", func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Length", "900")
		rw.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(rw, `{"receipts":[`)
		_ = http.NewResponseController(rw).Flush()
		panic(http.ErrAbortHandler)
	}},
	{"429", func(rw http.ResponseWriter, _ *http.Request) {
		lookDataReply(rw, http.StatusTooManyRequests, map[string]string{"error": "slow down"})
	}},
}

// It waits as long as somebody says, and looks now and then. What is over in a moment doesn't end it.
func TestPushFromTerminalPatience(t *testing.T) {
	w := newPushCallWorld(t) // without a worker, so that no message is ever finished
	uid := lookDataWord("to")
	device, _ := w.phone(uid, "", nil)
	other, _ := w.phone(uid, "", nil)
	text := []string{"send", "-to-user", uid, "-title", "Hello", "-wait"}
	// late runs it until the time is over that it may take.
	late := func(after time.Duration, more ...string) lookDataRun {
		t.Helper()
		w.asked()
		began := time.Now()
		r := w.run(false, w.at(w.is(pushService)), slices.Concat(text, []string{"-timeout", after.String()}, more)...)
		if took := time.Since(began); took < after || took > after+8*time.Second {
			t.Errorf("it stays for %v, want %v: %v", took, after, r)
		}
		if r.exit != 1 || !strings.Contains(r.stderr, "finished") || !strings.Contains(r.stderr, "sent") {
			t.Errorf("the message was sent and isn't finished, and that isn't the error: %v", r)
		}
		return r
	}

	r := late(1200 * time.Millisecond)
	id, _, _ := strings.Cut(r.stdout, "\n")
	w.says(r, 1, id, "not finished: 0 of 0 devices got it so far")
	sends, looks := w.asked()
	if !w.known(id) || len(sends) != 1 || len(looks) < 2 || len(looks) > 25 || looks[0].at.Sub(sends[0].at) > time.Second {
		t.Errorf("in 1.2 s it sends %d times and looks %d times, want once, and then at once and after 50 ms to 1 s each: %v", len(sends), len(looks), r)
	}

	// What it says then is what it saw last. The answers after that are lost.
	so := pushLook(false, nil, messaging.Receipt{TokenID: device, Attempts: 1}, messaging.Receipt{TokenID: other, Attempts: 3, Error: "503 try again"})
	odd := rand.Perm(len(pushOdd))
	for _, i := range odd[:2] {
		w.does(func(rw http.ResponseWriter, r *http.Request, c pushCall, nth int) bool {
			switch {
			case c.send:
				return false
			case nth == 0:
				lookDataReply(rw, http.StatusOK, so)
			default:
				pushOdd[i].answer(rw, r)
			}
			return true
		})
		if i != odd[0] {
			r := late(400*time.Millisecond, "-json")
			if o := w.object(r); !w.known(o.ID) || o.Finished != false || o.Devices != 2.0 || o.Delivered != 1.0 || len(o.Failed) != 1 || o.Failed[0].Device != other || o.Failed[0].Error != "503 try again" {
				t.Errorf("(%s) %v\nwant not finished, 2 devices, 1 delivered, and why %s failed", pushOdd[i].name, r, other)
			}
			continue
		}
		r := late(400 * time.Millisecond)
		id, _, _ := strings.Cut(r.stdout, "\n")
		w.says(r, 1, id, "not finished: 1 of 2 devices got it so far", other+"\t503 try again")
	}

	// The API can't say whether it is finished.
	w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, _ int) bool {
		if !c.send {
			lookDataReply(rw, http.StatusOK, pushLook(nil, nil))
		}
		return !c.send
	})
	if r := w.run(false, w.at(w.is(pushService)), append(text, "-timeout=300ms")...); r.exit != 1 || !strings.Contains(r.stderr, "finished") {
		t.Errorf("nobody knows whether the message is finished: %v", r)
	} else if id, _, _ := strings.Cut(r.stdout, "\n"); !w.known(id) {
		t.Errorf("%q isn't the message's id: %v", id, r)
	}
	w.asked()

	// An answer that is lost isn't the end: when the message is finished, the command knows.
	for _, odd := range pushOdd {
		var finished time.Time
		w.does(func(rw http.ResponseWriter, r *http.Request, c pushCall, nth int) bool {
			switch {
			case c.send:
				return false
			case nth == 0:
				odd.answer(rw, r)
			default:
				finished = time.Now()
				lookDataReply(rw, http.StatusOK, pushLook(true, 1, messaging.Receipt{TokenID: device, Attempts: 1}))
			}
			return true
		})
		r := w.run(false, w.at(w.is(pushService)), text...)
		id, _, _ := strings.Cut(r.stdout, "\n")
		w.says(r, 0, id, "finished: 1 of 1 devices got it")
		sends, looks := w.asked()
		if since := time.Since(finished); len(sends) != 1 || len(looks) != 2 || since > 5*time.Second {
			t.Errorf("(%s) it sends %d times and looks %d times, and ends %v after the last: %v", odd.name, len(sends), len(looks), since, r)
		}
		for i := 1; i < len(looks); i++ {
			// Go's own HTTP client asks again by itself when a connection that it kept is gone.
			if pause := looks[i].at.Sub(looks[i-1].at); pause < 50*time.Millisecond && odd.name != "no answer" || pause > 3*time.Second {
				t.Errorf("(%s) it looks again after %v, want 50 ms to 1 s", odd.name, pause)
			}
		}
	}

	// The time is for the whole command: what the API takes to send the message is a part of it.
	w.does(func(_ http.ResponseWriter, _ *http.Request, c pushCall, _ int) bool {
		if c.send {
			time.Sleep(1700 * time.Millisecond)
		}
		return false
	})
	r = late(2 * time.Second)
	sends, looks = w.asked()
	for _, c := range looks {
		if after := c.at.Sub(sends[0].at); after > 2700*time.Millisecond {
			t.Errorf("the message took 1.7 s to send, and with -timeout 2s the command looks what became of it after %v: %v", after, r)
			break
		}
	}

	// An API that says nothing at all doesn't keep it.
	for _, sending := range []bool{false, true} {
		w.does(func(_ http.ResponseWriter, r *http.Request, c pushCall, _ int) bool {
			if c.send == sending {
				select {
				case <-r.Context().Done():
				case <-time.After(20 * time.Second):
				}
			}
			return c.send == sending
		})
		began := time.Now()
		r := w.run(sending, w.at(w.is(pushService)), append(text, "-timeout=400ms")...)
		sends, _ := w.asked()
		if took := time.Since(began); r.exit != 1 || took < 400*time.Millisecond || took > 9*time.Second || len(sends) != 1 {
			t.Errorf("the API gives no answer (to what sends: %v): after %v and %d messages %v", sending, took, len(sends), r)
		}
		if id := strings.TrimSpace(r.stdout); sending && (id != "" || !strings.Contains(r.stderr, "may have been sent")) {
			t.Errorf("nobody knows whether that message was sent: %v", r)
		} else if id, _, _ := strings.Cut(id, "\n"); !sending && !w.known(id) {
			t.Errorf("the message was sent, and %q isn't its id: %v", id, r)
		}
	}

	// But a no is a no, also at the first look, when nothing is known but the id.
	for i, status := range []int{http.StatusForbidden, http.StatusUnauthorized, http.StatusBadRequest, http.StatusNotFound} {
		first, asJSON := i%2, i >= 2
		w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, nth int) bool {
			if !c.send && nth >= first {
				lookDataReply(rw, status, map[string]string{"error": "not any more"})
			}
			return !c.send && nth >= first
		})
		began := time.Now()
		args := slices.Concat(text, []string{"-timeout=1m"})
		if asJSON {
			args = append(args, "-json")
		}
		r := w.run(false, w.at(w.is(pushService)), args...)
		_, looks := w.asked()
		if took := time.Since(began); r.exit != 1 || took > 8*time.Second || len(looks) != first+1 || !strings.Contains(r.stderr, "not any more") || !strings.Contains(r.stderr, "sent") {
			t.Errorf("the API says %d, and after %v and %d looks %v\nwant its words, and that the message was sent", status, took, len(looks), r)
		}
		id, _, _ := strings.Cut(r.stdout, "\n")
		if asJSON {
			o := w.object(r)
			if id = o.ID; first == 0 && (o.Finished != nil || o.Devices != nil || o.Delivered != nil) {
				t.Errorf("it got nothing but a %d, and says %v", status, r)
			}
		}
		if !w.known(id) {
			t.Errorf("the message was sent, and %q isn't its id: %v", id, r)
		}
	}
}

// pushClose is a server at another address, which keeps no connection. Without one, a command that waits does nothing.
func pushClose(t *testing.T, h http.Handler) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Connection", "close")
		h.ServeHTTP(rw, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// The minute, and tokens that end again and again in it. Here the clock goes on whenever the command only waits.
func TestPushFromTerminalMinute(t *testing.T) {
	w := newPushCallWorld(t)
	w.most = 5000
	api, auth := pushClose(t, http.HandlerFunc(w.serve)), pushClose(t, w.a)
	heard := make(chan os.Signal, 1) // the first one who listens starts what listens, and that isn't for the clock below
	signal.Notify(heard, syscall.SIGHUP)
	defer signal.Stop(heard)
	// waits runs it, and says how long that takes by its own clock.
	waits := func(env []string, more ...string) (r lookDataRun, took time.Duration) {
		t.Helper()
		for _, kv := range append(env, "FLYERBASE_MESSAGING_URL="+api.URL+w.under) {
			k, v, _ := strings.Cut(kv, "=")
			t.Setenv(k, v)
		}
		r.args = append([]string{"messages", "send", "-to-user=nobody", "-title=x", "-wait"}, more...)
		synctest.Test(t, func(*testing.T) {
			var out, errOut bytes.Buffer
			began := time.Now()
			err := messagesCmd(slices.Clone(r.args[1:]), &out, &errOut)
			took = time.Since(began)
			if err != nil {
				_, _ = fmt.Fprintln(&errOut, "flyerbase messages:", err)
				r.exit = 1
			}
			r.stdout, r.stderr = out.String(), errOut.String()
		})
		return w.looks(r), took
	}
	for _, c := range []struct {
		more []string
		want time.Duration
	}{{nil, time.Minute}, {[]string{"-timeout=2m5s"}, 125 * time.Second}} {
		r, took := waits([]string{"FLYERBASE_TOKEN=" + w.is(pushService)}, c.more...)
		if r.exit != 1 || !strings.Contains(r.stderr, "sent") || took < c.want || took > c.want+time.Second {
			t.Errorf("the message is never finished, and the command stays for %v, want %v: %v", took, c.want, r)
		}
		seconds := int(c.want.Seconds())
		if _, looks := w.asked(); len(looks) < seconds-1 || len(looks) > 20*seconds+1 {
			t.Errorf("in %v it looks %d times, want 50 ms to 1 s between two looks", c.want, len(looks))
		}
	}

	// Its tokens are good for ten seconds, and the API takes some of them only for one look.
	file := w.a.file()
	w.a.set(func() { w.a.life, w.a.asked = 10, nil })
	ends := 0
	w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, nth int) bool {
		w.mu.Lock()
		over := w.over[c.token]
		w.mu.Unlock()
		if c.send || over {
			return false // the API itself says that this token isn't good
		}
		if nth%3 == 0 && ends < 7 {
			ends++
			w.expires(c.token)
		}
		lookDataReply(rw, http.StatusOK, pushLook(nth >= 45, nil))
		return true
	})
	r, _ := waits([]string{"FLYERBASE_TOKEN="}, "-refresh-token-file="+file, "-auth-url="+auth.URL+w.a.at)
	id, _, _ := strings.Cut(r.stdout, "\n")
	w.says(r, 0, id, "finished: there was nobody to send it to")
	if sends, looks := w.asked(); len(sends) != 1 || len(looks) < 46 || ends != 7 || len(w.a.all()) < 8 || !w.a.saved(file) {
		t.Errorf("%d tokens end while it waits, and it sends %d messages, looks %d times and asks for %d tokens: %v", ends, len(sends), len(looks), len(w.a.all()), r)
	}
}

// show says about a message that was sent before what -wait says.
func TestPushFromTerminalShow(t *testing.T) {
	w := newPushCallWorld(t)
	got := func(id string) messaging.Receipt { return messaging.Receipt{TokenID: id, Attempts: 1} }
	not := func(id, why string) messaging.Receipt { return messaging.Receipt{TokenID: id, Attempts: 3, Error: why} }
	gone := messaging.Receipt{TokenID: "d9", Attempts: 1, Error: "device token is no longer registered", Unregistered: true}
	for i, c := range []struct {
		look           map[string]any
		first          string
		finished       any
		devices, given int
		failed         map[string]string
	}{
		{pushLook(true, 3, got("d1"), got("d2"), got("d3")), "finished: 3 of 3 devices got it", true, 3, 3, nil},
		{pushLook(true, 1, got("d1")), "finished: 1 of 1 devices got it", true, 1, 1, nil},
		{pushLook(true, 3, not("d1", "400 invalid"), got("d2"), gone), "finished: 1 of 3 devices got it", true, 3, 1, map[string]string{"d1": "400 invalid", "d9": gone.Error}},
		{pushLook(true, 1, not("d1", "no apns provider is configured")), "finished: 0 of 1 devices got it", true, 1, 0, map[string]string{"d1": "no apns provider is configured"}},
		{pushLook(true, 0), "finished: there was nobody to send it to", true, 0, 0, nil},
		{pushLook(false, nil), "not finished: 0 of 0 devices got it so far", false, 0, 0, nil},
		{pushLook(false, nil, got("d1"), got("d2")), "not finished: 2 of 2 devices got it so far", false, 2, 2, nil},
		{pushLook(false, nil, not("d1", "x"), got("d2")), "not finished: 1 of 2 devices got it so far", false, 2, 1, map[string]string{"d1": "x"}},
		// The API can't say whether it is finished, for a message from before it kept track.
		{pushLook(nil, nil, got("d1")), "unknown whether it is finished: 1 of 1 devices got it so far", nil, 1, 1, nil},
		{pushLook(nil, nil, got("d1"), not("d2", "y")), "unknown whether it is finished: 1 of 2 devices got it so far", nil, 2, 1, map[string]string{"d2": "y"}},
		// A device can have two receipts, when a worker stopped before it had stored that it was through.
		{pushLook(true, 2, not("d1", "503 try again"), got("d2"), got("d1")), "finished: 2 of 2 devices got it", true, 2, 2, nil},
		{pushLook(true, 2, got("d1"), got("d2"), not("d1", "503 try again")), "finished: 2 of 2 devices got it", true, 2, 2, nil},
		{pushLook(true, 1, got("d1"), got("d1")), "finished: 1 of 1 devices got it", true, 1, 1, nil},
		{pushLook(true, 2, not("d1", "503 try again"), got("d2"), not("d1", "503 try again")), "finished: 1 of 2 devices got it", true, 2, 1, map[string]string{"d1": "503 try again"}},
		{pushLook(false, nil, not("d1", "503 try again"), got("d1")), "not finished: 1 of 1 devices got it so far", false, 1, 1, nil},
	} {
		id := lookDataWord("01")
		w.does(func(rw http.ResponseWriter, _ *http.Request, _ pushCall, _ int) bool {
			lookDataReply(rw, http.StatusOK, c.look)
			return true
		})
		w.says(w.run(i%5 == 0, w.at(w.is(pushService)), pushArgs("show", []string{id})...), 0, pushLines(c.first, c.failed)...)
		r := w.run(i%5 == 1, w.at(w.is(pushService)), pushArgs("show", []string{id}, []string{"-json"})...)
		o := w.object(r)
		for _, f := range o.Failed {
			if why, there := c.failed[f.Device]; !there || f.Error != why {
				t.Errorf("%v\nand %s failed with %q", r, f.Device, why)
			}
		}
		if r.exit != 0 || o.ID != id || o.Finished != c.finished || o.Devices != float64(c.devices) || o.Delivered != float64(c.given) ||
			len(o.Failed) != len(c.failed) || !strings.Contains(r.stdout, `"failed":[`) || strings.Contains(r.stdout, "finished") != (c.finished != nil) {
			t.Errorf("%v\nwant finished: %v, %d devices, %d delivered, and why %d failed", r, c.finished, c.devices, c.given, len(c.failed))
		}
		sends, looks := w.asked()
		if len(sends) != 0 || len(looks) != 2 || looks[0].id != id || looks[1].id != id {
			t.Errorf("show sends %d messages and looks %d times, want one look at %s each time: %+v", len(sends), len(looks), id, looks)
		}
	}

	// What isn't an answer of the API's says nothing about the message.
	odd := slices.Clone(pushOdd)
	odd = append(odd, struct {
		name   string
		answer func(rw http.ResponseWriter, r *http.Request)
	}{"a page", func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, "<html>sign in here</html>") }})
	for i, odd := range odd {
		w.does(func(rw http.ResponseWriter, r *http.Request, _ pushCall, _ int) bool {
			odd.answer(rw, r)
			return true
		})
		args := []string{"show", lookDataWord("01")}
		if i%2 == 0 {
			args = append(args, "-json")
		}
		r := w.run(false, w.at(w.is(pushService)), args...)
		status, _, _ := strings.Cut(odd.name, " ")
		if r.exit != 1 || r.stdout != "" || strings.Contains(r.stderr, "no message") || status > "4" && status < "6" && !strings.Contains(r.stderr, status) {
			t.Errorf("the API's answer is %s, and that says nothing about the message: %v", odd.name, r)
		}
	}
	w.asked()

	// These are the API's own answers.
	w.does(nil)
	device, _ := w.phone("alice", "", nil)
	first := strings.TrimSpace(w.run(false, w.at(w.is(pushService)), "send", "-to-user=alice", "-title=x").stdout)
	w.says(w.run(false, w.at(w.is(pushService)), "show", first), 0, "not finished: 0 of 0 devices got it so far")
	w.works()
	w.run(false, w.at(w.is(pushService)), "send", "-to-device", device, "-title=y", "-wait")
	w.through(first)
	w.says(w.run(false, w.at(w.is(pushService)), "show", first), 0, "finished: 1 of 1 devices got it")
	w.asked()

	// An id that no message has isn't one of a message that isn't finished. And whatever it has in it,
	// the command asks for this one or for none.
	other := first[:len(first)-1] + "0"
	if other == first {
		other = first[:len(first)-1] + "1"
	}
	for i, id := range []string{other, "01MAXKQZ7N5M4T2S9V8R6P3H1D", "a/b", "../devices/d1", "..", ".", "a?b=c", "a#b", "a%2Fb", "%", "é \u202e1", "\n", first + "/receipts?x=", " " + first} {
		for _, asJSON := range [][]string{{}, {"-json"}} {
			r := w.run(i == 1, w.at(w.is(pushService)), append([]string{"show", id}, asJSON...)...)
			_, looks := w.asked()
			if r.exit != 1 || r.stdout != "" || len(looks) > 1 || len(looks) == 1 && looks[0].id != id {
				t.Errorf("no message has the id %q: %v\nand the command asks for %+v", id, r, looks)
			}
			if i < 2 && (!strings.Contains(r.stderr, "no message") || !strings.Contains(r.stderr, id)) {
				t.Errorf("the error doesn't say that there is no message %s: %v", id, r)
			}
		}
	}
}

// A message that somebody has can't be taken back: the command sends it once, whatever the answer is.
func TestPushFromTerminalOnce(t *testing.T) {
	w := newPushCallWorld(t)
	device, _ := w.phone("alice", "", nil)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the command follows the API to another address, with the token %q: %s %s", r.Header.Get("Authorization"), r.Method, r.URL)
	}))
	defer elsewhere.Close()
	says := func(status int, body string, header ...string) func(http.ResponseWriter, *http.Request) {
		return func(rw http.ResponseWriter, _ *http.Request) {
			for i := 0; i < len(header); i += 2 {
				rw.Header().Set(header[i], header[i+1])
			}
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, body)
		}
	}
	const maybe, no, either = "maybe", "no", "either" // whether the message may be on its way
	for _, c := range []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		sent   string
		says   string
	}{
		{"no id", says(202, `{}`), maybe, ""},
		{"an empty id", says(202, `{"id":""}`), maybe, ""},
		{"a page", says(202, `<html>signed in</html>`), maybe, ""},
		{"nothing", says(202, ""), maybe, ""},
		{"400", says(400, `{"error":"invalid: topic \"a b\""}`), no, `invalid: topic "a b"`},
		{"401", says(401, `{"error":"invalid token"}`), no, "invalid token"},
		{"403", says(403, `{"error":"permission denied"}`), no, "permission denied"},
		{"404", says(404, `{"error":"not found"}`), no, "not found"},
		{"413", says(413, `too large`), no, "413"},
		{"429", says(429, `slow down`), no, "429"},
		{"302", says(302, "", "Location", elsewhere.URL+"/v1/messaging/messages"), either, ""},
		{"307", says(307, "", "Location", elsewhere.URL+"/v1/messaging/messages"), either, ""},
		{"308 to itself", says(308, "", "Location", w.under+"/v1/messaging/messages"), either, ""},
		{pushOdd[0].name, pushOdd[0].answer, maybe, "503"}, {pushOdd[1].name, pushOdd[1].answer, maybe, "502"}, {pushOdd[2].name, pushOdd[2].answer, maybe, "500"},
		{pushOdd[3].name, pushOdd[3].answer, maybe, ""}, {pushOdd[4].name, pushOdd[4].answer, maybe, ""},
	} {
		w.does(func(rw http.ResponseWriter, r *http.Request, _ pushCall, _ int) bool {
			c.answer(rw, r)
			return true
		})
		args := [][]string{{"-to-device", device}, {"-body", "x"}}
		if rand.IntN(2) == 0 {
			args = append(args, []string{"-wait"}, []string{"-timeout", "20s"})
		}
		if rand.IntN(2) == 0 {
			args = append(args, []string{"-json"})
		}
		began := time.Now()
		r := w.run(false, w.at(w.is(pushService)), pushArgs("send", nil, args...)...)
		sends, looks := w.asked()
		if r.exit != 1 || r.stdout != "" || len(sends) != 1 || len(looks) != 0 || time.Since(began) > 10*time.Second || !strings.Contains(r.stderr, c.says) {
			t.Errorf("(%s) it sends %d times and looks %d times, want one try and an error with %q: %v", c.name, len(sends), len(looks), c.says, r)
		}
		if may := strings.Contains(r.stderr, "may have been sent"); c.sent != either && may != (c.sent == maybe) {
			t.Errorf("(%s) whether the message may be on its way: %s, and that isn't what it says: %v", c.name, c.sent, r)
		}
	}

	// Nobody is there: nothing was sent.
	w.does(nil)
	shut := httptest.NewServer(nil)
	shut.Close()
	for _, at := range []string{strings.TrimPrefix(shut.URL, "http://"), "nobody.invalid", "255.255.255.255"} {
		r := w.run(at[:3] != "127", []string{"FLYERBASE_MESSAGING_URL=http://" + at, "NO_PROXY=*"}, "send", "-to-user=alice", "-title=x")
		if r.exit != 1 || r.stdout != "" || strings.Contains(r.stderr, "may have been") || !strings.Contains(r.stderr, at) {
			t.Errorf("nobody is at %s: %v", at, r)
		}
	}

	// Who looks what became of a message isn't sent on to somebody else either.
	for _, status := range []int{302, 307, 308} {
		w.does(func(rw http.ResponseWriter, r *http.Request, c pushCall, _ int) bool {
			if !c.send {
				says(status, "", "Location", elsewhere.URL+"/v1/messaging/messages/"+c.id+"/receipts")(rw, r)
			}
			return !c.send
		})
		r := w.run(false, w.at(w.is(pushService)), "send", "-to-device", device, "-title=x", "-wait", "-timeout=500ms")
		if id, _, _ := strings.Cut(r.stdout, "\n"); r.exit != 1 || !w.known(id) || !strings.Contains(r.stderr, "sent") {
			t.Errorf("the API points to another address, and nobody knows what became of the message: %v", r)
		}
		if r := w.run(false, w.at(w.is(pushService)), "show", "01MAX"); r.exit != 1 || r.stdout != "" || strings.Contains(r.stderr, "no message") {
			t.Errorf("the API points to another address, and that says nothing about the message: %v", r)
		}
	}
	w.asked()

	// The API's own no.
	for _, c := range []struct {
		args []string
		says string
	}{
		{[]string{"-to-topic", "a b", "-title", "x"}, "a b"},
		{[]string{"-to-device", "nobody-has-this", "-title", "x"}, ""},
		{[]string{"-to-user", "alice", "-body", strings.Repeat("long ", 1000)}, "4096"},
	} {
		r := w.run(false, w.at(w.is(pushService)), append([]string{"send"}, c.args...)...)
		if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, c.says) || strings.Contains(r.stderr, "may have been") {
			t.Errorf("that is refused, want an error with %q: %.600v", c.says, r)
		}
	}
	t.Setenv("FLYERBASE_TOKEN", w.is(pushService))
	w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, _ int) bool {
		if !c.send {
			lookDataReply(rw, http.StatusOK, pushLook(true, 1, messaging.Receipt{TokenID: device, Attempts: 1}))
		}
		return !c.send
	})
	send, show := []string{"send", "-to-user=alice", "-title=x"}, []string{"show", "01MAX"}
	for _, c := range []struct {
		lines int // that the output takes
		args  []string
		more  []string
	}{{0, send, nil}, {0, send, []string{"-json"}}, {0, send, []string{"-wait"}}, {1, send, []string{"-wait"}}, {0, send, []string{"-wait", "-json"}}, {0, show, nil}, {0, show, []string{"-json"}}} {
		args := append(slices.Concat(c.args, c.more), "-url", w.URL+w.under)
		if err := messagesCmd(args, &pushShut{c.lines}, io.Discard); err == nil || c.args[0] == "send" && !strings.Contains(err.Error(), "sent") {
			t.Errorf("flyerbase messages %q can print only %d lines, and says %v, want an error, and that a message was sent", args, c.lines, err)
		}
	}
}

// pushShut is an output that takes this many lines, and then nothing any more.
type pushShut struct{ lines int }

func (s *pushShut) Write(b []byte) (int, error) {
	if s.lines <= 0 {
		return 0, errors.New("no space left")
	}
	s.lines -= bytes.Count(b, []byte("\n"))
	return len(b), nil
}

// The rules decide who may send to whom, and who may see what became of it.
func TestPushFromTerminalRules(t *testing.T) {
	w := newPushCallWorld(t)
	w.works()
	alice, bob := w.is(caller.Claims{Sub: "alice"}), w.is(caller.Claims{Sub: "bob"})
	device, _ := w.phone("alice", "", nil)
	var id string
	for _, to := range []string{"-to-user=alice", "-to-device=" + device} {
		r := w.run(false, w.at(alice), "send", to, "-title", "To myself")
		if id = strings.TrimSpace(r.stdout); r.exit != 0 || !w.known(id) {
			t.Errorf("the rules let her, and %q isn't a message's id: %v", id, r)
		}
		w.asked()
		for _, who := range []string{bob, ""} {
			r := w.run(false, w.at(who), "send", to, "-title", "To her", "-wait")
			sends, looks := w.asked()
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "permission denied") || len(sends) != 1 || len(looks) != 0 {
				t.Errorf("the rules don't let them: %v", r)
			}
			if len(sends) == 1 && (sends[0].signed != (who != "") || sends[0].token != who) {
				t.Errorf("the request has the token %q, want %q", sends[0].token, who)
			}
		}
	}

	// She may send it, and not see what becomes of it.
	r := w.run(false, w.at(alice), "send", "-to-user=alice", "-title=x", "-wait")
	if at := strings.TrimSpace(r.stdout); r.exit != 1 || !w.known(at) || !strings.Contains(r.stderr, "permission denied") || !strings.Contains(r.stderr, "sent") {
		t.Errorf("want the message's id, that it was sent, and that she has no permission: %v", r)
	}
	if r := w.run(false, w.at(alice), "show", id); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "permission denied") {
		t.Errorf("want that she has no permission: %v", r)
	}
	w.through(id)
	w.says(w.run(false, w.at(w.is(pushService)), "show", id), 0, "finished: 1 of 1 devices got it")
}

// ask runs a command that is told in one of the ways that flyerbase data knows where the API is and
// who is there. What is in the environment beside a flag for the same doesn't count.
func (w *pushCallWorld) ask(program bool, file string, args ...string) lookDataRun {
	w.Helper()
	const nobody = "http://127.0.0.1:1"
	flags := [][]string{{"-refresh-token-file", file}}
	env := []string{"FLYERBASE_TOKEN=" + []string{"", "other-token", "a b"}[rand.IntN(3)], "FLYERBASE_DATA_URL=" + nobody}
	for _, c := range []struct{ flag, name, value string }{
		{"-url", "FLYERBASE_MESSAGING_URL", w.URL + w.under + []string{"", "/"}[rand.IntN(2)]}, {"-auth-url", "FLYERBASE_AUTH_URL", w.a.URL + w.a.at},
	} {
		if rand.IntN(2) == 0 {
			env = append(env, c.name+"="+c.value)
			continue
		}
		flags = append(flags, []string{c.flag, c.value})
		if rand.IntN(2) == 0 {
			env = append(env, c.name+"="+nobody)
		}
	}
	return w.run(program, env, append(args, slices.Concat(flags...)...)...)
}

// expires is the end of a token for the Messaging API.
func (w *pushCallWorld) expires(token string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.over[token] = true
}

// The sign-in is that of flyerbase data, and a message can take longer than a token is good.
func TestPushFromTerminalSignIn(t *testing.T) {
	w := newPushCallWorld(t)
	device, _ := w.phone("alice", "", nil)
	done := pushLook(true, 1, messaging.Receipt{TokenID: device, Attempts: 1})
	finishes := func(at int, before func(token string, nth int)) {
		w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, nth int) bool {
			w.mu.Lock()
			over := w.over[c.token]
			w.mu.Unlock()
			if c.send || over {
				return false // the API itself says that this token isn't good
			}
			if before != nil {
				before(c.token, nth)
			}
			if nth < at {
				lookDataReply(rw, http.StatusOK, pushLook(false, nil))
			} else {
				lookDataReply(rw, http.StatusOK, done)
			}
			return true
		})
	}
	send := []string{"send", "-to-device", device, "-title", "x", "-wait"}

	// A token in a file, with another one in the environment.
	finishes(1, nil)
	token, file := w.is(pushService), filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := w.run(false, []string{"FLYERBASE_TOKEN=" + w.is(caller.Claims{Sub: "bob"}), "FLYERBASE_MESSAGING_URL=http://127.0.0.1:1"}, append(send, "-token-file", file, "-url", w.URL+w.under)...)
	id, _, _ := strings.Cut(r.stdout, "\n")
	w.says(r, 0, id, "finished: 1 of 1 devices got it")
	sends, looks := w.asked()
	for _, c := range append(sends, looks...) {
		if c.token != token {
			t.Errorf("a request has the token %q, want that in the file", c.token)
		}
	}

	// Without an address it is the usual one.
	if usual, err := net.Listen("tcp", "localhost:8080"); err != nil {
		t.Logf("something else is at the usual address: %v", err)
	} else {
		there := &http.Server{ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			r.URL.Path = w.under + r.URL.Path
			w.serve(rw, r)
		})}
		go func() { _ = there.Serve(usual) }()
		for _, args := range [][]string{{"send", "-to-device", device, "-title", "x"}, {"show", id}} {
			r := w.run(false, []string{"FLYERBASE_TOKEN=" + token}, args...)
			if sends, looks := w.asked(); r.exit != 0 || len(sends)+len(looks) != 1 {
				t.Errorf("the API is at http://localhost:8080, and gets %d requests: %v", len(sends)+len(looks), r)
			}
		}
		_ = there.Close()
	}

	// The variable of the Data API isn't one of this command's.
	r = w.run(false, []string{"FLYERBASE_TOKEN=" + token, "FLYERBASE_DATA_URL=" + w.URL + w.under}, "show", id)
	if _, looks := w.asked(); len(looks) != 0 {
		t.Errorf("without $FLYERBASE_MESSAGING_URL it asks at $FLYERBASE_DATA_URL: %v", r)
	}

	// A refresh token: one token does for a short command.
	file = w.a.file()
	for i, args := range [][]string{send, {"show", id}, {"send", "-to-device", device, "-title", "x"}} {
		w.a.set(func() { w.a.asked = nil })
		finishes(1+i, nil)
		if r := w.ask(i == 0, file, args...); i != 1 && r.exit != 0 || i == 1 && !strings.HasPrefix(r.stdout, "not finished") {
			t.Errorf("with a refresh token: %v", r)
		}
		if n := len(w.a.all()); n != 1 || !w.a.saved(file) {
			t.Errorf("%s asks for a token %d times, want once, and that the file has the new refresh token (%v)", args[0], n, w.a.saved(file))
		}
		if at, err := os.Stat(file); err != nil || at.Mode().Perm()&0o077 != 0 {
			t.Errorf("others can read the new refresh token: %v, %v", at.Mode(), err)
		}
		w.asked()
	}

	// It goes on past the end of its tokens. It can learn of that by the clock, or from the API.
	for _, life := range []int{900, 1} {
		w.a.set(func() { w.a.life, w.a.asked = life, nil })
		finishes(3, func(token string, nth int) {
			if nth == 0 || nth == 2 && life > 1 {
				if life == 1 {
					time.Sleep(w.a.left(token) + 200*time.Millisecond)
				}
				w.expires(token)
			}
		})
		r := w.ask(false, file, send...)
		id, _, _ := strings.Cut(r.stdout, "\n")
		w.says(r, 0, id, "finished: 1 of 1 devices got it")
		sends, looks := w.asked()
		if n := len(w.a.all()); len(sends) != 1 || !w.known(id) || n < 2 || n > len(looks)+1 {
			t.Errorf("(tokens are good for %d s) it sends %d messages, looks %d times and asks for %d tokens: %v", life, len(sends), len(looks), n, r)
		}
		if !w.a.saved(file) {
			t.Error("the file doesn't have the new refresh token")
		}
	}

	// An Auth API that says nothing doesn't keep it longer than somebody wants to wait.
	w.a.set(func() { w.a.life, w.a.asked = 900, nil })
	for _, first := range []bool{true, false} { // whether it has no token yet, or needs another one while it waits
		if quiet := func(_ http.ResponseWriter, r *http.Request, _ int) bool {
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
			return true
		}; first {
			finishes(100, nil)
			w.a.failsWith(quiet)
		} else {
			finishes(100, func(token string, _ int) {
				w.a.failsWith(quiet)
				w.expires(token)
			})
		}
		began := time.Now()
		r := w.ask(false, file, append(send, "-timeout=600ms")...)
		w.a.failsWith(nil)
		sends, _ := w.asked()
		id, _, _ := strings.Cut(r.stdout, "\n")
		if took := time.Since(began); r.exit != 1 || took > 9*time.Second || strings.Contains(r.stderr, "may have been") {
			t.Errorf("the Auth API gives no answer, and after %v %v", took, r)
		} else if first && (len(sends) != 0 || r.stdout != "") || !first && (len(sends) != 1 || !w.known(id) || !strings.Contains(r.stderr, "sent")) {
			t.Errorf("the Auth API gives no answer (the first token: %v), %d messages are sent, and it doesn't say so: %v", first, len(sends), r)
		}
	}
	// It may have given a new refresh token to whoever didn't wait for it any more.
	file = w.a.file()

	// Another token that isn't taken either is the end, and so is none.
	w.a.set(func() { w.a.life, w.a.asked = 900, nil })
	w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, _ int) bool {
		if !c.send {
			lookDataReply(rw, http.StatusUnauthorized, map[string]string{"error": "invalid token, says the clock here"})
		}
		return !c.send
	})
	began := time.Now()
	r = w.ask(false, file, send...)
	sends, looks = w.asked()
	if n := len(w.a.all()); r.exit != 1 || n > 3 || len(sends) != 1 || len(looks) != 2 || !strings.Contains(r.stderr, "says the clock here") || !strings.Contains(r.stderr, "sent") || time.Since(began) > 15*time.Second {
		t.Errorf("no token is taken: after %v, %d looks and %d tokens %v", time.Since(began), len(looks), n, r)
	}
	finishes(100, func(token string, nth int) {
		if nth == 0 {
			w.a.failsWith(func(rw http.ResponseWriter, _ *http.Request, _ int) bool {
				stayNo(rw, http.StatusForbidden, "access_denied", "user disabled")
				return true
			})
			w.expires(token)
		}
	})
	began = time.Now()
	r = w.ask(false, file, send...)
	if id, _, _ := strings.Cut(r.stdout, "\n"); r.exit != 1 || !w.known(id) || !strings.Contains(r.stderr, "user disabled") || !strings.Contains(r.stderr, "sent") || time.Since(began) > 15*time.Second {
		t.Errorf("want the message's id, and soon the error that it was sent and that there is no other token: after %v %v", time.Since(began), r)
	}
	w.asked()
	r = w.ask(false, file, send...)
	if sends, looks := w.asked(); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "user disabled") || strings.Contains(r.stderr, "may have been") || len(sends)+len(looks) > 0 {
		t.Errorf("without a token nothing is sent: %v", r)
	}
}

// No token is printed, whoever repeats it, and nothing that a terminal acts on. Every device has one line.
func TestPushFromTerminalWords(t *testing.T) {
	w := newPushCallWorld(t)
	device, _ := w.phone("alice", "", nil)
	odd := "from " + pushActs + " to"
	// spelled wants each of these characters as an escape.
	spelled := func(said string) {
		t.Helper()
		short := map[rune]string{'\a': "a", '\b': "b", '\f': "f", '\n': "n", '\r': "r", '\t': "t", '\v': "v"}
		for _, c := range pushActs {
			hex := fmt.Sprintf("%04x", c)
			if low := strings.ToLower(said); !strings.Contains(low, `\u`+hex) && !strings.Contains(low, `\x`+hex[2:]) && (short[c] == "" || !strings.Contains(said, `\`+short[c])) {
				t.Errorf("the character %q isn't printed as an escape: %q", c, said)
				return
			}
		}
	}
	for i := range 4 {
		withRefresh, asJSON := i%2 == 0, i%3 == 0
		file := w.a.file()
		var had []string // every token that the command has had so far
		tokens := func(c pushCall) (said string) {
			w.a.set(func() {
				had = append(had, c.token)
				if withRefresh {
					had = append(had, w.a.refresh)
				}
				said = strings.Join([]string{"no", strings.Join(had, " nor "), "nor " + had[0] + ",", odd, "end"}, " ")
			})
			return said
		}
		ask := func(args ...string) lookDataRun {
			w.a.set(func() {
				if had = nil; withRefresh {
					had = append(had, w.a.refresh)
				}
			})
			if asJSON {
				args = append(args, "-json")
			}
			if withRefresh {
				return w.ask(i == 2, file, args...)
			}
			return w.run(i == 1, w.at(w.is(pushService)), args...)
		}
		send, show := []string{"send", "-to-device", device, "-title", "x", "-wait"}, []string{"show", lookDataWord("01")}
		for _, c := range []struct {
			what string // that repeats a token
			args []string
		}{{"send", send}, {"look", send}, {"receipt", send}, {"look", show}, {"receipt", show}} {
			sends := c.args[0] == "send"
			w.does(func(rw http.ResponseWriter, _ *http.Request, call pushCall, nth int) bool {
				switch {
				case call.send && c.what == "send":
					lookDataReply(rw, http.StatusBadRequest, map[string]string{"error": tokens(call)})
				case call.send:
					return false
				case sends && withRefresh && nth == 0: // so that there is an older one too
					w.expires(call.token)
					lookDataReply(rw, http.StatusUnauthorized, map[string]string{"error": tokens(call)})
				case c.what == "look":
					lookDataReply(rw, http.StatusForbidden, map[string]string{"error": tokens(call)})
				default:
					lookDataReply(rw, http.StatusOK, pushLook(true, 2, messaging.Receipt{TokenID: "d1 " + tokens(call), Error: tokens(call)}, messaging.Receipt{TokenID: "d2", Attempts: 1}))
				}
				return true
			})
			r := ask(c.args...)
			w.asked()
			seen, want := r.stderr, 1
			if c.what == "receipt" {
				if seen = r.stdout; !sends {
					want = 0
				}
				if lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n"); asJSON {
					if o := w.object(r); len(o.Failed) != 1 || !strings.Contains(o.Failed[0].Error, odd) || !strings.Contains(o.Failed[0].Device, odd) {
						t.Fatalf("a program doesn't read %q: %v", odd, r)
					}
				} else if line := lines[len(lines)-1]; len(lines) != 2+want || !strings.HasPrefix(line, "d1 no ") || strings.Count(line, "\t") != 1 {
					t.Errorf("want one line for the device, with one tab in it: %q", r.stdout)
				} else {
					id, why, _ := strings.Cut(line, "\t")
					spelled(id)
					spelled(why)
				}
			} else {
				spelled(seen)
			}
			for _, word := range []string{"no ", "nor ", "from ", " to end"} {
				if !strings.Contains(seen, word) {
					t.Errorf("(%s %s) %q isn't in what it says: %q", c.args[0], c.what, word, seen)
				}
			}
			if r.exit != want {
				t.Errorf("(%s %s) want exit status %d: %v", c.args[0], c.what, want, r)
			}
		}
	}

	// So is what the API says that a message's id is, and then it is asked for this one.
	id := "01 " + odd
	w.does(func(rw http.ResponseWriter, _ *http.Request, c pushCall, _ int) bool {
		if c.send {
			lookDataReply(rw, http.StatusAccepted, map[string]string{"id": id})
		} else {
			lookDataReply(rw, http.StatusOK, pushLook(true, 0))
		}
		return true
	})
	for i, more := range [][]string{nil, {"-json"}, {"-wait"}, {"-wait", "-json"}} {
		r := w.run(false, w.at(w.is(pushService)), append([]string{"send", "-to-user=alice", "-title=x"}, more...)...)
		_, looks := w.asked()
		if r.exit != 0 || i >= 2 && (len(looks) != 1 || looks[0].id != id) {
			t.Errorf("a message has the id %q, and the command asks for %+v: %v", id, looks, r)
		}
		if i%2 == 1 {
			if o := w.object(r); o.ID != id {
				t.Errorf("a message has the id %q, and a program reads %q", id, o.ID)
			}
		} else if n := strings.Count(r.stdout, "\n"); n != 1+i/2 {
			t.Errorf("want the message's id on one line: %v", r)
		} else {
			spelled(r.stdout)
		}
	}
}

// How to use it can be read in the command's help and in the guide.
func TestPushFromTerminalHelp(t *testing.T) {
	w := newPushCallWorld(t)
	flags := []string{"-url", "-token-file", "-refresh-token-file", "-auth-url", "-json", "-to-user", "-to-topic", "-to-device", "-title", "-body", "-wait", "-timeout"}
	for _, args := range [][]string{{"-h"}, {"-help"}, {"send", "-h"}, {"show", "-h"}} {
		r := w.here(nil, args)
		said := r.stdout + r.stderr
		if r.exit != 0 {
			t.Errorf("asked for help it fails: %v", r)
		}
		for _, word := range append([]string{"flyerbase messages send", "flyerbase messages show", "$FLYERBASE_MESSAGING_URL", "http://localhost:8080", "minute"}, flags...) {
			if !regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(word) + `($|[^\w-])`).MatchString(said) {
				t.Errorf("the help of flyerbase %q doesn't say %s: %s", r.args, word, said)
			}
		}
	}
	if sends, looks := w.asked(); len(sends)+len(looks) > 0 {
		t.Error("asked for help it asks the API")
	}
	p := startStayProgram(t, nil)
	if r := w.ends(p, 30*time.Second); !regexp.MustCompile(`(?m)^ +messages +\S.*\(flyerbase messages -h\)$`).MatchString(r.stdout + r.stderr) {
		t.Errorf("flyerbase doesn't list the command: %v", r)
	}
	guide, err := os.ReadFile("../../docs/messaging.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"flyerbase messages send ", "flyerbase messages show ", "FLYERBASE_MESSAGING_URL", "-to-user", "-to-topic", "-to-device", "-wait", "-timeout", "-json"} {
		if !strings.Contains(string(guide), word) {
			t.Errorf("docs/messaging.md doesn't say %s", word)
		}
	}
}

// The demo: Alice's phone gets a message and her old tablet doesn't, and nobody follows the new topic yet.
func TestPushFromTerminalDemo(t *testing.T) {
	w := newPushCallWorld(t)
	w.works()
	_, phone := w.phone("alice", "", nil)
	tablet, _ := w.phone("alice", "", messaging.ErrUnregistered)
	env := w.at(w.is(pushService))
	type shown struct {
		r    lookDataRun
		want string
	}
	var all []shown
	show := func(want string, args ...string) string {
		line := "$ flyerbase messages"
		for _, a := range args {
			if strings.Contains(a, " ") {
				a = `"` + a + `"`
			}
			line += " " + a
		}
		fmt.Println(line)
		p := startStayProgram(t, env, append([]string{"messages"}, args...)...)
		r := w.ends(p, 30*time.Second)
		fmt.Print(r.stdout, r.stderr, "\n")
		all = append(all, shown{r, want})
		id, _, _ := strings.Cut(r.stdout, "\n")
		return id
	}
	id := show("finished: 1 of 2 devices got it\n"+tablet+"\t", "send", "-to-user", "alice", "-title", "Book fair", "-body", "Doors open at ten", "-wait")
	w.phones.mu.Lock()
	for _, d := range w.phones.got[phone] {
		fmt.Printf("(Alice's phone shows: %s. %s.)\n\n", d.Message.Notification.Title, d.Message.Notification.Body)
	}
	got := len(w.phones.got[phone])
	w.phones.mu.Unlock()
	show("finished: 1 of 2 devices got it\n", "show", id)
	show("finished: there was nobody to send it to\n", "send", "-to-topic", "book-fair", "-title", "Anybody here?", "-wait")
	show("no message", "show", "01MAXKQZ7N5M4T2S9V8R6P3H1D")
	for i, s := range all {
		if s.r.exit != []int{1, 0, 0, 1}[i] || !strings.Contains(s.r.stdout+s.r.stderr, s.want) {
			t.Errorf("%v\nwant %q in it", s.r, s.want)
		}
	}
	if got != 1 {
		t.Errorf("Alice's phone got %d messages, want one", got)
	}
}
