package flyerbase_test

import (
	"bufio"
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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/docs/schemas"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// These tests stand on those of the push messages (push_message_test.go), whose tokens and words
// they use.

// statusCall is one message to one phone, which waits for what a test says becomes of it.
type statusCall struct {
	message, token string
	answer         chan error
}

// statusPhones stands in for a push service. Each message to a phone waits there until a test
// answers it, or its worker stops.
type statusPhones chan *statusCall

func (p statusPhones) Send(ctx context.Context, d messaging.Delivery) error {
	c := &statusCall{message: d.MessageID, token: d.Token.Token, answer: make(chan error, 1)}
	select {
	case p <- c:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-c.answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// statusTaken is a push service that takes everything at once, and says what it took.
type statusTaken func(d messaging.Delivery)

func (p statusTaken) Send(_ context.Context, d messaging.Delivery) error {
	p(d)
	return nil
}

// statusWorkerEnv is the variable with which this test's own program is a worker that has a
// machine of its own: what it says is where NATS is, the project, and where the phones are.
const statusWorkerEnv = "FLYERBASE_TEST_MESSAGE_STATUS_WORKER"

func init() {
	at, ok := os.LookupEnv(statusWorkerEnv)
	if !ok {
		return
	}
	a := strings.Split(at, "\n")
	nc, err := nats.Connect(a[0])
	if err != nil {
		panic(err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		panic(err)
	}
	w := &messaging.Worker{Env: messaging.Env{JS: js, Project: a[1], Env: "dev", Source: "//test/worker"},
		Providers: map[string]messaging.Provider{messaging.FCM: statusFarPhones(a[2])}, Concurrency: 1, Backoff: time.Millisecond}
	panic(w.Run(context.Background()))
}

// statusFarPhones are the phones of a worker that is a program of its own.
type statusFarPhones string

func (p statusFarPhones) Send(ctx context.Context, d messaging.Delivery) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, string(p), strings.NewReader(d.MessageID+" "+d.Token.Token))
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	switch {
	case err != nil:
		return err
	case res.StatusCode == http.StatusBadRequest:
		return messaging.Permanent{Err: errors.New(string(b))}
	case res.StatusCode != http.StatusOK:
		return errors.New(res.Status)
	}
	return nil
}

// statusLine is a line to NATS on which a test can hold back what a client says.
type statusLine struct {
	addr string
	mu   sync.Mutex
	left int
	hold func()
}

// before calls do before the n-th thing that is said from now on is passed on.
func (l *statusLine) before(n int, do func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.left, l.hold = n, do
}

func (l *statusLine) says() {
	l.mu.Lock()
	do := l.hold
	if l.left--; l.left != 0 {
		do = nil
	}
	l.mu.Unlock()
	if do != nil {
		do()
	}
}

func newStatusLine(t *testing.T, to string) *statusLine {
	t.Helper()
	in, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	l := &statusLine{addr: in.Addr().String()}
	go func() {
		for {
			from, err := in.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", strings.TrimPrefix(to, "nats://"))
			if err != nil {
				_ = from.Close()
				continue
			}
			go func() { _, _ = io.Copy(from, server); _ = from.Close() }()
			go func() { l.pass(from, server); _ = server.Close() }()
		}
	}()
	return l
}

// pass passes on what a client says, in NATS's own protocol: lines, and after a PUB or an HPUB as
// many bytes as its last word says.
func (l *statusLine) pass(from io.Reader, to io.Writer) {
	r := bufio.NewReader(from)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		if words := strings.Fields(string(line)); len(words) > 2 && (words[0] == "PUB" || words[0] == "HPUB") {
			n, err := strconv.Atoi(words[len(words)-1])
			if err != nil {
				return
			}
			body := make([]byte, n+2)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			l.says()
			line = append(line, body...)
		}
		if _, err := to.Write(line); err != nil {
			return
		}
	}
}

// statusWorld is the Messaging API on two machines that share nothing but NATS. The first one has
// a line to it on which a test can hold back what it says. Workers come and go.
type statusWorld struct {
	*testing.T
	js   jetstream.JetStream
	nats string
	env  messaging.Env
	line *statusLine
	apis [2]string
}

var statusOrigin = event.Origin{Source: "//test", AuthType: event.AuthWorkload, AuthID: "tester"}

func newStatusWorld(t *testing.T) *statusWorld {
	t.Helper()
	nc, js := testenv.NATS(t)
	project := pushMessageWord("p")
	w := &statusWorld{T: t, js: js, nats: nc.ConnectedUrl(), env: messaging.Env{JS: js, Project: strings.ReplaceAll(project, "-", ""), Env: "dev", Source: "//test/messaging"}}
	if err := w.env.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, w.env.MessagesStream(), nil) })
	w.line = newStatusLine(t, w.nats)
	for i, url := range []string{"nats://" + w.line.addr, w.nats} {
		w.apis[i] = w.api(w.on(url))
	}
	return w
}

// api starts one, and returns its address.
func (w *statusWorld) api(env messaging.Env) string {
	w.Helper()
	rs, err := rules.LoadDir("../../../internal/messaging/testdata/ruleset")
	if err != nil {
		w.Fatal(err)
	}
	mux := http.NewServeMux()
	(&messaging.API{Env: env, Rules: rules.New(rs), Source: "//test/messaging", Verifier: pushMessageTokens{}}).Register(mux)
	srv := httptest.NewServer(mux)
	w.Cleanup(srv.Close)
	return srv.URL
}

// on is the env by a connection of its own.
func (w *statusWorld) on(url string) messaging.Env {
	w.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		w.Fatal(err)
	}
	w.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		w.Fatal(err)
	}
	env := w.env
	env.JS = js
	return env
}

// worker starts one that sends to one phone at a time. stop tells it to stop, and waits until it has.
func (w *statusWorld) worker(phones messaging.Provider, change ...func(*messaging.Worker)) (stop func()) {
	w.Helper()
	it := &messaging.Worker{Env: w.on(w.nats), Providers: map[string]messaging.Provider{messaging.FCM: phones}, Concurrency: 1, Backoff: time.Millisecond}
	for _, c := range change {
		c(it)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = it.Run(ctx)
	}()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			w.Error("told to stop, a worker goes on")
		}
	}
	w.Cleanup(stop)
	return stop
}

// program starts a worker as a program of its own. kill ends it as a machine that goes off does.
func (w *statusWorld) program(phones statusPhones) (kill func()) {
	w.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		message, token, _ := strings.Cut(string(b), " ")
		err := phones.Send(r.Context(), messaging.Delivery{MessageID: message, Token: messaging.Registration{Token: token}})
		if errors.As(err, new(messaging.Permanent)) {
			rw.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(rw, err.Error())
		} else if err != nil {
			rw.WriteHeader(http.StatusBadGateway)
		}
	}))
	self, err := os.Executable()
	if err != nil {
		w.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), statusWorkerEnv+"="+strings.Join([]string{w.nats, w.env.Project, srv.URL}, "\n"), "GORACE=atexit_sleep_ms=0")
	if err := cmd.Start(); err != nil {
		w.Fatal(err)
	}
	kill = sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); srv.CloseClientConnections(); srv.Close() })
	w.Cleanup(kill)
	return kill
}

// later has the time pass after which NATS gives what a worker left lying to another one: for a
// moment, that time is a second. It returns how many messages no worker is through with.
func (w *statusWorld) later() (left uint64) {
	w.Helper()
	s, err := w.js.Stream(w.Context(), w.env.MessagesStream())
	if err != nil {
		w.Fatal(err)
	}
	var was []jetstream.ConsumerConfig
	all := s.ListConsumers(w.Context())
	for c := range all.Info() {
		if c.Config.AckPolicy != jetstream.AckNonePolicy {
			was = append(was, c.Config)
			left += c.NumPending + uint64(c.NumAckPending) //nolint:gosec // it counts messages
		}
	}
	if err := all.Err(); err != nil {
		w.Fatal(err)
	}
	for _, soon := range []bool{true, false} {
		for _, c := range was {
			if soon {
				c.AckWait, c.BackOff = time.Second, nil
			}
			if _, err := w.js.UpdateConsumer(w.Context(), w.env.MessagesStream(), c); err != nil {
				w.Fatal(err)
			}
		}
		if soon {
			time.Sleep(200 * time.Millisecond) // NATS looks a tenth of a second after such a change
		}
	}
	return left
}

