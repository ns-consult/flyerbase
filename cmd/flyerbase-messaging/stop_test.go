package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of a server that is told to stop run flyerbase-messaging as a
// program of its own: it is this test binary, which stopRunVar turns into it.
const stopRunVar = "FLYERBASE_TEST_RUN_MESSAGING"

func init() {
	if os.Getenv(stopRunVar) != "" {
		main()
		os.Exit(0)
	}
}

const (
	// stopGrace is how long a server that is told to stop waits for its
	// requests, and in a pod it goes on taking some for stopLinger before.
	stopGrace  = 10 * time.Second
	stopLinger = 5 * time.Second
	// stopSlack is what the tests give a busy machine on top.
	stopSlack = 3 * time.Second
	// goOnWithin is how long another server may take to go on.
	goOnWithin = 5 * time.Second
)

// push is one request to the push service.
type push struct {
	device  string
	message string
	server  string // who sent it, by the VAPID key
	at      time.Time
}

// stopWorld is what the servers of a test have in common: NATS, a rules
// engine that allows everything, and a push service.
type stopWorld struct {
	t     *testing.T
	nats  string
	js    jetstream.JetStream
	env   messaging.Env
	rules *httptest.Server
	phone *httptest.Server
	key   *ecdh.PrivateKey
	auth  []byte
	end   chan struct{} // closed when the test is over

	mu      sync.Mutex
	servers map[string]string // VAPID public key -> name
	pushes  []push
	devices map[string]string // token id -> device
	// answer says what the push service does with a push: it answers when
	// the channel closes, and at once if it is nil.
	answer func(p push) <-chan struct{}
	// busy are devices whose next push is answered with a 503.
	busy map[string]bool
	// got counts the pushes that the push service took: message -> device.
	got map[string]map[string]int
	// stored counts how often a message was put into the stream.
	stored map[string]int
}

func newStopWorld(t *testing.T) *stopWorld {
	t.Helper()
	nc, js := testenv.NATS(t)
	w := &stopWorld{t: t, nats: nc.ConnectedUrl(), js: js, end: make(chan struct{}), servers: map[string]string{}, devices: map[string]string{}, busy: map[string]bool{}, got: map[string]map[string]int{}, stored: map[string]int{},
		env: messaging.Env{JS: js, Project: "p" + stopName(), Env: "dev", Source: "//test"}}
	if err := w.env.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err := nc.Subscribe(w.env.SendSubject(), func(m *nats.Msg) {
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			t.Errorf("a message that nobody can read: %v", err)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.stored[ev.ID]++
	})
	if err == nil {
		err = nc.Flush()
	}
	if err != nil {
		t.Fatal(err)
	}
	if w.key, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
		t.Fatal(err)
	}
	w.auth = make([]byte, 16)
	_, _ = rand.Read(w.auth)
	w.rules = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(rw, `{"decision":true,"context":{"id":"d1","rulesetRevision":"r1"}}`)
	}))
	t.Cleanup(w.rules.Close)
	w.phone = httptest.NewServer(http.HandlerFunc(w.receive))
	t.Cleanup(w.phone.Close)
	t.Cleanup(func() { close(w.end) })
	return w
}

func stopName() string { return strings.ToLower(rand.Text()[:8]) }

// receive is the push service.
func (w *stopWorld) receive(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	plain, err := messaging.DecryptWebPush(w.key, w.auth, body)
	var said struct {
		MessageID string `json:"messageId"`
	}
	if err != nil || json.Unmarshal(plain, &said) != nil {
		w.t.Errorf("a push that no browser can read: %v", err)
	}
	_, k, _ := strings.Cut(r.Header.Get("Authorization"), ", k=")
	w.mu.Lock()
	p := push{device: strings.TrimPrefix(r.URL.Path, "/"), message: said.MessageID, server: w.servers[k], at: time.Now()}
	w.pushes = append(w.pushes, p)
	var wait <-chan struct{}
	if w.answer != nil {
		wait = w.answer(p)
	}
	busy := w.busy[p.device]
	delete(w.busy, p.device)
	w.mu.Unlock()
	if busy {
		rw.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if wait != nil {
		select {
		case <-wait:
		case <-r.Context().Done():
			return
		case <-w.end:
			return
		}
	}
	w.mu.Lock()
	if w.got[p.message] == nil {
		w.got[p.message] = map[string]int{}
	}
	w.got[p.message][p.device]++
	w.mu.Unlock()
	rw.WriteHeader(http.StatusCreated)
}

// setAnswer sets what the push service does from now on. The function runs
// one call at a time.
func (w *stopWorld) setAnswer(f func(p push) <-chan struct{}) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.answer = f
}

// never is a push service that doesn't answer.
func (w *stopWorld) never(push) <-chan struct{} { return w.end }

func (w *stopWorld) sent() []push {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]push(nil), w.pushes...)
}