// through waits until the workers are through with every message, which has to be so once a later
// one than those that matter is finished.
func (w *statusWorld) through() {
	w.Helper()
	for end := time.Now().Add(15 * time.Second); w.later() > 0; {
		if time.Now().After(end) {
			w.Fatal("no worker gets through with the message")
		}
	}
}

// phone registers one for uid that follows topic, if there is one.
func (w *statusWorld) phone(uid, topic string) (id, token string) {
	w.Helper()
	token = pushMessageWord("phone")
	reg, err := w.env.Register(w.Context(), messaging.FCM, token, uid, statusOrigin)
	if err == nil && topic != "" {
		err = w.env.Subscribe(w.Context(), topic, reg.ID, statusOrigin)
	}
	if err != nil {
		w.Fatal(err)
	}
	return reg.ID, token
}

// at is a program that uses one of the two APIs, and may do everything there.
func (w *statusWorld) at(api int) *flyerbase.Client {
	return w.as(api, caller.Claims{Sub: "notifier", Kind: "workload"})
}

func (w *statusWorld) as(api int, c caller.Claims) *flyerbase.Client {
	w.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		w.Fatal(err)
	}
	return flyerbase.New(w.apis[api], flyerbase.StaticToken(base64.RawURLEncoding.EncodeToString(b)))
}

func (w *statusWorld) send(m flyerbase.Message) string {
	w.Helper()
	m.Title = "Jazz night"
	id, err := w.at(1).SendMessage(w.Context(), m)
	if err != nil {
		w.Fatal(err)
	}
	return id
}

// wait is WaitForMessage for a program that has fifteen seconds.
func (w *statusWorld) wait(id string) (flyerbase.MessageStatus, error) {
	ctx, cancel := context.WithTimeout(w.Context(), 15*time.Second)
	defer cancel()
	return w.at(1).WaitForMessage(ctx, id)
}

// far is how far a message is: what a program gets, with the receipts by their devices.
type far struct {
	known, finished bool
	devices         int
	receipts        map[string]string // "" for a device that got it, and else why it didn't
	twice           []string          // devices with more than one receipt
}

func (w *statusWorld) far(api int, id string) far {
	w.Helper()
	s, err := w.at(api).MessageStatus(w.Context(), id)
	if err != nil {
		w.Fatalf("how far %s is: %v", id, err)
	}
	return farOf(s)
}

func farOf(s flyerbase.MessageStatus) far {
	f := far{known: s.Known, finished: s.Finished, devices: s.Devices, receipts: map[string]string{}}
	for _, r := range s.Receipts {
		if _, ok := f.receipts[r.Device]; ok {
			f.twice = append(f.twice, r.Device)
		}
		if r.Delivered != (r.Error == "") {
			f.twice = append(f.twice, fmt.Sprintf("%+v", r))
		}
		f.receipts[r.Device] = r.Error
	}
	return f
}

// is checks how far a message is, at both APIs, and what they answer to a program that isn't in Go.
func (w *statusWorld) is(id string, want far) {
	w.Helper()
	if want.receipts == nil {
		want.receipts = map[string]string{}
	}
	for api, url := range w.apis {
		if got := w.far(api, id); !reflect.DeepEqual(got, want) {
			w.Fatalf("message %s is %+v at API %d, want %+v", id, got, api, want)
		}
		req, err := http.NewRequestWithContext(w.Context(), http.MethodGet, url+"/v1/messaging/messages/"+id+"/receipts", nil)
		if err != nil {
			w.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+base64.RawURLEncoding.EncodeToString([]byte(`{"sub": "notifier", "kind": "workload"}`)))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			w.Fatal(err)
		}
		var got map[string]any
		err = json.NewDecoder(res.Body).Decode(&got)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK {
			w.Fatalf("the receipts of %s: %s %v", id, res.Status, err)
		}
		receipts, ok := got["receipts"].([]any)
		if n := len(want.receipts) + len(want.twice); !ok || len(receipts) != n {
			w.Errorf("API %d answers %v, want a list of %d receipts", api, got, n)
		}
		delete(got, "receipts")
		answer := map[string]any{}
		if want.known {
			answer["finished"] = want.finished
		}
		if want.finished {
			answer["devices"] = float64(want.devices)
		}
		if !reflect.DeepEqual(got, answer) {
			w.Errorf("beside the receipts API %d answers %v, want %v", api, got, answer)
		}
	}
}

// becomes waits until a message has as many receipts and is finished or not, and then checks it.
// Meanwhile it is never called finished too early.
func (w *statusWorld) becomes(id string, want far, meanwhile ...func() uint64) {
	w.Helper()
	for i, end := 0, time.Now().Add(15*time.Second); ; i++ {
		got := w.far(i%2, id)
		if got.finished == want.finished && len(got.receipts) == len(want.receipts) {
			break
		}
		if got.finished && (!want.finished || len(got.receipts) != got.devices) || time.Now().After(end) {
			w.Fatalf("message %s is %+v, want %+v", id, got, want)
		}
		for _, do := range meanwhile {
			do()
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.is(id, want)
}

// told is what the last event about a message's progress says, if there is one.
func (w *statusWorld) told(id string) (seq uint64, finished bool, devices any) {
	w.Helper()
	s, err := w.js.Stream(w.Context(), w.env.MessagesStream())
	if err != nil {
		w.Fatal(err)
	}
	m, err := s.GetLastMsgForSubject(w.Context(), "fb."+w.env.Project+".dev.messages.progress."+id)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, false, nil
	}
	if err != nil {
		w.Fatal(err)
	}
	var e struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(m.Data, &e); err != nil || e.Type != statusProgressed || e.Data["messageId"] != id {
		w.Fatalf("the progress of %s: %s %v", id, m.Data, err)
	}
	return m.Sequence, e.Data["finished"] == true, e.Data["devices"]
}

// untilTold waits until the event is there that a message is finished, for as long as it may take.
func (w *statusWorld) untilTold(id string, atMost time.Duration) bool {
	for end := time.Now().Add(atMost); ; time.Sleep(5 * time.Millisecond) {
		if _, finished, _ := w.told(id); finished {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

func (w *statusWorld) next(phones statusPhones) *statusCall {
	w.Helper()
	select {
	case c := <-phones:
		return c
	case <-time.After(15 * time.Second):
		w.Fatal("no message to a phone within 15 seconds")
		return nil
	}
}

func TestMessageStatusFollowsTheDelivery(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	names := map[string]string{} // the devices by their tokens
	for range 3 {
		id, token := w.phone("", "jazz")
		names[token] = id
	}
	ana, _ := w.phone("ana", "")
	first := w.send(flyerbase.Message{User: "ana"})
	id := w.send(flyerbase.Message{Topic: "jazz"})
	last := w.send(flyerbase.Message{Device: ana})
	for _, id := range []string{first, id, last} {
		w.is(id, far{known: true}) // nobody has begun with it
	}
	phones := make(statusPhones, 10)
	w.worker(phones)
	w.next(phones).answer <- nil
	w.becomes(first, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}})
	receipts := map[string]string{}
	for i, err := range []error{messaging.Permanent{Err: errors.New("400 too large")}, nil, messaging.ErrUnregistered} {
		c := w.next(phones)
		for range 3 {
			w.is(id, far{known: true, receipts: receipts})
			time.Sleep(10 * time.Millisecond)
		}
		c.answer <- err
		receipts[names[c.token]] = ""
		if err != nil {
			receipts[names[c.token]] = err.Error()
		}
		if i < 2 {
			w.becomes(id, far{known: true, receipts: receipts})
		}
	}
	finished := far{known: true, finished: true, devices: 3, receipts: receipts}
	w.becomes(id, finished)
	w.is(first, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}})
	c := w.next(phones)
	w.is(last, far{known: true})

	// Who follows the topic later, or no longer, changes nothing about it.
	w.phone("", "jazz")
	w.is(id, finished)
	for _, device := range names {
		if err := w.env.Unregister(t.Context(), device, statusOrigin); err != nil && !errors.Is(err, messaging.ErrNotFound) {
			t.Fatal(err)
		}
	}
	w.is(id, finished)
	c.answer <- nil
	w.becomes(last, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}})
}

// A try that may work the next time isn't a receipt yet. The last one is, whatever comes of it.
func TestMessageStatusWhileItTriesAgain(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	ana, _ := w.phone("ana", "blues")
	phones := make(statusPhones, 10)
	w.worker(phones)
	for _, m := range []flyerbase.Message{{User: "ana"}, {Device: ana}, {Topic: "blues"}} {
		for _, last := range []error{nil, errors.New("503 not now")} {
			id := w.send(m)
			for range 2 {
				w.next(phones).answer <- errors.New("503 not now")
			}
			c := w.next(phones)
			w.is(id, far{known: true})
			c.answer <- last
			receipts := map[string]string{ana: ""}
			if last != nil {
				receipts[ana] = last.Error()
			}
			w.becomes(id, far{known: true, finished: true, devices: 1, receipts: receipts})
		}
	}
}

// What a worker before it was through with stays as it is, whatever its receipt says: the next
// one sends to the others alone, and counts devices, not receipts.
func TestMessageStatusGoesOnWithTheRest(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	ana, _ := w.phone("ana", "")
	var jazz []string
	for range 6 {
		id, _ := w.phone("", "jazz")
		jazz = append(jazz, id)
	}
	half, whole, one := w.send(flyerbase.Message{Topic: "jazz"}), w.send(flyerbase.Message{User: "ana"}), w.send(flyerbase.Message{Device: ana})
	for _, r := range []struct {
		message, device string
		attempts        int
		failure         string
	}{
		{half, jazz[0], 3, "503"}, {half, jazz[1], 1, "400 too large"}, {half, jazz[2], 1, ""}, {half, jazz[3], 3, "503"},
		{half, jazz[0], 2, ""}, // two workers were at this one
		{whole, ana, 1, ""}, {whole, ana, 1, ""},
		{one, ana, 3, "503"},
	} {
		typ := event.MessageDelivered
		if r.failure != "" {
			typ = event.MessageFailed
		}
		w.put(typ, "messages.receipt."+r.message, messaging.Receipt{MessageID: r.message, TokenID: r.device, Provider: messaging.FCM, Attempts: r.attempts, Error: r.failure})
	}
	if err := w.env.Unregister(t.Context(), jazz[2], statusOrigin); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	w.worker(statusTaken(func(d messaging.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, d.MessageID+" to "+d.Token.ID)
	}))
	w.becomes(half, far{known: true, finished: true, devices: 6, twice: jazz[:1],
		receipts: map[string]string{jazz[0]: "", jazz[1]: "400 too large", jazz[2]: "", jazz[3]: "503", jazz[4]: "", jazz[5]: ""}})
	w.becomes(whole, far{known: true, finished: true, devices: 1, twice: []string{ana}, receipts: map[string]string{ana: ""}})
	w.becomes(one, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: "503"}})
	mu.Lock()
	defer mu.Unlock()
	want := []string{half + " to " + jazz[4], half + " to " + jazz[5]}
	slices.Sort(got)
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("it sends %v, want %v", got, want)
	}
}

// A message to nobody is finished as soon as a worker has looked, and not before.
func TestMessageStatusOfNobody(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	gone, _ := w.phone("ben", "")
	ids := []string{w.send(flyerbase.Message{User: "ana"}), w.send(flyerbase.Message{Topic: "nobody-follows"}), w.send(flyerbase.Message{Device: gone}), w.send(flyerbase.Message{User: "ben"})}
	if err := w.env.Unregister(t.Context(), gone, statusOrigin); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		w.is(id, far{known: true})
	}
	w.worker(statusTaken(func(d messaging.Delivery) { t.Errorf("a message to %s", d.Token.Token) }))
	for _, id := range ids {
		w.becomes(id, far{known: true, finished: true})
	}
}

// A device that is unregistered before its turn has no receipt, and doesn't count.
func TestMessageStatusWithoutTheUnregistered(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	left := map[string]string{}
	for range 5 {
		id, token := w.phone("", "jazz")
		left[token] = id
	}
	id := w.send(flyerbase.Message{Topic: "jazz"})
	phones := make(statusPhones, 10)
	w.worker(phones)
	receipts := map[string]string{}
	c := w.next(phones)
	receipts[left[c.token]] = ""
	delete(left, c.token)
	for _, token := range slices.Collect(maps.Keys(left))[:2] {
		if err := w.env.Unregister(t.Context(), left[token], statusOrigin); err != nil {
			t.Fatal(err)
		}
		delete(left, token)
	}
	c.answer <- nil
	for range 2 {
		c := w.next(phones)
		w.is(id, far{known: true, receipts: receipts})
		receipts[left[c.token]] = ""
		c.answer <- nil
		if len(receipts) == 2 {
			w.becomes(id, far{known: true, receipts: receipts})
		}
	}
	w.becomes(id, far{known: true, finished: true, devices: 3, receipts: receipts})
}

// Whatever a worker gets done between two of the API's steps, an answer that says finished has
// every receipt.
func TestMessageStatusIsNeverEarly(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	a, _ := w.phone("ana", "")
	b, _ := w.phone("ana", "")
	phones := make(statusPhones, 10)
	w.worker(phones)
	for n := 1; n < 40; n++ {
		id := w.send(flyerbase.Message{User: "ana"})
		w.next(phones).answer <- nil
		c := w.next(phones)
		var between atomic.Bool
		w.line.before(n, func() {
			between.Store(true)
			c.answer <- nil
			w.untilTold(id, 10*time.Second)
		})
		got := w.far(0, id)
		if got.finished && (len(got.receipts) != 2 || got.devices != 2) || !got.known {
			t.Fatalf("finished before step %d of the API, it says %+v", n, got)
		}
		w.line.before(0, nil)
		if !between.Load() {
			c.answer <- nil
		}
		w.becomes(id, far{known: true, finished: true, devices: 2, receipts: map[string]string{a: "", b: ""}})
		if !between.Load() {
			if n == 1 {
				t.Fatal("the API answers without asking NATS")
			}
			return
		}
	}
}

// However quick a worker is, a message is known from the moment it has an id, and what is finished
// stays so.
func TestMessageStatusOfWhatIsJustSent(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	ana, _ := w.phone("ana", "")
	taken := make(chan string, 10)
	w.worker(statusTaken(func(d messaging.Delivery) { taken <- d.MessageID }))
	for n := 1; n < 40; n++ {
		var between atomic.Bool
		w.line.before(n, func() {
			between.Store(true)
			select {
			case id := <-taken:
				w.untilTold(id, 5*time.Second)
			case <-time.After(250 * time.Millisecond):
			}
		})
		id, err := w.at(0).SendMessage(t.Context(), flyerbase.Message{User: "ana", Title: "Jazz night"})
		if err != nil {
			t.Fatal(err)
		}
		w.line.before(0, nil)
		if got := w.far(1, id); !got.known {
			t.Fatalf("sent just now, with a worker between its steps %d and %d, it is %+v", n-1, n, got)
		}
		want := far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}}
		w.becomes(id, want)
		time.Sleep(30 * time.Millisecond)
		w.is(id, want)
		for len(taken) > 0 {
			<-taken
		}
		if !between.Load() {
			if n == 1 {
				t.Fatal("the API sends without telling NATS")
			}
			return
		}
	}
}

func TestMessageStatusOfManyDevices(t *testing.T) {
	t.Parallel()
	const many = 150
	w := newStatusWorld(t)
	want := far{known: true, finished: true, devices: many, receipts: map[string]string{}}
	for range many {
		id, _ := w.phone("", "jazz")
		want.receipts[id] = ""
	}
	id := w.send(flyerbase.Message{Topic: "jazz"})
	var wg sync.WaitGroup
	for api := range w.apis {
		wg.Go(func() {
			for was, end := (far{}), time.Now().Add(15*time.Second); !was.finished && time.Now().Before(end); {
				got := w.far(api, id)
				if !got.known || got.finished && !reflect.DeepEqual(got, want) || len(got.receipts) < len(was.receipts) {
					t.Errorf("after %d receipts it is %+v", len(was.receipts), got)
					return
				}
				was = got
			}
		})
	}
	w.worker(statusTaken(func(messaging.Delivery) {}), func(w *messaging.Worker) { w.Concurrency = 0 }) // as many as it likes
	wg.Wait()
	w.becomes(id, want)
}