// pushesOf counts the pushes of a message that a server sent, and says when
// the first of them came.
func (w *stopWorld) pushesOf(server, message string) (n int, first time.Time) {
	for _, p := range w.sent() {
		if p.server == server && p.message == message {
			if n++; n == 1 {
				first = p.at
			}
		}
	}
	return n, first
}

// wait waits until ok, for up to 20 seconds.
func (w *stopWorld) wait(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("waited 20 s in vain: %s", what)
		}
	}
}

var stopOrigin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "tester"}

// topic registers n devices under a new topic.
func (w *stopWorld) topic(n int) string {
	w.t.Helper()
	topic := "t" + stopName()
	for i := range n {
		w.device(fmt.Sprintf("%s-%d", topic, i), topic, "")
	}
	return topic
}

// device registers a device, for a topic and a user if they are given.
func (w *stopWorld) device(name, topic, uid string) string {
	w.t.Helper()
	token := fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, w.phone.URL+"/"+name,
		base64.RawURLEncoding.EncodeToString(w.key.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(w.auth))
	reg, err := w.env.Register(w.t.Context(), messaging.WebPush, token, uid, stopOrigin)
	if err == nil && topic != "" {
		err = w.env.Subscribe(w.t.Context(), topic, reg.ID, stopOrigin)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.devices[reg.ID] = name
	return reg.ID
}

func (w *stopWorld) send(m messaging.Message) string {
	w.t.Helper()
	if m.Notification == nil {
		m.Notification = &messaging.Notification{Title: "Doors " + stopName()}
	}
	id, err := w.env.Send(w.t.Context(), m, stopOrigin)
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

// receipts are the devices of a message that have a receipt. A receipt that
// isn't a delivery, or a second one for a device, fails the test.
func (w *stopWorld) receipts(message string) map[string]bool {
	w.t.Helper()
	rcs, err := w.env.Receipts(w.t.Context(), message)
	if err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]bool{}
	for _, rc := range rcs {
		d := w.devices[rc.TokenID]
		if rc.Error != "" || out[d] {
			w.t.Fatalf("message %s has the receipt %+v, which is no delivery or not the only one of its device", message, rc)
		}
		out[d] = true
	}
	return out
}

// finished waits until a message is finished, with a receipt for each of n
// devices.
func (w *stopWorld) finished(message string, n int) {
	w.t.Helper()
	var p *messaging.Progress
	w.wait("message "+message+" is finished", func() bool {
		var err error
		if p, _, err = w.env.Status(w.t.Context(), message); err != nil {
			w.t.Fatal(err)
		}
		return p != nil && p.Finished
	})
	w.mu.Lock()
	took, stored := len(w.got[message]), w.stored[message]
	w.mu.Unlock()
	if took != n {
		w.t.Fatalf("message %s is finished, but the push service took it for %d devices of %d", message, took, n)
	}
	if stored != 1 {
		w.t.Fatalf("message %s was put into the stream %d times: handed back it is the same one still, with the tries that it has left", message, stored)
	}
	if got := len(w.receipts(message)); got != n || p.Devices == nil || *p.Devices != n {
		w.t.Fatalf("message %s is finished with %d receipts and says %+v, want %d devices", message, got, p, n)
	}
}

// consumer is the consumer that the servers' workers share.
func (w *stopWorld) consumer() *jetstream.ConsumerInfo {
	w.t.Helper()
	c, err := w.js.Consumer(w.t.Context(), w.env.MessagesStream(), messaging.Consumer)
	if err != nil {
		w.t.Fatal(err)
	}
	info, err := c.Info(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return info
}

// given waits a second for NATS to give n messages to a server. How long a
// worker's request at NATS lasts is up to the server: after a short one NATS
// keeps the message for the next server.
func (w *stopWorld) given(n int) {
	w.t.Helper()
	for end := time.Now().Add(time.Second); w.consumer().NumAckPending < n && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
}

// stopServer is a flyerbase-messaging that runs.
type stopServer struct {
	w    *stopWorld
	name string
	url  string
	pod  bool
	kill func(os.Signal) error
	log  *stopLog
	over chan struct{} // closed when it has ended
	err  error         // how it ended, once over is closed
	told time.Time
	left time.Time // when it ended
}

type stopLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *stopLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *stopLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type stopOpts struct {
	pod     bool   // as in Kubernetes, where it goes on taking requests for a while
	workers int    // 1 if it is 0
	nats    string // another way to NATS
	here    bool   // in the test's own process
}

// serve starts a server and waits until it answers.
func (w *stopWorld) serve(name string, o stopOpts) *stopServer {
	w.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		w.t.Fatal(err)
	}
	raw, _ := key.Bytes()
	pub, _ := key.PublicKey.Bytes()
	w.mu.Lock()
	w.servers[base64.RawURLEncoding.EncodeToString(pub)] = name
	w.mu.Unlock()
	file := filepath.Join(w.t.TempDir(), "vapid")
	if err := os.WriteFile(file, []byte(base64.RawURLEncoding.EncodeToString(raw)), 0o600); err != nil {
		w.t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		w.t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	if o.nats == "" {
		o.nats = w.nats
	}
	args := []string{"-addr", addr, "-nats", o.nats, "-rules", w.rules.URL, "-project", w.env.Project, "-env", w.env.Env,
		"-live-roles=false", "-trust-payload-header", "-vapid-key-file", file, "-vapid-subject", "mailto:ops@example.com",
		"-webpush-allow-http", "-workers", fmt.Sprint(max(o.workers, 1))}
	s := &stopServer{w: w, name: name, url: "http://" + addr, pod: o.pod, log: &stopLog{}, over: make(chan struct{})}
	if o.here {
		s.runHere(args)
	} else {
		s.start(args)
	}
	w.wait(name+" answers", func() bool {
		select {
		case <-s.over:
			w.t.Fatalf("%s ended before it was told to: %v\n%s", name, s.err, s.log)
		default:
		}
		res, err := http.Get(s.url + "/healthz")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	})
	return s
}

func (s *stopServer) start(args []string) {
	t := s.w.t
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, args...)
	for _, v := range os.Environ() {
		// The test may itself run in a pod.
		if k, _, _ := strings.Cut(v, "="); !strings.HasPrefix(k, "KUBERNETES_") && !strings.HasPrefix(k, "OTEL_") && !strings.HasPrefix(k, "FLYERBASE_") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, stopRunVar+"=1", "GORACE=atexit_sleep_ms=0")
	if s.pod {
		cmd.Env = append(cmd.Env, "KUBERNETES_SERVICE_HOST=127.0.0.1")
	}
	cmd.Stdout, cmd.Stderr = s.log, s.log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s.kill = cmd.Process.Signal
	go func() {
		s.err = cmd.Wait()
		s.left = time.Now()
		close(s.over)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-s.over
		if t.Failed() {
			t.Logf("%s said:\n%s", s.name, s.log)
		}
	})
}