// If a worker stops in the middle, the next one goes on where it was: with the devices that have
// no receipt yet.
func TestMessageStatusAfterAWorkerStops(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(w *statusWorld, phones statusPhones) func(){
		"told to": func(w *statusWorld, phones statusPhones) func() { return w.worker(phones) },
		"killed":  func(w *statusWorld, phones statusPhones) func() { return w.program(phones) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newStatusWorld(t)
			names := map[string]string{}
			for range 4 {
				id, token := w.phone("", "jazz")
				names[token] = id
			}
			ana, _ := w.phone("ana", "")
			first := w.send(flyerbase.Message{User: "ana"})
			id := w.send(flyerbase.Message{Topic: "jazz"})
			receipts := map[string]string{}
			phones := make(statusPhones, 10)
			for i := range 2 { // the second one stops just the same
				stop := start(w, phones)
				if i == 0 {
					w.next(phones).answer <- nil
					w.becomes(first, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}})
				}
				c := w.untilNext(phones)
				if _, ok := receipts[names[c.token]]; ok {
					t.Fatalf("a device with a receipt gets the message again")
				}
				receipts[names[c.token]] = ""
				var answer error
				if i == 0 { // with a device that can't be reached it is through as well
					answer = messaging.Permanent{Err: errors.New("400 too large")}
					receipts[names[c.token]] = answer.Error()
				}
				c.answer <- answer
				w.becomes(id, far{known: true, receipts: receipts})
				w.next(phones) // the worker is at the next one, which gets no answer
				stop()
				w.is(id, far{known: true, receipts: receipts})
				// Its receipt counts, also if the device is gone by the end.
				if err := w.env.Unregister(t.Context(), names[c.token], statusOrigin); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			got := []string{}
			w.worker(statusTaken(func(d messaging.Delivery) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, d.Token.ID)
			}))
			all := maps.Clone(receipts)
			for _, device := range names {
				if _, ok := all[device]; !ok {
					all[device] = ""
				}
			}
			w.becomes(id, far{known: true, finished: true, devices: 4, receipts: all}, w.later)
			mu.Lock()
			defer mu.Unlock()
			slices.Sort(got)
			for device := range receipts {
				delete(all, device)
			}
			if want := slices.Sorted(maps.Keys(all)); !slices.Equal(got, want) {
				t.Errorf("the last worker sends to %v, want %v", got, want)
			}
		})
	}
}

// A worker that is told to stop may be at several devices: at some that wait for their push
// service, and at one that it would try again in an hour. It waits for none of them, and says
// nothing about them.
func TestMessageStatusAfterAWorkerStopsAtMany(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	names, all := map[string]string{}, map[string]string{}
	for range 6 {
		id, token := w.phone("", "jazz")
		names[token], all[id] = id, ""
	}
	id := w.send(flyerbase.Message{Topic: "jazz"})
	phones := make(statusPhones, 10)
	stop := w.worker(phones, func(it *messaging.Worker) { it.Concurrency, it.Backoff = 3, time.Hour })
	c := w.next(phones)
	c.answer <- nil
	half := far{known: true, receipts: map[string]string{names[c.token]: ""}}
	w.becomes(id, half)
	w.next(phones).answer <- errors.New("503 not now")
	w.next(phones)
	w.next(phones)
	stop()
	w.is(id, half)
	var mu sync.Mutex
	times := map[string]int{names[c.token]: 1}
	w.worker(statusTaken(func(d messaging.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		times[d.Token.ID]++
	}), func(it *messaging.Worker) { it.Concurrency = 3 })
	w.becomes(id, far{known: true, finished: true, devices: 6, receipts: all}, w.later)
	mu.Lock()
	defer mu.Unlock()
	for device := range all {
		if times[device] != 1 {
			t.Errorf("one device got it %d times", times[device])
		}
	}
}

// untilNext is next for a message that a worker before left lying.
func (w *statusWorld) untilNext(phones statusPhones) *statusCall {
	w.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); w.later() {
		select {
		case c := <-phones:
			return c
		case <-time.After(300 * time.Millisecond):
		}
	}
	w.Fatal("no worker goes on with the message")
	return nil
}

// statusLost is a NATS that loses the first message on a subject, or its own answer to it, or all
// that somebody says on it.
type statusLost struct {
	jetstream.JetStream
	on     string
	all    bool
	answer func() // called when the message is stored and the answer gets lost, if it is that
	done   atomic.Bool
	lost   chan struct{}
	tell   func()
}

// loses has somebody's NATS lose one or all, and returns what waits until it has and a worker had
// a moment to give the message back.
func (w *statusWorld) loses(on string, all bool, answer func()) (it func(*messaging.Env), until func()) {
	l := &statusLost{on: on, all: all, answer: answer, lost: make(chan struct{})}
	l.tell = sync.OnceFunc(func() { close(l.lost) })
	return func(env *messaging.Env) {
			l.JetStream = env.JS
			env.JS = l
		}, func() {
			w.Helper()
			select {
			case <-l.lost:
				time.Sleep(200 * time.Millisecond)
			case <-time.After(15 * time.Second):
				w.Fatalf("no worker publishes anything on %s", on)
			}
		}
}

var errStatusLost = errors.New("nats: timeout")

func (l *statusLost) loses(subject string) bool {
	return strings.Contains(subject, l.on) && (l.done.CompareAndSwap(false, true) || l.all)
}

func (l *statusLost) PublishMsg(ctx context.Context, m *nats.Msg, o ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	if !l.loses(m.Subject) {
		return l.JetStream.PublishMsg(ctx, m, o...)
	}
	defer l.tell()
	if l.answer != nil {
		if ack, err := l.JetStream.PublishMsg(ctx, m, o...); err != nil {
			return ack, err
		}
		l.answer()
	}
	return nil, errStatusLost
}

func (l *statusLost) Publish(ctx context.Context, subject string, b []byte, o ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return l.PublishMsg(ctx, &nats.Msg{Subject: subject, Data: b}, o...)
}

func (l *statusLost) PublishMsgAsync(m *nats.Msg, o ...jetstream.PublishOpt) (jetstream.PubAckFuture, error) {
	ack, err := l.PublishMsg(context.Background(), m, o...)
	f := statusFuture{msg: m, ok: make(chan *jetstream.PubAck, 1), err: make(chan error, 1)}
	if err != nil {
		f.err <- err
	} else {
		f.ok <- ack
	}
	return f, nil
}

func (l *statusLost) PublishAsync(subject string, b []byte, o ...jetstream.PublishOpt) (jetstream.PubAckFuture, error) {
	return l.PublishMsgAsync(&nats.Msg{Subject: subject, Data: b}, o...)
}

type statusFuture struct {
	msg *nats.Msg
	ok  chan *jetstream.PubAck
	err chan error
}

func (f statusFuture) Ok() <-chan *jetstream.PubAck { return f.ok }
func (f statusFuture) Err() <-chan error            { return f.err }
func (f statusFuture) Msg() *nats.Msg               { return f.msg }

// A device whose receipt gets lost has none yet, so its message isn't finished. A message that is
// finished while nobody could be told is told later, by another worker if this one can't.
func TestMessageStatusWhenNATSIsAway(t *testing.T) {
	t.Parallel()
	const receipt, progress = ".messages.receipt.", ".messages.progress."
	for name, c := range map[string]struct {
		on  string
		all bool
	}{"for a receipt": {receipt, false}, "at the end": {progress, false}, "for every receipt": {receipt, true}, "at every end": {progress, true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newStatusWorld(t)
			receipts := map[string]string{}
			for range 3 {
				id, _ := w.phone("", "jazz")
				receipts[id] = ""
			}
			id := w.send(flyerbase.Message{Topic: "jazz"})
			var mu sync.Mutex
			times := map[string]int{}
			taken := statusTaken(func(d messaging.Delivery) {
				mu.Lock()
				defer mu.Unlock()
				times[d.Token.ID]++
			})
			loses, until := w.loses(c.on, c.all, nil)
			stop := w.worker(taken, func(it *messaging.Worker) { loses(&it.Env) })
			until()
			if c.all {
				sofar := far{known: true}
				if c.on == progress {
					sofar.receipts = receipts
				}
				w.becomes(id, sofar)
				stop()
				w.is(id, sofar)
				w.worker(taken)
			}
			w.becomes(id, far{known: true, finished: true, devices: 3, receipts: receipts}, w.later)
			mu.Lock()
			defer mu.Unlock()
			again := 0
			for _, n := range times {
				again += n - 1
			}
			if len(times) != 3 || c.on == receipt && !c.all && again > 1 || c.on == progress && again > 0 {
				t.Errorf("the devices got the message %v times", times)
			}
		})
	}
}

// A program that sends while NATS is away is told so, or its message is sent and known like any
// other.
func TestMessageStatusWhenTheAPILosesNATS(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	w.phone("ana", "")
	s, err := w.js.Stream(t.Context(), w.env.MessagesStream())
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range []string{".messages.progress.", ".messages.send"} {
		for _, all := range []bool{false, true} {
			env := w.on(w.nats)
			loses, _ := w.loses(on, all, nil)
			loses(&env)
			w.apis[1] = w.api(env)
			id, err := w.at(1).SendMessage(t.Context(), flyerbase.Message{User: "ana", Title: "Jazz night"})
			if err != nil {
				continue
			}
			var sent event.Event
			if m, err := s.GetLastMsgForSubject(t.Context(), w.env.SendSubject()); err == nil {
				err = json.Unmarshal(m.Data, &sent)
				if err != nil {
					t.Fatal(err)
				}
			}
			if sent.ID != id || !w.far(1, id).known {
				t.Errorf("NATS loses what is said on %s, and the program hears nothing of it: %s is known: %v", on, id, w.far(1, id).known)
			}
		}
	}
}

// statusBlind is a NATS that once doesn't say what one of its streams holds.
type statusBlind struct {
	jetstream.JetStream
	stream string
	asked  atomic.Int64 // it answers all questions but the one that makes this 0
}

func (b *statusBlind) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	if name == b.stream && b.asked.Add(-1) == 0 {
		return nil, errStatusLost
	}
	return b.JetStream.Stream(ctx, name)
}

// passed is whether the workers are through with all messages up to the one that is stored at seq.
func (w *statusWorld) passed(seq uint64) bool {
	w.Helper()
	s, err := w.js.Stream(w.Context(), w.env.MessagesStream())
	if err != nil {
		w.Fatal(err)
	}
	yes := false
	all := s.ListConsumers(w.Context())
	for c := range all.Info() {
		if c.Config.AckPolicy != jetstream.AckNonePolicy {
			if yes = c.AckFloor.Stream >= seq; !yes {
				break
			}
		}
	}
	if err := all.Err(); err != nil {
		w.Fatal(err)
	}
	return yes
}

// blind is the env with such a NATS.
func (w *statusWorld) blind() (messaging.Env, *statusBlind) {
	w.Helper()
	env := w.on(w.nats)
	b := &statusBlind{JetStream: env.JS, stream: w.env.MessagesStream()}
	env.JS = b
	return env, b
}

// Who can't find out how far a message is doesn't take it for one that nobody began with: the API
// says that something is wrong, and a worker tries again later.
func TestMessageStatusWhenNATSCantSay(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	had, _ := w.phone("", "jazz")
	other, _ := w.phone("", "jazz")
	finished := far{known: true, finished: true, devices: 2, receipts: map[string]string{had: "", other: ""}}
	var mu sync.Mutex
	got := []string{}
	env, blind := w.blind()
	w.worker(statusTaken(func(d messaging.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, d.Token.ID)
	}), func(it *messaging.Worker) { it.Env = env })
	w.becomes(w.send(flyerbase.Message{User: "nobody"}), far{known: true, finished: true}) // it is at work
	id := ""
	for _, done := range []bool{false, true} { // done is a message that another worker finished
		want := []string{other}
		if done {
			want = want[:0]
			w.phone("", "jazz") // and somebody joined since
		}
		for n, hit := int64(1), true; hit && n < 20; n++ {
			e := w.event(event.MessageSendRequested, "messages.send", messaging.Message{Topic: "jazz", Notification: &messaging.Notification{Title: "Jazz night"}})
			id = e.ID
			w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": false})
			w.put(event.MessageDelivered, "messages.receipt."+id, messaging.Receipt{MessageID: id, TokenID: had, Provider: messaging.FCM, Attempts: 1})
			if done {
				w.put(event.MessageDelivered, "messages.receipt."+id, messaging.Receipt{MessageID: id, TokenID: other, Provider: messaging.FCM, Attempts: 1})
				w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": true, "devices": 2})
			}
			blind.asked.Store(n)
			seq := w.publish("messages.send", e)
			for hit = false; !hit && !w.passed(seq); time.Sleep(5 * time.Millisecond) {
				hit = blind.asked.Load() <= 0
			}
			time.Sleep(200 * time.Millisecond) // it gives the message back
			for end := time.Now().Add(15 * time.Second); !w.passed(seq); w.later() {
				if time.Now().After(end) {
					t.Fatalf("NATS doesn't answer a worker's question %d, and nobody goes on with the message", n)
				}
			}
			w.is(id, finished)
			mu.Lock()
			if !slices.Equal(got, want) {
				t.Errorf("NATS doesn't answer a worker's question %d, and it sends to %v, want %v (finished before: %v)", n, got, want, done)
			}
			got = got[:0]
			mu.Unlock()
		}
	}
	env, blind = w.blind()
	w.apis[1] = w.api(env)
	for n, hit := int64(1), true; hit && n < 20; n++ {
		blind.asked.Store(n)
		s, err := w.at(1).MessageStatus(t.Context(), id)
		hit = blind.asked.Load() <= 0
		if err == nil && !reflect.DeepEqual(farOf(s), finished) {
			t.Errorf("NATS doesn't answer the API's question %d, and it says %+v", n, farOf(s))
		}
	}
}

// A finished message stays as it is, also if its worker doesn't hear that it is and NATS gives the
// message to a worker again: nobody else gets it then.
func TestMessageStatusStaysFinished(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	receipts := map[string]string{}
	for range 2 {
		id, _ := w.phone("", "jazz")
		receipts[id] = ""
	}
	id := w.send(flyerbase.Message{Topic: "jazz"})
	var mu sync.Mutex
	sent := 0
	loses, until := w.loses(".messages.progress.", false, func() { w.phone("", "jazz") }) // somebody joins just then
	w.worker(statusTaken(func(messaging.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		sent++
	}), func(it *messaging.Worker) { loses(&it.Env) })
	until()
	finished := far{known: true, finished: true, devices: 2, receipts: receipts}
	w.is(id, finished)
	w.through()
	w.is(id, finished)
	mu.Lock()
	defer mu.Unlock()
	if sent != 2 {
		t.Errorf("%d devices got it, want the 2 that there were", sent)
	}
}

// The same when another worker finished it, and this one never heard of it.
func TestMessageStatusOfAFinishedOneGivenAgain(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	stays, _ := w.phone("", "jazz")
	leaves, _ := w.phone("", "jazz")
	id := w.put(event.MessageSendRequested, "messages.send", messaging.Message{Topic: "jazz", Notification: &messaging.Notification{Title: "Jazz night"}})
	w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": false})
	for _, device := range []string{stays, leaves} {
		w.put(event.MessageDelivered, "messages.receipt."+id, messaging.Receipt{MessageID: id, TokenID: device, Provider: messaging.FCM, Attempts: 1})
	}
	w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": true, "devices": 2})
	w.phone("", "jazz")
	if err := w.env.Unregister(t.Context(), leaves, statusOrigin); err != nil {
		t.Fatal(err)
	}
	ana, _ := w.phone("ana", "")
	next := w.send(flyerbase.Message{User: "ana"})
	w.worker(statusTaken(func(d messaging.Delivery) {
		if d.MessageID != next {
			t.Error("a finished message is sent once more")
		}
	}))
	w.becomes(next, far{known: true, finished: true, devices: 1, receipts: map[string]string{ana: ""}})
	w.through()
	w.is(id, far{known: true, finished: true, devices: 2, receipts: map[string]string{stays: "", leaves: ""}})
}