// runHere runs the server in this process, so that the tests' coverage has
// its statements. Only one can run at a time.
func (s *stopServer) runHere(args []string) {
	t := s.w.t
	t.Helper()
	host := ""
	if s.pod {
		host = "127.0.0.1"
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	oldArgs, oldFlags := os.Args, flag.CommandLine
	os.Args = append([]string{"flyerbase-messaging"}, args...)
	flag.CommandLine = flag.NewFlagSet("flyerbase-messaging", flag.ContinueOnError)
	s.kill = func(sig os.Signal) error { return syscall.Kill(os.Getpid(), sig.(syscall.Signal)) }
	go func() {
		s.err = run()
		s.left = time.Now()
		close(s.over)
	}()
	t.Cleanup(func() {
		select {
		case <-s.over:
			os.Args, flag.CommandLine = oldArgs, oldFlags
		default:
			t.Error("the server in this process still runs")
		}
	})
}

// tell tells the server to stop, by one of the two signals that do.
func (s *stopServer) tell() {
	s.w.t.Helper()
	sig := syscall.SIGTERM
	if mathrand.IntN(4) == 0 {
		sig = syscall.SIGINT
	}
	s.told = time.Now()
	if err := s.kill(sig); err != nil {
		s.w.t.Fatal(err)
	}
}

// knows waits until a server in a pod knows that it is to stop: from then on
// each answer is the last on its connection.
func (s *stopServer) knows() {
	s.w.t.Helper()
	s.w.wait(s.name+" knows that it is to stop", func() bool {
		res, err := http.Get(s.url + "/healthz")
		if err != nil {
			s.w.t.Fatalf("a pod that is to stop doesn't take requests for %s any more: %v", stopLinger, err)
		}
		_ = res.Body.Close()
		return res.Close
	})
}

// ended waits until the server has ended. It must do so in time.
func (s *stopServer) ended() {
	s.w.t.Helper()
	limit := stopGrace
	if s.pod {
		limit += stopLinger
	}
	select {
	case <-s.over:
	case <-time.After(time.Until(s.told.Add(limit + stopSlack))):
		s.w.t.Fatalf("%s still runs %s after it was told to stop, and requests have %s", s.name, time.Since(s.told).Round(time.Second/10), limit)
	}
}

// goesOn checks that server went on with message within a few seconds after
// both it was there and before had ended.
func (w *stopWorld) goesOn(server *stopServer, there time.Time, message string, before *stopServer) {
	w.t.Helper()
	from := before.left
	if there.After(from) {
		from = there
	}
	for {
		n, first := w.pushesOf(server.name, message)
		switch {
		case n > 0 && first.Sub(from) <= goOnWithin:
			return
		case n > 0 || time.Since(from) > goOnWithin+time.Second:
			w.t.Fatalf("%s didn't go on with message %s within %s after %s had ended", server.name, message, goOnWithin, before.name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// api sends a message through a server's API. The body's last byte waits for
// finish.
func (s *stopServer) api(m messaging.Message, finish <-chan struct{}) (string, error) {
	raw, _ := json.Marshal(m)
	r, wr := io.Pipe()
	go func() {
		_, _ = wr.Write(raw[:len(raw)-1])
		if finish != nil {
			<-finish
		}
		_, _ = wr.Write(raw[len(raw)-1:])
		_ = wr.Close()
	}()
	req, err := http.NewRequest(http.MethodPost, s.url+"/v1/messaging/messages", r)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Jwt-Payload", base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"dora"}`)))
	client := &http.Client{Transport: &http.Transport{}, Timeout: 30 * time.Second}
	defer client.CloseIdleConnections()
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"id"`
	}
	if res.StatusCode != http.StatusAccepted || json.Unmarshal(body, &out) != nil || out.ID == "" {
		return "", fmt.Errorf("%s: %s", res.Status, body)
	}
	return out.ID, nil
}

// line is a way to NATS that can be held up.
type line struct {
	url      string
	mu       sync.Mutex
	up, down chan struct{} // closed while that direction is open
}

func (w *stopWorld) line() *line {
	w.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		w.t.Fatal(err)
	}
	open := make(chan struct{})
	close(open)
	ln := &line{url: "nats://" + l.Addr().String(), up: open, down: open}
	var conns sync.Map
	w.t.Cleanup(func() {
		_ = l.Close()
		conns.Range(func(c, _ any) bool { _ = c.(net.Conn).Close(); return true })
	})
	carry := func(to, from net.Conn, gate func() chan struct{}) {
		defer func() { _ = to.Close() }()
		buf := make([]byte, 64<<10)
		for {
			n, err := from.Read(buf)
			if n > 0 {
				select {
				case <-gate():
				case <-w.end:
					return
				}
				if _, err := to.Write(buf[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n, err := net.Dial("tcp", strings.TrimPrefix(w.nats, "nats://"))
			if err != nil {
				_ = c.Close()
				return
			}
			conns.Store(c, true)
			conns.Store(n, true)
			go carry(n, c, func() chan struct{} { ln.mu.Lock(); defer ln.mu.Unlock(); return ln.up })
			go carry(c, n, func() chan struct{} { ln.mu.Lock(); defer ln.mu.Unlock(); return ln.down })
		}
	}()
	return ln
}

// hold keeps back what the server says to NATS until release, and with both
// also what it is told.
func (l *line) hold(both bool) (release func()) {
	shut := make(chan struct{})
	l.mu.Lock()
	defer l.mu.Unlock()
	l.up = shut
	if both {
		l.down = shut
	}
	return func() { close(shut) }
}

// A message to many devices goes from server to server: each is told to stop
// in the middle of it.
func TestMessagesGoOnWhenAServerStops(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	const devices = 60
	topic := w.topic(devices)
	some := func() func(p push) <-chan struct{} {
		n := 5 + mathrand.IntN(8)
		return func(push) <-chan struct{} {
			if n--; n >= 0 {
				return nil
			}
			return w.end
		}
	}
	// It has answered some, and the others hang.
	middle := func(s *stopServer, message string, had map[string]bool) map[string]bool {
		t.Helper()
		var answered int
		w.wait(s.name+" is in the middle of the message", func() bool {
			n, _ := w.pushesOf(s.name, message)
			answered = len(w.receipts(message)) - len(had)
			return answered >= 5 && n == answered+16
		})
		return w.receipts(message)
	}
	// Who has a receipt by then gets nothing from the servers that follow.
	again := func(s *stopServer, message string, had map[string]bool) {
		t.Helper()
		for _, p := range w.sent() {
			if p.server == s.name && p.message == message && had[p.device] {
				t.Fatalf("%s sent the message to %s again, which had its receipt", s.name, p.device)
			}
		}
	}

	w.setAnswer(some())
	first := w.serve("first", stopOpts{})
	id := w.send(messaging.Message{Topic: topic})
	had1 := middle(first, id, nil)
	first.tell()
	first.ended()

	// Nobody else was there. The next one comes later.
	w.setAnswer(some())
	second := w.serve("second", stopOpts{})
	w.goesOn(second, time.Now(), id, first)
	had2 := middle(second, id, had1)
	again(second, id, had1)

	// As in a rolling update: the next one is there before this one goes.
	third := w.serve("third", stopOpts{})
	there := time.Now()
	w.setAnswer(nil)
	uid, one := "u"+stopName(), "d"+stopName()
	alone := w.device(one, "", uid)
	second.tell()
	second.ended()
	w.goesOn(third, there, id, second)
	w.finished(id, devices)
	again(third, id, had2)
	for _, m := range []messaging.Message{{UID: uid}, {TokenID: alone}} {
		w.finished(w.send(m), 1)
	}
	for _, s := range []*stopServer{first, second} {
		if n, _ := w.pushesOf(s.name, id); n == 0 {
			t.Fatalf("%s had no part in it", s.name)
		}
	}
	third.tell()
	third.ended()
	if third.err != nil || third.left.Sub(third.told) > stopSlack {
		t.Fatalf("a server with nothing to do ended after %s with %v, want at once and without an error", third.left.Sub(third.told), third.err)
	}
}

// Its workers are all busy, and more messages wait. While it still takes
// requests, it begins none of the messages.
func TestStoppingServerTakesNoNewMessage(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	w.setAnswer(w.never)
	first := w.serve("first", stopOpts{pod: true, workers: 3})
	var begun, later []string
	for range 3 {
		begun = append(begun, w.send(messaging.Message{Topic: w.topic(2)}))
	}
	for _, id := range begun {
		w.wait("the first server is at each of three messages", func() bool { n, _ := w.pushesOf("first", id); return n == 2 })
	}
	topic := w.topic(1)
	for range 2 {
		later = append(later, w.send(messaging.Message{Topic: topic}))
	}
	first.tell()
	first.knows()
	// It still takes a request, and the message is for another server.
	id, err := first.api(messaging.Message{Topic: topic, Data: map[string]string{"gate": "7"}}, nil)
	if err != nil {
		t.Fatalf("a request in the first %s: %v", stopLinger, err)
	}
	later = append(later, id, w.send(messaging.Message{Topic: topic}))
	first.ended()
	for _, id := range later {
		if n, _ := w.pushesOf("first", id); n != 0 {
			t.Fatalf("it began message %s after it was told to stop", id)
		}
	}
	for _, id := range begun {
		if n, _ := w.pushesOf("first", id); n > 2 {
			t.Fatalf("it began message %s anew after it was told to stop", id)
		}
	}
	w.setAnswer(nil)
	second := w.serve("second", stopOpts{workers: 2})
	there := time.Now()
	for _, id := range begun {
		w.goesOn(second, there, id, first)
		w.finished(id, 2)
	}
	for _, id := range later {
		w.goesOn(second, there, id, first)
		w.finished(id, 1)
	}
}

// However many workers it has, whomever a message is for, and whether its push
// waits for an answer or for another try: each worker hands back its own.
func TestEachWorkerHandsBackItsMessage(t *testing.T) {
	t.Parallel()
	t.Run("answered right before", answerRightBeforeTheStopIsStored)
	for range 3 {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			w := newStopWorld(t)
			// One device of a topic and one of a user are to answer just before.
			early := make(chan struct{})
			w.setAnswer(func(p push) <-chan struct{} {
				if strings.HasPrefix(p.device, "early") || strings.HasSuffix(p.device, "-0") {
					return early
				}
				return w.end
			})
			line := w.line()
			first := w.serve("first", stopOpts{workers: 8, nats: line.url})
			uid, busy := "u"+stopName(), "d"+stopName()
			w.device("early"+stopName(), "", uid)
			w.device("b"+stopName(), "", uid)
			sends := []struct {
				m messaging.Message
				n int
			}{
				{messaging.Message{Topic: w.topic(9)}, 9},
				{messaging.Message{UID: uid}, 2},
				{messaging.Message{TokenID: w.device("c"+stopName(), "", uid+"2")}, 1},
				{messaging.Message{TokenID: w.device(busy, "", "")}, 1},
			}
			mathrand.Shuffle(3, func(i, j int) { sends[i], sends[j] = sends[j], sends[i] })
			w.mu.Lock()
			w.busy[busy] = true
			w.mu.Unlock()
			var ids []string
			for _, s := range sends {
				id := w.send(s.m)
				ids = append(ids, id)
				w.wait("the first server is at the message", func() bool { n, _ := w.pushesOf("first", id); return n == s.n })
			}
			// NATS is slow to take their receipts, for as long as it takes to
			// tell the server to stop.
			release := line.hold(true)
			close(early)
			time.Sleep(200 * time.Millisecond)
			first.tell()
			time.Sleep(time.Second)
			release()
			first.ended()
			had := map[string]map[string]bool{}
			for _, id := range ids {
				had[id] = w.receipts(id)
			}
			// What the push service had answered before has its receipt.
			for i, id := range ids {
				if s := sends[i]; (s.m.Topic != "" || s.m.UID != "") && len(had[id]) != 1 {
					t.Fatalf("message %s has %d receipts when the server has ended, want the one of the push that was answered before it was told to stop", id, len(had[id]))
				}
			}
			w.setAnswer(nil)
			second := w.serve("second", stopOpts{})
			there := time.Now()
			for i, id := range ids {
				w.goesOn(second, there, id, first)
				w.finished(id, sends[i].n)
				for _, p := range w.sent() {
					if p.server == "second" && p.message == id && had[id][p.device] {
						t.Fatalf("%s got message %s again, and had its receipt", p.device, id)
					}
				}
			}
		})
	}
}

// Most of its workers have nothing to do. The message that one of them hands
// back is for another server, not for them: each time that they get it is one of
// its few tries.
func TestIdleWorkersLeaveAMessageToOthers(t *testing.T) {
	t.Parallel()
	for _, workers := range []int{4, 8, 24} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			t.Parallel()
			w := newStopWorld(t)
			first := w.serve("first", stopOpts{workers: workers})
			w.setAnswer(w.never)
			id := w.send(messaging.Message{Topic: w.topic(3)})
			w.wait("the first server is at the message", func() bool { n, _ := w.pushesOf("first", id); return n == 3 })
			first.tell()
			first.ended()
			if n, _ := w.pushesOf("first", id); n != 3 {
				t.Fatalf("it began the message anew after it was told to stop: %d pushes for 3 devices", n)
			}
			w.setAnswer(nil)
			second := w.serve("second", stopOpts{workers: workers})
			w.goesOn(second, time.Now(), id, first)
			w.finished(id, 3)
		})
	}
}

// A request that the server has begun is answered, however its workers are.
func TestStoppingServerAnswersItsRequests(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	w.setAnswer(w.never)
	first := w.serve("first", stopOpts{workers: 3})
	topic := w.topic(1)
	busy := w.send(messaging.Message{Topic: topic})
	w.wait("the server is at a message", func() bool { n, _ := w.pushesOf("first", busy); return n == 1 })
	type answer struct {
		id  string
		err error
	}
	got, finish := make(chan answer, 1), make(chan struct{})
	go func() {
		id, err := first.api(messaging.Message{Topic: topic, Data: map[string]string{"gate": "8"}}, finish)
		got <- answer{id, err}
	}()
	time.Sleep(300 * time.Millisecond) // the server has its beginning
	first.tell()
	time.Sleep(8 * time.Second)
	select {
	case <-first.over:
		t.Fatalf("the server ended after %s, with a request that it hadn't answered", first.left.Sub(first.told))
	default:
	}
	close(finish)
	a := <-got
	if a.err != nil {
		t.Fatalf("a request that it had begun: %v", a.err)
	}
	first.ended()
	if n, _ := w.pushesOf("first", a.id); n != 0 {
		t.Fatal("it began a message after it was told to stop")
	}
	w.setAnswer(nil)
	second := w.serve("second", stopOpts{})
	there := time.Now()
	for _, id := range []string{busy, a.id} {
		w.goesOn(second, there, id, first)
		w.finished(id, 1)
	}
}

// A pod takes requests for five seconds more, also if none of its workers has
// anything to do, and what it has begun by then has ten seconds from there.
func TestStoppingPodTakesRequests(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	first := w.serve("first", stopOpts{pod: true, workers: 1 + mathrand.IntN(3)})
	topic := w.topic(1)
	first.tell()
	first.knows()
	var ids []string
	for n := 0; time.Since(first.told) < stopLinger-700*time.Millisecond; n++ {
		id, err := first.api(messaging.Message{Topic: topic, Data: map[string]string{"n": fmt.Sprint(n)}}, nil)
		if err != nil {
			t.Fatalf("a request %s after a pod was told to stop: %v", time.Since(first.told).Round(time.Second/10), err)
		}
		ids = append(ids, id)
		time.Sleep(300 * time.Millisecond)
	}
	finish := make(chan struct{})
	time.AfterFunc(time.Until(first.told.Add(stopLinger+7*time.Second)), func() { close(finish) })
	id, err := first.api(messaging.Message{Topic: topic, Data: map[string]string{"n": "last"}}, finish)
	if err != nil {
		t.Fatalf("a request that the pod had begun in time, and that took %s from its stop: %v", time.Since(first.told).Round(time.Second/10), err)
	}
	ids = append(ids, id)
	first.ended()
	if first.err != nil {
		t.Fatalf("it had only requests to answer, and did, but it ends with %v", first.err)
	}
	second := w.serve("second", stopOpts{workers: 3})
	there := time.Now()
	for _, id := range ids {
		if n, _ := w.pushesOf("first", id); n != 0 {
			t.Fatalf("it began message %s after it was told to stop", id)
		}
		w.goesOn(second, there, id, first)
		w.finished(id, 1)
	}
}

// Neither a push service nor a NATS that doesn't answer keeps it from ending.
func TestStoppingServerEndsInTime(t *testing.T) {
	t.Parallel()
	t.Run("all at once", stoppingServerWaitsForAllAtOnce)
	w := newStopWorld(t)
	w.setAnswer(w.never)
	first := w.serve("first", stopOpts{pod: true})
	id := w.send(messaging.Message{Topic: w.topic(20)})
	w.wait("the first server is at the message", func() bool { n, _ := w.pushesOf("first", id); return n == 16 })
	first.tell()
	first.ended()

	line := w.line()
	second := w.serve("second", stopOpts{nats: line.url, workers: 2})
	w.goesOn(second, time.Now(), id, first)
	w.wait("the second server is at the message", func() bool { n, _ := w.pushesOf("second", id); return n == 16 })
	release := line.hold(true)
	defer release()
	second.tell()
	second.ended()
}

// It waits for all of them at once: a request that never ends, and workers that
// NATS doesn't answer.
func stoppingServerWaitsForAllAtOnce(t *testing.T) {
	t.Parallel()
	var took time.Duration
	for range 3 { // the machine may be the one that is late
		w := newStopWorld(t)
		w.setAnswer(w.never)
		line := w.line()
		first := w.serve("first", stopOpts{nats: line.url, workers: 2})
		id := w.send(messaging.Message{Topic: w.topic(20)})
		w.wait("the server is at a message", func() bool { n, _ := w.pushesOf("first", id); return n == 16 })
		never := make(chan struct{})
		go func() { _, _ = first.api(messaging.Message{Topic: "nobody"}, never) }()
		time.Sleep(300 * time.Millisecond) // the server has its beginning
		release := line.hold(true)
		first.tell()
		first.ended()
		close(never)
		release()
		if took = first.left.Sub(first.told); took < stopGrace+time.Second {
			return
		}
	}
	t.Fatalf("it ended %s after it was told to stop, and requests and workers have %s together", took, stopGrace)
}

// A server that is killed leaves its message for five minutes, as ever. One
// that is told to stop afterwards hands on its own.
func TestKilledServerLeavesItsMessage(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	w.setAnswer(w.never)
	first := w.serve("first", stopOpts{})
	lost := w.send(messaging.Message{Topic: w.topic(3)})
	w.wait("the first server is at the message", func() bool { n, _ := w.pushesOf("first", lost); return n == 3 })
	second := w.serve("second", stopOpts{})
	if err := first.kill(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	<-first.over
	own := w.send(messaging.Message{Topic: w.topic(2)})
	w.wait("the second server is at its message", func() bool { n, _ := w.pushesOf("second", own); return n == 2 })
	if c := w.consumer().Config; c.AckWait != 5*time.Minute || c.MaxDeliver != 5 || c.AckPolicy != jetstream.AckExplicitPolicy {
		t.Fatalf("the workers' consumer waits %s for a server that says nothing and gives a message out %d times, want 5m and 5", c.AckWait, c.MaxDeliver)
	}
	w.setAnswer(nil)
	third := w.serve("third", stopOpts{workers: 2})
	there := time.Now()
	second.tell()
	second.ended()
	w.goesOn(third, there, own, second)
	w.finished(own, 2)
	time.Sleep(time.Until(there.Add(3 * time.Second)))
	for _, s := range []string{"second", "third"} {
		if n, _ := w.pushesOf(s, lost); n != 0 {
			t.Fatalf("the %s server went on with the message of a killed one, which could have been at it still", s)
		}
	}
	if c := w.consumer(); c.Config.AckWait != 5*time.Minute || c.NumAckPending != 1 {
		t.Fatalf("after a server has stopped the consumer waits %s and has %d messages on their way, want 5m and the killed server's", c.Config.AckWait, c.NumAckPending)
	}
}

// A message that NATS gives the server at the very moment in which it is told
// to stop is handed on too, whether or not another worker is busy.
func TestMessageAtTheMomentOfTheStop(t *testing.T) {
	w := newStopWorld(t)
	line := w.line()
	answer := make(chan struct{})
	w.setAnswer(func(push) <-chan struct{} { return answer })
	first := w.serve("first", stopOpts{pod: true, workers: 2, nats: line.url, here: true})
	topic := w.topic(1)
	busy := w.send(messaging.Message{Topic: topic})
	w.wait("one worker is at a message and the other asks for one", func() bool {
		n, _ := w.pushesOf("first", busy)
		return n == 1 && w.consumer().NumWaiting == 1
	})
	release := line.hold(false)
	first.tell()
	first.knows()
	time.Sleep(200 * time.Millisecond)
	id := w.send(messaging.Message{Topic: topic})
	w.given(2)
	time.Sleep(100 * time.Millisecond)
	release()
	time.Sleep(300 * time.Millisecond)
	close(answer)
	first.ended()
	if n, _ := w.pushesOf("first", id); n != 0 {
		t.Fatal("it began a message after it was told to stop")
	}
	second := w.serve("second", stopOpts{})
	w.goesOn(second, time.Now(), id, first)
	w.finished(id, 1)
	w.finished(busy, 1)
}

// stopStreams tells a worker to stop just before it stores what became of a
// device.
type stopStreams struct {
	jetstream.JetStream
	sends string
	stop  context.CancelFunc
}

func (s *stopStreams) PublishMsg(ctx context.Context, m *nats.Msg, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if m.Subject != s.sends {
		s.stop()
	}
	return s.JetStream.PublishMsg(ctx, m, opts...)
}

func (s *stopStreams) Publish(ctx context.Context, subject string, data []byte, opts ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return s.PublishMsg(ctx, &nats.Msg{Subject: subject, Data: data}, opts...)
}

// What the push service has answered is stored, also if the worker is told to
// stop right after the answer. The device would get the message again if not.
func answerRightBeforeTheStopIsStored(t *testing.T) {
	t.Parallel()
	for range 5 {
		w := newStopWorld(t)
		id := w.send(messaging.Message{TokenID: w.device("d"+stopName(), "", "")})
		ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
		env := w.env
		env.JS = &stopStreams{JetStream: w.js, sends: w.env.SendSubject(), stop: stop}
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		_ = (&messaging.Worker{Env: env, Providers: map[string]messaging.Provider{messaging.WebPush: &messaging.WebPushProvider{Key: key, Subject: "mailto:ops@example.com", AllowHTTP: true}}}).Run(ctx)
		stop()
		if n, had := len(w.sent()), len(w.receipts(id)); n != 1 || had != 1 {
			t.Fatalf("a worker that is told to stop right after a push was answered sent %d pushes and stored %d receipts, want one of each", n, had)
		}
	}
}

// So is one that comes when no worker of the server has anything to do.
func TestMessageAtTheMomentOfAnIdleStop(t *testing.T) {
	t.Parallel()
	for i, workers := range []int{1, 1, 3, 3, 12, 12, 4, 2} {
		t.Run(fmt.Sprint(workers), func(t *testing.T) {
			t.Parallel()
			w := newStopWorld(t)
			line := w.line()
			first := w.serve("first", stopOpts{workers: workers, nats: line.url})
			w.wait("the workers ask for messages", func() bool {
				c, err := w.js.Consumer(t.Context(), w.env.MessagesStream(), messaging.Consumer)
				return err == nil && c.CachedInfo().NumWaiting == workers
			})
			topic := w.topic(2)
			release := line.hold(true)
			first.tell()
			// A worker's request at NATS may be a short one: some get the message
			// right away. A long one has it later too, while NATS is slow for a
			// while, which is no more than the server waits.
			later := i%3 != 0
			if later {
				time.Sleep(600 * time.Millisecond)
			}
			id := w.send(messaging.Message{Topic: topic})
			w.given(1)
			time.Sleep(20 * time.Millisecond)
			if later && i%2 == 1 {
				time.Sleep(time.Until(first.told.Add(2500 * time.Millisecond)))
			}
			release()
			first.ended()
			if n, _ := w.pushesOf("first", id); n != 0 {
				t.Fatal("it began a message after it was told to stop")
			}
			second := w.serve("second", stopOpts{})
			w.goesOn(second, time.Now(), id, first)
			w.finished(id, 2)
		})
	}
}

// An update in the middle of a push message to a whole audience.
func TestStopDemo(t *testing.T) {
	t.Parallel()
	w := newStopWorld(t)
	const phones = 24
	for i := range phones {
		w.device(fmt.Sprintf("phone-%d", i+1), "jazz-night", "")
	}
	n := 8
	w.setAnswer(func(push) <-chan struct{} {
		if n--; n >= 0 {
			return nil
		}
		return w.end
	})
	old := w.serve("the old server", stopOpts{})
	t.Logf("%d phones follow the topic jazz-night, and one server sends the push messages.", phones)
	id := w.send(messaging.Message{Topic: "jazz-night", Notification: &messaging.Notification{Title: "Jazz night", Body: "Doors open at 8 pm"}})
	w.wait("a third of the phones have the message", func() bool { return len(w.receipts(id)) == 8 })
	t.Log("\"Jazz night: Doors open at 8 pm\" has reached 8 of them when an update tells that server to stop.")
	had := w.receipts(id)
	w.setAnswer(nil)
	old.tell()
	old.ended()
	t.Log("The old server hands back the rest and ends.")
	next := w.serve("the new server", stopOpts{})
	there := time.Now()
	w.goesOn(next, there, id, old)
	w.finished(id, phones)
	for _, p := range w.sent() {
		if p.server == next.name && had[p.device] {
			t.Fatalf("%s got it twice", p.device)
		}
	}
	t.Log("The new server goes on with it within a few seconds, and before this it took five minutes.")
	t.Logf("All %d phones have the message, and none of the first 8 got it again.", phones)
}