// What was sent before any of this was kept has its receipts as ever, and nobody knows whether it
// is finished. One that still waits for a worker is delivered.
func TestMessageStatusFromBefore(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	ana, _ := w.phone("ana", "")
	send := func() string {
		return w.put(event.MessageSendRequested, "messages.send", messaging.Message{UID: "ana", Notification: &messaging.Notification{Title: "Jazz night"}})
	}
	old := send()
	w.is(old, far{})
	w.put(event.MessageDelivered, "messages.receipt."+old, messaging.Receipt{MessageID: old, TokenID: ana, Provider: messaging.FCM, UID: "ana", Attempts: 1})
	w.is(old, far{receipts: map[string]string{ana: ""}})
	status, err := w.wait(old)
	if got := farOf(status); err == nil || !reflect.DeepEqual(got, far{receipts: map[string]string{ana: ""}}) {
		t.Errorf("waiting for it says %+v and %v, want its receipt and an error", got, err)
	}

	waits := send()
	taken := make(chan string, 10)
	w.worker(statusTaken(func(d messaging.Delivery) { taken <- d.MessageID }))
	for end := time.After(15 * time.Second); ; {
		select {
		case id := <-taken:
			if id != waits {
				continue
			}
		case <-end:
			t.Fatal("a message that was sent before the update never gets to its device")
		}
		break
	}
	for end := time.Now().Add(15 * time.Second); len(w.far(1, waits).receipts) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it has no receipt")
		}
	}
	if got := w.far(0, waits); got.finished && got.devices != 1 || !got.known && got.finished || !maps.Equal(got.receipts, map[string]string{ana: ""}) {
		t.Errorf("then it is %+v", got)
	}
}

// Of an id that no message has, nothing says that it is finished.
func TestMessageStatusOfAnyID(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	w.phone("ana", "")
	id := w.send(flyerbase.Message{User: "ana"})
	w.worker(statusTaken(func(messaging.Delivery) {}))
	if s, err := w.wait(id); err != nil || !s.Finished {
		t.Fatalf("%+v %v", s, err)
	}
	last := "0"
	if strings.HasSuffix(id, last) {
		last = "1"
	}
	for _, id := range []string{event.NewID(), id[:len(id)-1] + last, "01JFG0A1B2C3D4E5F6G7H8J9K4", "x"} {
		for api := range w.apis {
			if got := w.far(api, id); got.finished || got.devices != 0 || len(got.receipts) != 0 {
				t.Errorf("of %s, which no message has, API %d says %+v", id, api, got)
			}
		}
	}
	for _, c := range []struct {
		id   string
		as   caller.Claims
		want error
	}{
		{id, caller.Claims{Sub: "ana"}, flyerbase.ErrPermissionDenied},
		{event.NewID(), caller.Claims{Sub: "ana"}, flyerbase.ErrPermissionDenied},
		{"a.>", caller.Claims{Sub: "notifier", Kind: "workload"}, nil},
		{"*", caller.Claims{Sub: "notifier", Kind: "workload"}, nil},
	} {
		s, err := w.as(1, c.as).MessageStatus(t.Context(), c.id)
		var e *flyerbase.Error
		if !errors.As(err, &e) || c.want != nil && !errors.Is(err, c.want) || c.want == nil && e.Status != http.StatusBadRequest || !reflect.DeepEqual(s, flyerbase.MessageStatus{}) {
			t.Errorf("%s asks for %s and gets %+v, %v, want %v", c.as.Sub, c.id, s, err, c.want)
		}
	}
}

const statusProgressed = "dev.flyerbase.messaging.v1.progressed"

// put publishes an event as another machine does, and returns its id.
func (w *statusWorld) put(typ, subject string, data any) string {
	w.Helper()
	e := w.event(typ, subject, data)
	w.publish(subject, e)
	return e.ID
}

func (w *statusWorld) event(typ, subject string, data any) *event.Event {
	w.Helper()
	e, err := event.New(typ, subject, statusOrigin, data)
	if err != nil {
		w.Fatal(err)
	}
	return e
}

// publish returns where the event is stored.
func (w *statusWorld) publish(subject string, e *event.Event) (seq uint64) {
	w.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		w.Fatal(err)
	}
	ack, err := w.js.Publish(w.Context(), "fb."+w.env.Project+".dev."+subject, b, jetstream.WithMsgID(e.ID))
	if err != nil {
		w.Fatal(err)
	}
	return ack.Sequence
}

// The APIs that are asked needn't have seen anything of a message: its events say how far it is.
func TestMessageStatusOfAnotherMachine(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	id := w.put(event.MessageSendRequested, "messages.send", messaging.Message{UID: "ana", Notification: &messaging.Notification{Title: "Jazz night"}})
	w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": false})
	receipts := map[string]string{}
	w.is(id, far{known: true, receipts: receipts})
	for _, device := range []string{"d1", "d2"} {
		w.put(event.MessageFailed, "messages.receipt."+id, messaging.Receipt{MessageID: id, TokenID: device, Provider: messaging.FCM, Attempts: 3, Error: "503"})
		receipts[device] = "503"
		w.is(id, far{known: true, receipts: receipts})
	}
	// Two workers at once can leave a device with two receipts. It is one device all the same.
	w.put(event.MessageFailed, "messages.receipt."+id, messaging.Receipt{MessageID: id, TokenID: "d2", Provider: messaging.FCM, Attempts: 3, Error: "503"})
	w.put(statusProgressed, "messages.progress."+id, map[string]any{"messageId": id, "finished": true, "devices": 2})
	w.is(id, far{known: true, finished: true, devices: 2, receipts: receipts, twice: []string{"d2"}})
}

// How far a message is is an event too, so that a function can wait for its end.
func TestMessageStatusIsAnEvent(t *testing.T) {
	t.Parallel()
	w := newStatusWorld(t)
	w.phone("ana", "")
	w.phone("ana", "")
	ids := map[string]float64{w.send(flyerbase.Message{User: "ana"}): 2, w.send(flyerbase.Message{User: "nobody"}): 0}
	for id := range ids {
		if seq, finished, devices := w.told(id); seq == 0 || finished || devices != nil {
			t.Errorf("sent, and nothing more: its event says %v, %v", finished, devices)
		}
	}
	w.worker(statusTaken(func(messaging.Delivery) {}))
	s, err := w.js.Stream(t.Context(), w.env.MessagesStream())
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range ids {
		if !w.untilTold(id, 15*time.Second) {
			t.Fatalf("no event says that %s is finished", id)
		}
		seq, _, devices := w.told(id)
		if devices != want {
			t.Errorf("the event says %v devices, want %v", devices, want)
		}
		last, err := s.GetLastMsgForSubject(t.Context(), w.env.ReceiptSubject(id))
		if err == nil && last.Sequence > seq || (err == nil) != (want > 0) {
			t.Errorf("the last receipt comes after the event that it is finished: %v", err)
		}
	}
}

// The event's schema is as strict as the others' are.
func TestMessageStatusSchema(t *testing.T) {
	t.Parallel()
	with := func(data any) error {
		t.Helper()
		e, err := event.New(statusProgressed, "messages.progress.m1", statusOrigin, data)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		return schemas.Validate(b)
	}
	for _, data := range []string{`{"messageId": "m1", "finished": false}`, `{"messageId": "m1", "finished": true, "devices": 0}`, `{"messageId": "m1", "finished": true, "devices": 150}`} {
		if err := with(json.RawMessage(data)); err != nil {
			t.Errorf("%s: %v", data, err)
		}
	}
	for _, data := range []string{
		`{}`, `[]`, `"m1"`, `{"finished": false}`, `{"messageId": "m1"}`, `{"messageId": "m1", "devices": 2}`,
		`{"messageId": 1, "finished": false}`, `{"messageId": "m1", "finished": "true", "devices": 2}`, `{"messageId": "m1", "finished": 1, "devices": 2}`,
		`{"messageId": "m1", "finished": true, "devices": "2"}`, `{"messageId": "m1", "finished": true, "devices": 1.5}`, `{"messageId": "m1", "finished": true, "devices": -1}`,
		`{"messageId": "m1", "finished": true, "devices": 2, "receipts": 2}`,
	} {
		if err := with(json.RawMessage(data)); err == nil {
			t.Errorf("the schema takes %s", data)
		}
	}
	if err := schemas.CheckSubject(statusProgressed, "fb.p.dev.messages.progress.m1"); err != nil {
		t.Error(err)
	}
	if err := schemas.CheckSubject(statusProgressed, "fb.p.dev.messages.receipt.m1"); err == nil {
		t.Error("the event may go where the receipts go")
	}
}

// statusAnswers is an API that answers each question for a message's receipts as a test says.
type statusAnswers struct {
	*testing.T
	url string
	mu  sync.Mutex
	at  []time.Time
}

func newStatusAnswers(t *testing.T, answer func(n int, rw http.ResponseWriter, r *http.Request)) *statusAnswers {
	t.Helper()
	a := &statusAnswers{T: t}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/messaging/messages/m1/receipts" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		a.mu.Lock()
		a.at = append(a.at, time.Now())
		n := len(a.at)
		a.mu.Unlock()
		answer(n, rw, r)
	}))
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

func (a *statusAnswers) client() *flyerbase.Client {
	return flyerbase.New(a.url, flyerbase.StaticToken("token"))
}

func (a *statusAnswers) asked() []time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.at)
}

// saw checks that a program that gave up has what the API said last. That is its last answer but
// one if the last one came too late. The API answers only the first most questions.
func (a *statusAnswers) saw(s flyerbase.MessageStatus, most int) {
	a.Helper()
	asked, want := len(a.asked()), farOf(flyerbase.MessageStatus{})
	if n := len(s.Receipts); n > 0 {
		want.known = true
		for i := range n {
			want.receipts[fmt.Sprintf("d%d", i)] = ""
		}
	}
	if n := len(s.Receipts); n != asked-1 && (n != asked || n > most) || !reflect.DeepEqual(farOf(s), want) {
		a.Errorf("it gives up with %+v, after %d questions of which the first %d got an answer", farOf(s), asked, most)
	}
}

// statusSoFar says that a message has n receipts and that there are more to come.
func statusSoFar(n int) string {
	list := make([]string, n)
	for i := range list {
		list[i] = fmt.Sprintf(`{"messageId": "m1", "tokenId": "d%d", "attempts": 1}`, i)
	}
	return `{"receipts": [` + strings.Join(list, ", ") + `], "finished": false}`
}

const (
	statusHalf = `{"receipts": [{"messageId": "m1", "tokenId": "d1", "attempts": 1}], "finished": false}`
	statusDone = `{"receipts": [{"messageId": "m1", "tokenId": "d1", "attempts": 1}, {"messageId": "m1", "tokenId": "d2", "attempts": 3, "error": "503"}], "finished": true, "devices": 2}`
	statusOld  = `{"receipts": [{"messageId": "m1", "tokenId": "d1", "attempts": 1}]}`
)

var (
	farHalf = far{known: true, receipts: map[string]string{"d1": ""}}
	farDone = far{known: true, finished: true, devices: 2, receipts: map[string]string{"d1": "", "d2": "503"}}
	farOld  = far{receipts: map[string]string{"d1": ""}}
)

func TestWaitForMessage(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]time.Duration{"finished already": 0, "soon": 400 * time.Millisecond, "a while": 3 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			a := newStatusAnswers(t, func(_ int, rw http.ResponseWriter, _ *http.Request) {
				if time.Since(start) < after {
					_, _ = io.WriteString(rw, statusHalf)
				} else {
					_, _ = io.WriteString(rw, statusDone)
				}
			})
			s, err := a.client().WaitForMessage(t.Context(), "m1")
			took := time.Since(start)
			if got := farOf(s); err != nil || !reflect.DeepEqual(got, farDone) {
				t.Fatalf("it says %+v and %v, want %+v", got, err, farDone)
			}
			if took < after || took > after+3500*time.Millisecond {
				t.Errorf("it returns after %v, and the message was finished after %v", took, after)
			}
			asked := a.asked()
			for i := 1; i < len(asked); i++ {
				if pause := asked[i].Sub(asked[i-1]); pause < 80*time.Millisecond || pause > 3*time.Second {
					t.Errorf("it asks again after %v", pause)
				}
			}
			if after == 0 && len(asked) != 1 {
				t.Errorf("it asks %d times about a finished message", len(asked))
			}
			if after == 3*time.Second && len(asked) > 20 {
				t.Errorf("it asks %d times in %v", len(asked), took)
			}
			time.Sleep(150 * time.Millisecond)
			if more := a.asked(); len(more) != len(asked) {
				t.Errorf("it goes on asking")
			}
		})
	}
}

// When a program gives up, it has what there was until then.
func TestWaitForMessageGivesUp(t *testing.T) {
	t.Parallel()
	for name, most := range map[string]int{"between two questions": 1000, "while the API is silent": 1} {
		for how, end := range map[string]error{"a deadline": context.DeadlineExceeded, "canceled": context.Canceled} {
			t.Run(name+", "+how, func(t *testing.T) {
				t.Parallel()
				a := newStatusAnswers(t, func(n int, rw http.ResponseWriter, r *http.Request) {
					if n <= most {
						_, _ = io.WriteString(rw, statusSoFar(n))
						return
					}
					select {
					case <-time.After(5 * time.Second):
					case <-r.Context().Done():
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
				defer cancel()
				if errors.Is(end, context.Canceled) {
					var stop func()
					ctx, stop = context.WithCancel(t.Context())
					defer stop()
					time.AfterFunc(700*time.Millisecond, stop)
				}
				start := time.Now()
				s, err := a.client().WaitForMessage(ctx, "m1")
				if !errors.Is(err, end) {
					t.Errorf("it says %v, want %v", err, end)
				}
				a.saw(s, most)
				if took := time.Since(start); took < 650*time.Millisecond || took > 4*time.Second {
					t.Errorf("it gives up after %v, not 700 ms", took)
				}
			})
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a := newStatusAnswers(t, func(_ int, rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, statusHalf) })
	if s, err := a.client().WaitForMessage(ctx, "m1"); !errors.Is(err, context.Canceled) || !reflect.DeepEqual(s, flyerbase.MessageStatus{}) {
		t.Errorf("a program that had given up before it asked gets %+v and %v", s, err)
	}
}

// It gives up at once, and not when it would have asked again. Of five programs, one has a machine
// that is quick enough to show it.
func TestWaitForMessageGivesUpAtOnce(t *testing.T) {
	t.Parallel()
	took := make(chan time.Duration, 5)
	for range cap(took) {
		ctx, cancel := context.WithCancel(t.Context())
		var canceled atomic.Int64
		a := newStatusAnswers(t, func(n int, rw http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(rw, statusSoFar(n))
			if n == 5 {
				time.AfterFunc(30*time.Millisecond, func() { canceled.Store(time.Now().UnixNano()); cancel() })
			}
		})
		go func() {
			s, err := a.client().WaitForMessage(ctx, "m1")
			took <- time.Since(time.Unix(0, canceled.Load()))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("canceled, it says %v", err)
			}
			a.saw(s, 1000)
		}()
	}
	var all []time.Duration
	for range cap(took) {
		all = append(all, <-took)
	}
	if first := slices.Min(all); first > 150*time.Millisecond {
		t.Errorf("it returns %v after the program gave up", first)
	}
}

// It doesn't wait for what it can't find out, be it at its first question or at a later one.
func TestWaitForMessageRefused(t *testing.T) {
	t.Parallel()
	nothing := far{receipts: map[string]string{}}
	for name, c := range map[string]struct {
		status int
		answer string
		is     error
		want   far
	}{
		"an older API":    {http.StatusOK, statusOld, nil, farOld},
		"no such message": {http.StatusOK, `{"receipts": []}`, nil, nothing},
		"not allowed":     {http.StatusForbidden, `{"error": "permission denied"}`, flyerbase.ErrPermissionDenied, nothing},
		"no token":        {http.StatusUnauthorized, `{"error": "who are you"}`, flyerbase.ErrUnauthenticated, nothing},
		"no such id":      {http.StatusBadRequest, `{"error": "bad id"}`, nil, nothing},
		"moved":           {http.StatusFound, `{"error": "elsewhere"}`, nil, nothing},
		"gone wrong":      {http.StatusInternalServerError, `{"error": "internal error"}`, nil, nothing},
		"not now":         {http.StatusServiceUnavailable, `{"error": "try again later"}`, nil, nothing},
	} {
		answers := func(t *testing.T, from int) *statusAnswers {
			return newStatusAnswers(t, func(n int, rw http.ResponseWriter, _ *http.Request) {
				if n < from {
					_, _ = io.WriteString(rw, statusHalf)
					return
				}
				rw.Header().Set("Location", "/v1/messaging/elsewhere")
				rw.WriteHeader(c.status)
				_, _ = io.WriteString(rw, c.answer)
			})
		}
		refused := func(err error) bool {
			var e *flyerbase.Error
			return errors.As(err, &e) && e.Status == c.status && (c.is == nil || errors.Is(err, c.is))
		}
		for from, when := range map[int]string{1: "at once", 2: "later"} {
			t.Run(name+", "+when, func(t *testing.T) {
				t.Parallel()
				a := answers(t, from)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				s, err := a.client().WaitForMessage(ctx, "m1")
				if err == nil || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || refused(err) != (c.status != http.StatusOK) {
					t.Errorf("it says %+v and %v", farOf(s), err)
				}
				if got := farOf(s); (from == 1 || c.status == http.StatusOK) && !reflect.DeepEqual(got, c.want) || got.finished {
					t.Errorf("it says %+v, want %+v", got, c.want)
				}
				if n := len(a.asked()); n != from {
					t.Errorf("it asks %d times, want %d", n, from)
				}
			})
		}
		if c.status == http.StatusOK {
			continue
		}
		a := answers(t, 1)
		if s, err := a.client().MessageStatus(t.Context(), "m1"); !refused(err) || !reflect.DeepEqual(s, flyerbase.MessageStatus{}) || len(a.asked()) != 1 {
			t.Errorf("%s: MessageStatus says %+v and %v, and asks %d times", name, s, err, len(a.asked()))
		}
	}
	a := newStatusAnswers(t, func(int, http.ResponseWriter, *http.Request) {})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for what, ask := range map[string]func() (flyerbase.MessageStatus, error){
		"MessageStatus":  func() (flyerbase.MessageStatus, error) { return a.client().MessageStatus(ctx, "") },
		"WaitForMessage": func() (flyerbase.MessageStatus, error) { return a.client().WaitForMessage(ctx, "") },
	} {
		if s, err := ask(); err == nil || errors.Is(err, context.DeadlineExceeded) || !reflect.DeepEqual(s, flyerbase.MessageStatus{}) || len(a.asked()) != 0 {
			t.Errorf("%s without an id says %+v and %v, and asks %d times", what, s, err, len(a.asked()))
		}
	}
}

// Programs that read the receipts alone go on as before, with an API that says more.
func TestMessageStatusBesideTheReceipts(t *testing.T) {
	t.Parallel()
	none := far{known: true, finished: true, receipts: map[string]string{}}
	for answer, want := range map[string]far{statusHalf: farHalf, statusDone: farDone, statusOld: farOld, `{"receipts": [], "finished": true, "devices": 0}`: none} {
		a := newStatusAnswers(t, func(_ int, rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, answer) })
		s, err := a.client().MessageStatus(t.Context(), "m1")
		if got := farOf(s); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s is %+v and %v, want %+v", answer, got, err, want)
		}
		receipts, err := a.client().MessageReceipts(t.Context(), "m1")
		if err != nil || !reflect.DeepEqual(receipts, s.Receipts) {
			t.Errorf("%s has the receipts %+v and %v, want %+v", answer, receipts, err, s.Receipts)
		}
	}
}

// An id may hold what means something in an address, and goes into the path as it does for the
// receipts.
func TestMessageStatusOfAnOddID(t *testing.T) {
	t.Parallel()
	const id = "a/b?c#d%2Fe f"
	asked := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		asked <- r.RequestURI
		_, _ = io.WriteString(rw, statusDone)
	}))
	defer srv.Close()
	c := flyerbase.New(srv.URL, flyerbase.StaticToken("token"))
	if _, err := c.MessageReceipts(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	want := <-asked
	for what, ask := range map[string]func(context.Context, string) (flyerbase.MessageStatus, error){"MessageStatus": c.MessageStatus, "WaitForMessage": c.WaitForMessage} {
		if s, err := ask(t.Context(), id); err != nil || !reflect.DeepEqual(farOf(s), farDone) {
			t.Errorf("%s says %+v and %v", what, s, err)
		} else if got := <-asked; got != want {
			t.Errorf("%s asks for %s, want %s", what, got, want)
		}
	}
}

// The pages say it to whoever reads them, and the SDK's page with Go that compiles.
func TestMessageStatusDocs(t *testing.T) {
	t.Parallel()
	page := func(name string) string {
		b, err := os.ReadFile("../../../docs/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(b), "")
	}
	about := page("messaging.md")
	if !strings.Contains(about, "messaging.v1.progressed") {
		t.Error("docs/messaging.md doesn't name the event")
	}
	if !slices.ContainsFunc(strings.Split(about, "\n\n"), func(p string) bool {
		return strings.Contains(p, "finished") && strings.Contains(p, "receipt")
	}) {
		t.Error("docs/messaging.md doesn't say in any paragraph when a message is finished: once each device has its receipt")
	}
	if !regexp.MustCompile(`(?m)^\| Messaging \|.*messaging\.v1\.progressed`).MatchString(page("events.md")) {
		t.Error("docs/events.md doesn't list the event with those of Messaging")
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
	called := map[string]bool{}
	for i, block := range strings.Split(page("sdk-go.md"), "```") {
		code, ok := strings.CutPrefix(block, "go\n")
		if !ok || i%2 == 0 || !strings.Contains(code, ".MessageStatus(") && !strings.Contains(code, ".WaitForMessage(") {
			continue
		}
		if !strings.Contains("\n"+code, "\npackage ") { // a few lines, and not a whole program
			imports := "\"context\"\n\"github.com/ns-consult/flyerbase/sdk/go/flyerbase\"\n"
			for _, name := range []string{"errors", "fmt", "log", "os", "strings", "time"} {
				if regexp.MustCompile(`\b` + name + `\.`).MatchString(code) {
					imports += strconv.Quote(name) + "\n"
				}
			}
			has := ""
			if !strings.Contains(code, ".SendMessage(") { // the id comes from another example
				has = ", id string"
			}
			code = "package p\nimport (\n" + imports + ")\nfunc f(ctx context.Context, db *flyerbase.Client" + has + ") {\n" + pushMessageImport.ReplaceAllString(code, "") + "\n}"
		}
		f, err := parser.ParseFile(fset, "example.go", code, 0)
		if err != nil {
			t.Fatalf("the example isn't Go: %v", err)
		}
		info := &types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}}
		_, _ = (&types.Config{Importer: pushMessageSDK{std, sdk}, Error: func(err error) {
			if e := (types.Error{}); !errors.As(err, &e) || !e.Soft { // an example can leave an err alone
				t.Errorf("the example doesn't compile: %v", err)
			}
		}}).Check("p", fset, []*ast.File{f}, info)
		for f, s := range info.Selections {
			if s.Obj().Pkg() == sdk {
				called[f.Sel.Name] = true
			}
		}
	}
	if !called["MessageStatus"] || !called["WaitForMessage"] {
		t.Errorf("docs/sdk-go.md has Go examples with %v, want MessageStatus and WaitForMessage", slices.Sorted(maps.Keys(called)))
	}
}

// TestMessageStatusDemo shows what a program sees.
func TestMessageStatusDemo(t *testing.T) {
	w := newStatusWorld(t)
	names := map[string]string{}
	for _, name := range []string{"Ana's phone", "Ben's phone"} {
		id, token := w.phone("", "jazz")
		names[id], names[token] = name, name
	}
	phones := make(statusPhones, 10)
	w.worker(phones)
	db := w.at(1)
	fmt.Println(`id, _ := db.SendMessage(ctx, flyerbase.Message{Topic: "jazz", Title: "Jazz night"})`)
	id := w.send(flyerbase.Message{Topic: "jazz"})
	first := w.next(phones)
	first.answer <- nil
	second := w.next(phones)
	s, err := db.MessageStatus(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("\n%s has the message, and the next one is slow.\ndb.MessageStatus(ctx, id)\n  finished: %v, with %d receipt so far\n", names[first.token], s.Finished, len(s.Receipts))
	half := s.Known && !s.Finished && len(s.Receipts) == 1
	second.answer <- messaging.Permanent{Err: errors.New("the push service doesn't take it")}
	fmt.Println("\ndb.WaitForMessage(ctx, id)")
	s, err = w.wait(id)
	fmt.Printf("  finished: %v, for %d devices\n", s.Finished, s.Devices)
	for _, r := range s.Receipts {
		if r.Delivered {
			fmt.Printf("  %s: delivered\n", names[r.Device])
		} else {
			fmt.Printf("  %s: not delivered, %s\n", names[r.Device], r.Error)
		}
	}
	nobody, nerr := w.wait(w.send(flyerbase.Message{User: "carla"}))
	fmt.Printf("\nA message to Carla, who has no device:\n  finished: %v, for %d devices\n", nobody.Finished, nobody.Devices)
	if err != nil || nerr != nil || !half || !s.Finished || s.Devices != 2 || len(s.Receipts) != 2 || !nobody.Finished || nobody.Devices != 0 {
		t.Errorf("not what happened: %+v %v, %+v %v", s, err, nobody, nerr)
	}
}
