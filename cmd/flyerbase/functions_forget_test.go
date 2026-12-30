package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// These tests put failures on the list themselves, as the dispatcher does. They go by what flyerbase
// functions prints, by what the functions get, and by what is left in NATS and on its disk. What they
// share with the tests of failed and resend is in functions_resend_test.go.

// forgetting is an environment, and a NATS server whose disk can be looked at.
type forgetting struct {
	*failures
	disk string
}

func newForgetting(t *testing.T) *forgetting {
	t.Helper()
	f := &forgetting{newFailures(t, "", 1), filepath.Dir(t.TempDir())}
	f.store(false)
	return f
}

// other is another environment on the same server.
func (f *forgetting) other(project, env string) *forgetting {
	f.Helper()
	o := &forgetting{f.in(project, env, 1), f.disk}
	o.store(false)
	return o
}

// store makes the stream of failed events, as every dispatcher so far does.
func (f *forgetting) store(denyDelete bool) {
	f.Helper()
	if _, err := f.js.CreateStream(f.Context(), jetstream.StreamConfig{Name: f.dead(), Subjects: []string{f.subject("") + ">"},
		Storage: jetstream.FileStorage, Replicas: 1, MaxAge: 14 * 24 * time.Hour, Duplicates: 2 * time.Minute, DenyDelete: denyDelete}); err != nil {
		f.Fatal(err)
	}
}

func (f *forgetting) dead() string { return subject.EnvStream(f.scope.Project, f.scope.Env, "DLQ") }

func (f *forgetting) subject(function string) string {
	return "fb." + f.scope.Project + "." + f.scope.Env + ".dlq." + function
}

// lost is a failure whose event has a word in it that is nowhere else.
type lost struct {
	failure
	seq  uint64 // of its message in the stream of failed events
	word string
	id   string // the event's
}

const (
	forgetRejected   = "rejected"
	forgetExhausted  = "retries-exhausted"
	forgetHops       = "too-many-hops"
	forgetUnreadable = "unparseable"
)

// message is a failure's as the dispatcher writes it: of the event with that place on a stream.
func (f *forgetting) message(function, reason, stream string, at uint64) (*nats.Msg, lost) {
	f.Helper()
	x := lost{word: f.secret + failuresWord()}
	ev, err := event.New(event.DocumentUpdated, "documents/orders/"+x.word, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: x.word},
		event.DocumentData{New: map[string]any{"mail": x.word + "@example.com"}})
	if err != nil {
		f.Fatal(err)
	}
	if x.id = ev.ID; reason == forgetHops {
		ev.Hops = event.MaxHops
	}
	m := nats.NewMsg(f.subject(function))
	if m.Data, err = json.Marshal(ev); err != nil {
		f.Fatal(err)
	}
	status := map[string]string{forgetRejected: "409", forgetExhausted: "503"}[reason]
	if reason == forgetUnreadable {
		m.Data = []byte(`"` + x.word)
	}
	for k, v := range map[string]string{"Trigger": function, "Reason": reason, "Status": status, "Attempts": "1", "Source-Stream": stream, "Source-Sequence": strconv.FormatUint(at, 10)} {
		if v == "" {
			v = "0"
		}
		m.Header.Set("Flyerbase-"+k, v)
	}
	return m, x
}

// fails puts a failure of a function on the list.
func (f *forgetting) fails(function, reason string) lost {
	f.Helper()
	return f.failsOn(function, reason, f.scope.Stream(), 1)
}

// failsOn does it for the event at a place of a stream.
func (f *forgetting) failsOn(function, reason, stream string, at uint64) lost {
	f.Helper()
	m, x := f.message(function, reason, stream, at)
	ack, err := f.js.PublishMsg(f.Context(), m)
	if err != nil {
		f.Fatal(err)
	}
	x.seq = ack.Sequence
	var ok bool
	if x.failure, ok = f.listed(x); !ok {
		f.Fatalf("a failure isn't on the list:\n%s", f.must("failed"))
	}
	return x
}

// listed is the failure as the list has it.
func (f *forgetting) listed(x lost) (failure, bool) {
	f.Helper()
	return x.in(f.list(""))
}

func (x lost) in(list []failure) (failure, bool) {
	i := slices.IndexFunc(list, func(on failure) bool { return strings.HasPrefix(on.ID, strconv.FormatUint(x.seq, 10)+"-") })
	if i < 0 {
		return failure{}, false
	}
	return list[i], true
}

// dispatches runs a dispatcher in this program, for the functions that there are by now.
func (f *forgetting) dispatches() (stop func()) {
	f.Helper()
	raw, err := os.ReadFile(f.file)
	if err != nil {
		f.Fatal(err)
	}
	triggers, err := dispatch.ParseConfig(raw)
	if err != nil {
		f.Fatal(err)
	}
	name, prefix := dispatch.DeadLetterNames(f.scope.Project, f.scope.Env)
	if _, err := f.js.CreateOrUpdateStream(f.Context(), dispatch.DeadLetterConfig(name, prefix, 1)); err != nil {
		f.Fatal(err)
	}
	d := &dispatch.Dispatcher{JS: f.js, DeadLetterStream: name, DeadLetterPrefix: prefix, Client: &http.Client{}, Log: slog.New(slog.DiscardHandler)}
	if err := d.Apply(f.Context(), triggers); err != nil {
		f.Fatal(err)
	}
	stop = sync.OnceFunc(d.Stop)
	f.Cleanup(stop)
	return stop
}

// deliveriesOf is how often a function got the event of a failure.
func (fn *failuresFunction) deliveriesOf(x lost) (n int) {
	for _, d := range fn.deliveries() {
		if d.id() == x.id {
			n++
		}
	}
	return n
}

// messages is what is in a stream now, by its place.
func (f *forgetting) messages(stream string) map[uint64]*jetstream.RawStreamMsg {
	f.Helper()
	s, err := f.js.Stream(f.Context(), stream)
	if err != nil {
		f.Fatal(err)
	}
	all := map[uint64]*jetstream.RawStreamMsg{}
	for seq := max(1, s.CachedInfo().State.FirstSeq); seq <= s.CachedInfo().State.LastSeq; seq++ {
		m, err := s.GetMsg(f.Context(), seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		} else if err != nil {
			f.Fatal(err)
		}
		all[seq] = m
	}
	return all
}

// kept is where the words of failures still are: in which streams, which anybody with NATS can read,
// and in which files of the server.
func (f *forgetting) kept(xs ...lost) (where []string) {
	f.Helper()
	// All names first: the client gives up on a list that isn't through after 5 seconds.
	var streams []string
	names := f.js.StreamNames(f.Context())
	for name := range names.Name() {
		streams = append(streams, name)
	}
	if err := names.Err(); err != nil {
		f.Fatal(err)
	}
	for _, name := range streams {
		for seq, m := range f.messages(name) {
			for _, x := range xs {
				if strings.Contains(m.Subject+fmt.Sprint(m.Header)+string(m.Data), x.word) {
					where = append(where, fmt.Sprintf("%s: message %d of %s", x.ID, seq, name))
				}
			}
		}
	}
	return append(where, f.files(xs...)...)
}

func (f *forgetting) files(xs ...lost) (where []string) {
	f.Helper()
	of := map[string]string{} // whose word it is; all words are equally long
	for _, x := range xs {
		of[x.word] = x.ID
	}
	if err := filepath.WalkDir(f.disk, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil //nolint:nilerr // the server has removed it meanwhile
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil //nolint:nilerr // as above
		}
		for at, long := 0, len(xs[0].word); ; at++ {
			i := bytes.Index(b[at:], []byte(f.secret))
			if at += i; i < 0 || at+long > len(b) {
				return nil
			}
			if id := of[string(b[at:at+long])]; id != "" && !slices.Contains(where, id+": the file "+filepath.Base(path)) {
				where = append(where, id+": the file "+filepath.Base(path))
			}
		}
	}); err != nil {
		f.Fatal(err)
	}
	return where
}

// onDisk waits until the server has written a failure's event to its disk.
func (f *forgetting) onDisk(xs ...lost) {
	f.Helper()
	for _, x := range xs {
		f.until("on the server's disk", func() bool { return len(f.files(x)) > 0 })
	}
}

// gone checks that failures are off the list, and that nothing of their events is left.
func (f *forgetting) gone(xs ...lost) {
	f.Helper()
	if len(xs) == 0 {
		return
	}
	list := f.list("")
	for _, x := range xs {
		if on, ok := x.in(list); ok {
			f.Errorf("%s was forgotten, and the list has %+v", x.ID, on)
		}
		if out, err := f.run("failed", x.ID); err == nil || strings.Contains(out, x.word) || !strings.Contains(err.Error(), x.ID) {
			f.Errorf("failed %s after it was forgotten: %q, %v, want an error with its id", x.ID, out, err)
		}
	}
	where := f.kept(xs...)
	for end := time.Now().Add(5 * time.Second); len(where) > 0 && time.Now().Before(end); where = f.kept(xs...) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(where) > 0 {
		f.Errorf("it was forgotten, and what was in its event is still there: %q", where)
	}
}

// settles waits until NATS has carried out what a killed command had asked of it:
// the list of failures is the same for a while.
func (f *forgetting) settles() {
	f.Helper()
	was, same := "", 0
	f.until("the same for a while", func() bool {
		is := f.must("failed", "-json")
		if same++; is != was {
			was, same = is, 0
		}
		return same >= 5
	})
}

// stays checks that a failure is on the list as it was, with its event.
func (f *forgetting) stays(xs ...lost) {
	f.Helper()
	list := f.list("")
	for _, x := range xs {
		on, ok := x.in(list)
		if !ok {
			f.Errorf("%s of %s is off the list, and nobody forgot it", x.ID, x.Function)
			continue
		}
		if on.ID != x.ID || on.Function != x.Function || !on.FailedAt.Equal(x.FailedAt) || on.Reason != x.Reason || on.status() != x.status() || on.Attempts != x.Attempts || on.SentAgain != x.SentAgain {
			f.Errorf("the list has %+v, and had %+v", on, x.failure)
		}
		if out, err := f.run("failed", x.ID); err != nil || !strings.Contains(out, x.word) {
			f.Errorf("failed %s, which nobody forgot: %q, %v, want its event", x.ID, out, err)
		}
	}
}

// said is the word that forget says of each failure, by the id at the beginning of its line: "forgotten" of
// one that it took off, and "left".
func (f *forgetting) said(out string) map[string]string {
	f.Helper()
	of := map[string]string{}
	for line := range strings.Lines(out) {
		word := strings.Fields(line)
		if len(word) < 2 || !forgetID.MatchString(word[0]) {
			continue
		}
		if of[word[0]] != "" {
			f.Errorf("there are two lines about %s:\n%s", word[0], out)
		}
		of[word[0]] = strings.TrimRight(word[1], ".,:;")
	}
	return of
}

var forgetID = regexp.MustCompile(`^[0-9]+-[0-9a-f]+$`)

// says checks what forget said: that it took off these, and left those since they were sent again.
func (f *forgetting) says(out string, forgotten, left []lost) {
	f.Helper()
	of := f.said(out)
	for _, x := range forgotten {
		if of[x.ID] != "forgotten" {
			f.Errorf("%s of %s was forgotten, and that isn't said:\n%s", x.ID, x.Function, out)
		}
	}
	for _, x := range left {
		if of[x.ID] != "left" {
			f.Errorf("%s of %s was left, and that isn't said:\n%s", x.ID, x.Function, out)
		}
	}
	if len(of) != len(forgotten)+len(left) {
		f.Errorf("there are lines about %d failures, want %d:\n%s", len(of), len(forgotten)+len(left), out)
	}
	for line := range strings.Lines(out) {
		word := strings.Fields(line)
		if len(word) == 0 {
			continue
		}
		for _, x := range forgotten {
			if word[0] == x.ID && !failuresWordIn(line, x.Function) {
				f.Errorf("the line about %s doesn't name %s, which failed on it: %q", x.ID, x.Function, line)
			}
		}
		for _, x := range left {
			if word[0] == x.ID && !strings.Contains(line, "sent again") {
				f.Errorf("the line about %s doesn't say that it was sent again: %q", x.ID, line)
			}
		}
	}
}

// TestForgetFailedOne lets go of one after the other, whatever the reason. No dispatcher runs, and there
// is no function any more.
func TestForgetFailedOne(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	xs := []lost{f.fails("fn-mail", forgetRejected), f.fails("fn-stock", forgetRejected), f.fails("fn-mail", forgetHops),
		f.fails("fn-mail", forgetExhausted), f.fails("fn-mail", forgetUnreadable), f.fails("fn-mail", forgetRejected)}
	f.onDisk(xs...)
	for _, i := range []int{2, 0, 4, 5, 3} {
		x := xs[i]
		out, err := f.run("forget", x.ID)
		if err != nil {
			t.Errorf("forget %s, which is %s: %v", x.ID, x.Reason, err)
			continue
		}
		f.says(out, []lost{x}, nil)
		f.gone(x)
		if out, err := f.run("forget", x.ID); err == nil || !strings.Contains(err.Error(), x.ID) || len(f.said(out)) > 0 {
			t.Errorf("forget %s, which was forgotten before: %q, %v, want an error with its id", x.ID, out, err)
		}
		if out, err := f.run("resend", x.ID); err == nil || !strings.Contains(err.Error(), x.ID) {
			t.Errorf("resend %s, which was forgotten: %q, %v, want an error with its id", x.ID, out, err)
		}
		if xs[i].seq = 0; x.seq != 0 {
			for _, y := range xs {
				if y.seq != 0 {
					f.stays(y)
				}
			}
		}
	}
	if out, err := f.run("forget", "-function", "fn-mail"); err == nil || !strings.Contains(err.Error(), "fn-mail") {
		t.Errorf("forget all of a function whose failures are all forgotten: %q, %v, want an error that names it", out, err)
	}
	f.stays(xs[1])
}

// TestForgetFailedAll lets go of all that a function failed on, more than the command reads at one time.
func TestForgetFailedAll(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	stay := []lost{f.fails("fn-mail-copy", forgetRejected), f.fails("fn-mai", forgetRejected), f.fails("mail", forgetExhausted)}
	var mine []lost
	const bulk = 530
	for i := range bulk {
		m, x := f.message("fn-mail", []string{forgetRejected, forgetRejected, forgetExhausted, forgetHops, forgetUnreadable}[i%5], f.scope.Stream(), uint64(i+1))
		if _, err := f.js.PublishMsgAsync(m, jetstream.WithStallWait(30*time.Second)); err != nil {
			t.Fatal(err)
		}
		mine = append(mine, x)
	}
	select {
	case <-f.js.PublishAsyncComplete():
	case <-time.After(30 * time.Second):
		t.Fatal("the failures aren't stored after 30 seconds")
	}
	stay = append(stay, f.fails("fn-mail-copy", forgetHops))
	list := f.list("fn-mail")
	if len(list) != bulk {
		t.Fatalf("the list has %d failures, want %d", len(list), bulk)
	}
	byWord := map[string]int{}
	for i, x := range mine {
		byWord[x.word] = i
	}
	bySeq := map[string]failure{}
	for _, x := range list {
		seq, _, _ := strings.Cut(x.ID, "-")
		bySeq[seq] = x
	}
	for seq, m := range f.messages(f.dead()) {
		if m.Subject != f.subject("fn-mail") {
			continue
		}
		word := regexp.MustCompile(regexp.QuoteMeta(f.secret) + "[a-z]+").FindString(string(m.Data))
		i, ok := byWord[word]
		if !ok {
			t.Fatalf("message %d is of no failure", seq)
		}
		mine[i].seq, mine[i].failure = seq, bySeq[strconv.FormatUint(seq, 10)]
	}
	// The same function in other environments, with failures at the same places.
	var elsewhere []*forgetting
	var theirs []lost
	for _, o := range []*forgetting{f.other(f.scope.Project, "e-"+failuresWord()), f.other("p-"+failuresWord(), f.scope.Env)} {
		elsewhere, theirs = append(elsewhere, o), append(theirs, o.fails("fn-mail", forgetRejected))
	}
	f.onDisk(mine[0], mine[bulk/2], mine[bulk-1])

	for _, name := range []string{"*", ">", "fn-*", "fn-mail*", "fn-nobody", "fn", "FN-MAIL", "fn-mail.>", "fn-mail.resend"} {
		if out, err := f.run("forget", "-function", name); err == nil || !strings.Contains(err.Error(), name) || len(f.said(out)) > 0 {
			t.Errorf("forget -function %s: %q, %v, want an error that names it", name, out, err)
		}
	}
	if n := len(f.list("fn-mail")); n != bulk {
		t.Fatalf("nobody named fn-mail, and it has %d failures, want %d", n, bulk)
	}
	out, err := f.run("forget", "-function", "fn-mail")
	if err != nil {
		t.Errorf("forget all of a function: %v", err)
	}
	f.says(out, mine, nil)
	if n := len(f.list("fn-mail")); n != 0 {
		t.Errorf("after all of fn-mail were forgotten the list has %d of them", n)
	}
	f.gone(mine[0], mine[1], mine[2], mine[3], mine[4], mine[bulk/2], mine[bulk-1])
	if where := f.files(mine...); len(where) > 0 {
		t.Errorf("all of fn-mail were forgotten, and what was in %d events is still on the server's disk: %q", len(where), where[:min(5, len(where))])
	}
	for _, m := range f.messages(f.dead()) {
		if all := m.Subject + fmt.Sprint(m.Header) + string(m.Data); strings.Contains(all, f.secret) && !slices.ContainsFunc(stay, func(x lost) bool { return strings.Contains(all, x.word) }) {
			t.Fatalf("the stream of failed events still has %s", all)
		}
	}
	f.stays(stay...)
	for i, o := range elsewhere {
		o.stays(theirs[i])
	}
	// One that comes later is on the list like any other.
	f.stays(f.fails("fn-mail", forgetRejected))
}

// TestForgetFailedSentAgain leaves alone what is on its way to its function.
func TestForgetFailedSentAgain(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	fn := f.function("fn-mail", "orders/{id}", http.StatusOK, nil)
	answer := fn.holds(t)
	stop := f.dispatches()
	a, b := f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetRejected)
	leaves := func(xs ...lost) {
		t.Helper()
		for i, x := range xs {
			if out, err := f.run("forget", x.ID); err == nil || !strings.Contains(err.Error(), x.ID) || !strings.Contains(err.Error(), "sent again") || len(f.said(out)) > 0 {
				t.Errorf("forget %s, which was sent again and isn't answered: %q, %v, want an error that says so", x.ID, out, err)
			}
			xs[i].SentAgain = true
		}
		f.stays(xs...)
	}
	f.must("resend", a.ID)
	f.until("on its way", func() bool { return fn.deliveriesOf(a) == 1 })
	leaves(a)
	f.stays(b)
	if a.SentAgain = true; t.Failed() {
		return
	}

	// With all of the function's the others go, and it says which it left.
	c, d, e := f.fails("fn-mail", forgetHops), f.fails("fn-stock", forgetRejected), f.fails("fn-mail", forgetUnreadable)
	g, h := f.fails("fn-mail", forgetExhausted), f.fails("fn-mail", forgetRejected)
	f.must("resend", g.ID)
	g.SentAgain = true
	out, err := f.run("forget", "-function", "fn-mail")
	if err == nil {
		t.Errorf("forget all of a function, of which two are on their way: no error, want one since they are left:\n%s", out)
	}
	f.says(out, []lost{b, c, e, h}, []lost{a, g})
	f.gone(b, c, e, h)
	f.stays(a, d, g)
	out, err = f.run("forget", "-function", "fn-mail")
	if err == nil {
		t.Errorf("forget all of a function, whose only two are on their way: no error:\n%s", out)
	}
	f.says(out, nil, []lost{a, g})
	// It is still on its way, so it can't be sent once more either.
	if out, err := f.run("resend", a.ID); err == nil || !strings.Contains(err.Error(), "sent again") {
		t.Errorf("resend of what is on its way, after forget has left it: %q, %v, want an error that says so", out, err)
	}
	// The dispatcher goes, with nothing answered. The next one goes on with it.
	stop()
	leaves(a)
	before := fn.deliveriesOf(a)
	f.dispatches()
	f.until("on its way once more", func() bool { return fn.deliveriesOf(a) > before })
	answer()
	f.until("accepted", func() bool { return len(f.list("fn-mail")) == 0 })
	if out, err := f.run("forget", a.ID); err == nil || !strings.Contains(err.Error(), a.ID) || len(f.said(out)) > 0 {
		t.Errorf("forget %s, which its function has accepted: %q, %v, want an error with its id", a.ID, out, err)
	}

	// One on which the function failed once more is answered.
	fn.answers(http.StatusGone)
	x, y := f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetExhausted)
	again := func(times int, xs ...lost) {
		t.Helper()
		for range times {
			for _, x := range xs {
				f.must("resend", x.ID)
				f.until("back on the list", func() bool { on, ok := f.listed(x); return ok && !on.SentAgain && on.status() == http.StatusGone })
			}
		}
	}
	again(1, x)
	// Sent again for the second time, it is on its way like any other.
	answer = fn.holds(t)
	f.must("resend", x.ID)
	f.until("on its way for the second time", func() bool { return fn.deliveriesOf(x) == 2 })
	x.failure, _ = f.listed(x)
	leaves(x)
	answer()
	f.until("back on the list", func() bool { on, ok := f.listed(x); return ok && !on.SentAgain })
	f.onDisk(x)
	f.says(f.must("forget", x.ID), []lost{x}, nil)
	f.gone(x)
	again(2, y)
	z := f.fails("fn-mail", forgetRejected)
	f.says(f.must("forget", "-function", "fn-mail"), []lost{y, z}, nil)
	f.gone(y, z)
	time.Sleep(250 * time.Millisecond)
	for _, x := range []struct {
		lost
		most int
	}{{a, 2}, {b, 0}, {c, 0}, {h, 0}, {x, 2}, {y, 2}, {z, 0}} {
		if n := fn.deliveriesOf(x.lost); n > x.most {
			t.Errorf("the function got %s %d times, want %d at most", x.ID, n, x.most)
		}
	}
	f.stays(d)
}

// forgetLine is a way to the NATS server on which before is called before each message that a client sends,
// with its number, its subject and what is in it. The message goes on with the subject that it returns, and
// with none the line breaks. With replicas somebody who came too late hears it in the words of a server that
// has other copies of the stream to ask.
func (f *forgetting) forgetLine(replicas bool, before func(n int, subject, body string) string) string {
	f.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	serve := func(client net.Conn) {
		defer func() { _ = client.Close() }()
		server, err := net.Dial("tcp", strings.TrimPrefix(f.nats, "nats://"))
		if err != nil {
			return
		}
		defer func() { _ = server.Close() }()
		go func() {
			if replicas {
				forgetReplicas(client, server)
			} else {
				_, _ = io.Copy(client, server)
			}
			_ = client.Close()
		}()
		r := bufio.NewReader(client)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			word := strings.Fields(line)
			if len(word) > 2 && (strings.EqualFold(word[0], "PUB") || strings.EqualFold(word[0], "HPUB")) {
				long, err := strconv.Atoi(word[len(word)-1])
				if err != nil {
					return
				}
				body := make([]byte, long+2)
				if _, err := io.ReadFull(r, body); err != nil {
					return
				}
				mu.Lock()
				n++
				word[1] = before(n, word[1], string(body[:long]))
				mu.Unlock()
				if word[1] == "" {
					return
				}
				line = strings.Join(word, " ") + "\r\n" + string(body)
			}
			if _, err := io.WriteString(server, line); err != nil {
				return
			}
		}
	}
	f.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			client, err := l.Accept()
			if err != nil {
				return
			}
			go serve(client)
		}
	}()
	return "nats://" + l.Addr().String()
}

var forgetTooLate = regexp.MustCompile(`"err_code":10071,"description":"wrong last sequence: \d+"`)

// forgetReplicas passes on what the server says. If a stream has several replicas, and somebody else's message
// is still on its way to them, the server says that one came too late with another number, and without the place.
func forgetReplicas(client io.Writer, server io.Reader) {
	r := bufio.NewReader(server)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if word := strings.Fields(line); len(word) > 3 && (word[0] == "MSG" || word[0] == "HMSG") {
			long, err := strconv.Atoi(word[len(word)-1])
			if err != nil {
				return
			}
			body := make([]byte, long+2)
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			if word[0] == "MSG" {
				body = forgetTooLate.ReplaceAll(body, []byte(`"err_code":10164,"description":"wrong last sequence"`))
				word[len(word)-1] = strconv.Itoa(len(body) - 2)
			}
			line = strings.Join(word, " ") + "\r\n" + string(body)
		}
		if _, err := io.WriteString(client, line); err != nil {
			return
		}
	}
}

// elsewhere runs a command as somebody on another machine does: in a program of its own.
func (f *forgetting) elsewhere(command string, args ...string) (string, error) {
	f.Helper()
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	cmd := exec.Command(self)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(),
		failuresArgs + "=" + strings.Join(slices.Concat([]string{command, "-nats", f.nats, "-project", f.scope.Project, "-env", f.scope.Env}, args), "\n")}
	var out, says bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &says
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s (%w)", strings.TrimSpace(says.String()), err)
	}
	return out.String(), nil
}

// meanwhile runs a command, and before its nth message to NATS somebody else does something from its
// beginning to its end. If the command sends fewer messages, that is after it, and more is false.
func (f *forgetting) meanwhile(n int, replicas bool, does func(), command string, args ...string) (out string, more bool, err error) {
	f.Helper()
	line := f.forgetLine(replicas, func(is int, subject, _ string) string {
		if is == n {
			more = true
			does()
		}
		return subject
	})
	out, err = f.run(command, append([]string{"-nats", line}, args...)...)
	if !more {
		does()
	}
	return out, more, err
}

// forgetHow is how two people do something at the same moment.
type forgetHow struct {
	name   string
	status int  // what the function answers
	held   bool // it answers only once both are through
	// The rest is for a failure that they both name.
	again    bool // it was sent again before, and the function failed on it once more
	replicas bool // the stream has several
	apart    bool // the second one is on another machine
	between  bool // the second one has all but deleted it when the first one goes on, and deletes it after that
}

// TestForgetFailedAtOnce has one person who forgets a failure while another sends it again: before each
// message with which the one asks NATS for something, the other does all of theirs.
func TestForgetFailedAtOnce(t *testing.T) {
	t.Parallel()
	for _, how := range []forgetHow{
		{name: "forget, accepted", status: http.StatusOK},
		{name: "resend, accepted", status: http.StatusOK},
		{name: "forget, on its way", status: http.StatusOK, held: true},
		{name: "resend, on its way", status: http.StatusOK, held: true},
		{name: "forget, failed again", status: http.StatusGone},
		{name: "resend, failed again", status: http.StatusGone},
		{name: "forget, from two machines", status: http.StatusOK, held: true, again: true, replicas: true, apart: true},
		{name: "resend, while the other is in between", status: http.StatusOK, again: true, replicas: true, between: true},
	} {
		first, _, _ := strings.Cut(how.name, ",")
		t.Run(how.name, func(t *testing.T) {
			t.Parallel()
			f := newForgetting(t)
			fn := f.function("fn-mail", "orders/{id}", how.status, map[string]any{"concurrency": 8})
			f.dispatches()
			sent := map[string]int{} // how often the function should get each event
			for _, all := range []bool{false, true} {
				for n, more := 1, !all || !how.again; more && !t.Failed(); n++ {
					if n > 100 {
						t.Fatalf("%s sends more than 100 messages", first)
					}
					more = f.atOnce(fn, sent, first, all, n, how)
				}
			}
			time.Sleep(250 * time.Millisecond)
			got := map[string]int{}
			for _, d := range fn.deliveries() {
				got[d.id()]++
			}
			for id, times := range sent {
				if got[id] != times {
					t.Errorf("the function got an event %d times, and it was sent again %d times", got[id], times)
				}
			}
		})
	}
}

// atOnce has the first command name one failure, or all three of the function, and before its nth message
// the other one name one of them. It returns false if there was no such message.
func (f *forgetting) atOnce(fn *failuresFunction, sent map[string]int, first string, all bool, n int, how forgetHow) (more bool) {
	f.Helper()
	x, args, others := f.fails("fn-mail", forgetRejected), []string{"-function", "fn-mail"}, []lost(nil)
	if how.again {
		fn.answers(http.StatusGone)
		f.must("resend", x.ID)
		f.until("back on the list", func() bool { on, ok := f.listed(x); return ok && !on.SentAgain && on.status() == http.StatusGone })
		fn.answers(how.status)
		sent[x.id] = 1
	}
	answer := func() {}
	if how.held {
		answer = fn.holds(f)
	}
	if all {
		others = []lost{f.fails("fn-mail", forgetExhausted), f.fails("fn-mail", forgetRejected)}
		x, others[0] = others[0], x // in the middle
	} else {
		args = []string{x.ID}
	}
	answered := func(xs ...lost) {
		f.Helper()
		f.until("answered", func() bool {
			return !slices.ContainsFunc(f.list("fn-mail"), func(on failure) bool {
				return on.SentAgain && slices.ContainsFunc(xs, func(x lost) bool { return x.ID == on.ID })
			})
		})
	}
	outs, errs := map[string]string{}, map[string]error{}
	second := map[string]string{"forget": "resend", "resend": "forget"}[first]
	var out string
	var err error
	goOn, through := make(chan struct{}), make(chan struct{})
	outs[first], more, errs[first] = f.meanwhile(n, how.replicas, func() {
		switch {
		case how.apart:
			out, err = f.elsewhere(second, x.ID)
		case how.between:
			deletes, once := make(chan struct{}), sync.Once{}
			line := f.forgetLine(false, func(_ int, subject, _ string) string {
				if strings.Contains(subject, ".MSG.DELETE.") {
					once.Do(func() {
						close(deletes)
						select {
						case <-goOn:
						case <-time.After(10 * time.Second): // the first one waits for it to be through
						}
					})
				}
				return subject
			})
			go func() {
				defer close(through)
				out, err = f.run(second, "-nats", line, x.ID)
			}()
			select {
			case <-deletes:
			case <-through:
			}
			return
		default:
			out, err = f.run(second, x.ID)
		}
		if second == "resend" && err == nil && !how.held {
			answered(x)
		}
	}, first, args...)
	if close(goOn); how.between {
		<-through
	}
	outs[second], errs[second] = out, err
	what := fmt.Sprintf("%s %v, and %s before its message %d: %q, %v, and %q, %v", first, args, second, n, outs[first], errs[first], outs[second], errs[second])

	resent := errs["resend"] == nil
	if first == "resend" && all {
		resent = strings.Contains(outs["resend"], x.ID+"  sent again")
	}
	forgotten := f.said(outs["forget"])[x.ID] == "forgotten"
	_, listed := f.listed(x)
	switch {
	case forgotten && errs["forget"] != nil, !forgotten && errs["forget"] == nil && (listed || !all):
		f.Errorf("%s. What forget says and how it ends don't agree", what)
	case forgotten && listed:
		f.Errorf("%s. It is still on the list", what)
	case forgotten && resent && fn.answer() == http.StatusOK:
		f.Errorf("%s. It was sent again, and all the same forgotten", what)
	case !forgotten && !resent && !listed:
		f.Errorf("%s. Neither was done, and it is off the list", what)
	case !forgotten && resent && how.held && !strings.Contains(fmt.Sprint(outs["forget"], errs["forget"]), "sent again"):
		f.Errorf("%s. forget doesn't say that it was sent again", what)
	case forgotten && !resent && failuresSays(outs["resend"], errs["resend"], x.ID, "sent again"):
		f.Errorf("%s. resend says that it was sent again, and it was forgotten", what)
	}
	if forgotten {
		f.gone(x)
	}
	sent[x.id] += map[bool]int{true: 1}[resent]
	for _, y := range others {
		if first == "resend" {
			sent[y.id] = 1
			continue
		}
		if sent[y.id] = 0; f.said(outs["forget"])[y.ID] != "forgotten" {
			f.Errorf("%s. %s should be forgotten", what, y.ID)
		}
		f.gone(y)
	}
	answer()
	answered(append(others, x)...)
	f.empties()
	return more
}

// empties the stream of failed events, for whatever comes next.
func (f *forgetting) empties() {
	f.Helper()
	s, err := f.js.Stream(f.Context(), f.dead())
	if err == nil {
		err = s.Purge(f.Context())
	}
	if err != nil {
		f.Fatal(err)
	}
}

// failuresSays reports whether a command said something of a failure: in its error, or in the line that begins with
// the id.
func failuresSays(out string, err error, id, what string) bool {
	if err != nil && strings.Contains(err.Error(), id) && strings.Contains(err.Error(), what) {
		return true
	}
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, id+" ") && strings.Contains(line, what) {
			return true
		}
	}
	return false
}

// answer is the status that the function answers with.
func (fn *failuresFunction) answer() int {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return fn.status
}

// TestForgetFailedMeanwhile has other things that happen while all of a function's are forgotten: a new
// one comes, somebody else forgets one, one is answered.
func TestForgetFailedMeanwhile(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	fn := f.function("fn-mail", "orders/{id}", http.StatusOK, map[string]any{"concurrency": 8})
	f.dispatches()
	for name, does := range map[string]func(x lost) []lost{
		"another comes": func(lost) []lost { return []lost{f.fails("fn-mail", forgetRejected)} },
		"somebody else forgets one": func(x lost) []lost {
			_, _ = f.run("forget", x.ID)
			return nil
		},
	} {
		for n, more := 1, true; more; n++ {
			if n > 200 {
				t.Fatal("forget sends more than 200 messages for three failures")
			}
			xs := []lost{f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetHops), f.fails("fn-mail", forgetExhausted)}
			var came []lost
			var out string
			var err error
			out, more, err = f.meanwhile(n, false, func() { came = does(xs[1]) }, "forget", "-function", "fn-mail")
			of, list := f.said(out), f.list("")
			var off []lost
			for i, x := range slices.Concat(xs, came) {
				_, listed := x.in(list)
				if of[x.ID] == "forgotten" == listed && (listed || i != 1) {
					t.Errorf("%s before message %d of forget -function: %q, %v. That %s is on the list is %t", name, n, out, err, x.ID, listed)
				}
				if listed && i < len(xs) {
					t.Errorf("%s before message %d of forget -function: %q, %v. %s is still there", name, n, out, err, x.ID)
				}
				if !listed {
					off = append(off, x)
				}
			}
			f.gone(off...)
			if t.Failed() {
				return
			}
			f.empties()
		}
	}
	f.quiet(fn, 0, "nobody sent anything again")
}

// TestForgetFailedBrokenOff has a command that is killed in the middle. Whatever is still on the list can
// be forgotten then, or was forgotten.
func TestForgetFailedBrokenOff(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := newForgetting(t)
	fn := f.function("fn-mail", "orders/{id}", http.StatusOK, map[string]any{"concurrency": 8})
	fn.holds(t) // what is sent again stays on its way
	f.dispatches()
	var forgotten []lost // and never sent again
	for _, how := range []string{"one", "one, and it is sent again after that", "all of a function"} {
		var xs []lost
		all := how == "all of a function"
		args := func() []string {
			if all {
				return []string{"-function", "fn-mail"}
			}
			return []string{xs[0].ID}
		}
		fails := func() {
			if xs = []lost{f.fails("fn-mail", forgetRejected)}; all {
				xs = append(xs, f.fails("fn-mail", forgetExhausted), f.fails("fn-mail", forgetUnreadable))
			}
		}
		// Once to the end, to see from where on it has changed something.
		fails()
		var mu sync.Mutex
		var from, last int
		line := f.forgetLine(false, func(n int, subject, _ string) string {
			mu.Lock()
			defer mu.Unlock()
			if last = n; from == 0 && (!strings.HasPrefix(subject, "$JS.API.") || strings.Contains(subject, "DELETE") || strings.Contains(subject, "PURGE")) && !strings.HasPrefix(subject, "$JS.API.CONSUMER.") {
				from = n
			}
			return subject
		})
		if out, err := f.run("forget", append([]string{"-nats", line}, args()...)...); err != nil {
			t.Fatalf("forget %v: %q, %v", args(), out, err)
		}
		mu.Lock()
		first, end := from, last
		mu.Unlock()
		if first == 0 {
			t.Fatal("forget changes nothing in NATS")
		}
		for at := first + 1; at <= end+1; at++ {
			fails()
			cmd := exec.Command(self)
			started, ended := make(chan struct{}), make(chan struct{})
			line := f.forgetLine(false, func(n int, subject, _ string) string {
				if n < at {
					return subject
				}
				if n == at {
					<-started
					_ = cmd.Process.Kill()
				}
				<-ended
				return ""
			})
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(),
				failuresArgs + "=" + strings.Join(slices.Concat([]string{"forget", "-nats", line, "-project", f.scope.Project, "-env", f.scope.Env}, args()), "\n")}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			close(started)
			_ = cmd.Wait()
			close(ended)
			f.settles()
			if strings.Contains(how, "sent again") {
				// It goes, or it is refused, since it is all but forgotten. Then nobody has sent it again.
				out, err := f.run("resend", xs[0].ID)
				if err == nil {
					if out, err := f.run("forget", xs[0].ID); err == nil || !strings.Contains(err.Error(), "sent again") {
						t.Errorf("forget was killed before its message %d of %d, resend said %q, and forget says %q, %v, want an error that says that it was sent again", at, end, out, out, err)
					}
					f.empties()
					continue
				}
				if failuresSays(out, err, xs[0].ID, "sent again") {
					t.Errorf("forget was killed before its message %d of %d, and resend says %q, %v. Nobody has sent it again", at, end, out, err)
				}
			}
			var left []string
			list := f.list("")
			for _, x := range xs {
				if _, ok := x.in(list); ok {
					left = append(left, x.ID)
				}
			}
			if len(left) > 0 {
				if out, err := f.run("forget", args()...); err != nil {
					t.Errorf("forget %v was killed before its message %d of %d. Once more it says %q, %v", args(), at, end, out, err)
				} else if of := f.said(out); slices.ContainsFunc(left, func(id string) bool { return of[id] != "forgotten" }) {
					t.Errorf("forget %v was killed before its message %d of %d. Once more it doesn't name all of %q:\n%s", args(), at, end, left, out)
				}
			}
			if f.gone(xs...); t.Failed() {
				return
			}
			forgotten = append(forgotten, xs...)
		}
	}
	time.Sleep(250 * time.Millisecond)
	for _, x := range forgotten {
		if n := fn.deliveriesOf(x); n > 0 {
			t.Errorf("the function got %s %d times, and nobody sent it again", x.ID, n)
		}
	}
}

// TestForgetFailedRefused has what can't be meant, and what isn't on the list.
func TestForgetFailedRefused(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	fn := f.function("fn-mail", "orders/{id}", http.StatusGone, nil)
	f.dispatches()
	x, y := f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetHops)
	// It failed once more, so that there are messages about it that are no failures.
	f.must("resend", x.ID)
	f.gets(fn, 1)
	f.until("back on the list", func() bool {
		on, _ := f.listed(x)
		x.failure = on
		return !on.SentAgain && on.status() == http.StatusGone
	})
	o := f.other(f.scope.Project, "e-"+failuresWord())
	theirs := o.fails("fn-mail", forgetRejected)

	seq, end, _ := strings.Cut(x.ID, "-")
	wrong := "0000"
	if end == wrong {
		wrong = "0001"
	}
	unknown := []string{seq, seq + "-", seq + "-" + wrong, x.ID + "0", "0" + x.ID, "-" + end, "0-0000", "99999999-" + end, "mail", theirs.ID + "00", "*", ">"}
	for at, m := range f.messages(f.dead()) {
		// The id that this message would have, if it were a failure.
		if id := fmt.Sprintf("%d-%04x", at, uint16(m.Time.UnixMicro())); at != x.seq && at != y.seq { //nolint:gosec // the last 16 bits
			unknown = append(unknown, id)
		} else if id != x.ID && id != y.ID {
			t.Fatalf("message %d has the id %s, want one of %s and %s", at, id, x.ID, y.ID)
		}
	}
	before := f.messages(f.dead())
	for _, id := range unknown {
		if id == theirs.ID {
			continue
		}
		out, err := f.run("forget", "--", id)
		if err == nil || !strings.Contains(err.Error(), id) || len(f.said(out)) > 0 {
			t.Errorf("forget %s, which isn't on the list: %q, %v, want an error that names it", id, out, err)
		}
	}
	for _, args := range [][]string{{}, {x.ID, y.ID}, {x.ID, "-function", "fn-mail"}, {"-function", "fn-mail", x.ID}, {""}, {"-function", ""}, {"-function", "fn mail"}, {"-function", " "},
		{"-function", "fn-mail\n"}, {"-function"}, {"-all"}, {x.ID, "-nats", "nats://127.0.0.1:1"}, {"-function", "fn-mail", "-env", "e-" + failuresWord()}} {
		if out, err := f.run("forget", args...); err == nil || len(f.said(out)) > 0 {
			t.Errorf("forget %q: %q, %v, want an error", args, out, err)
		}
	}
	after := f.messages(f.dead())
	if len(after) != len(before) {
		t.Errorf("the stream of failed events had %d messages before, and has %d now", len(before), len(after))
	}
	f.stays(x, y)
	o.stays(theirs)
	f.quiet(fn, 1, "nobody sent anything again")
}

// everything is what NATS has beside the failures: the streams with their settings, what is in them, and
// who reads them.
func (f *forgetting) everything() string {
	f.Helper()
	var all []string
	streams := f.js.ListStreams(f.Context())
	for info := range streams.Info() {
		config, err := json.Marshal(info.Config)
		if err != nil {
			f.Fatal(err)
		}
		is := info.Config.Name + " " + string(config)
		if info.Config.Name != f.dead() {
			is += fmt.Sprintf(" has %d messages, %d to %d", info.State.Msgs, info.State.FirstSeq, info.State.LastSeq)
		}
		s, err := f.js.Stream(f.Context(), info.Config.Name)
		if err != nil {
			f.Fatal(err)
		}
		readers := s.ListConsumers(f.Context())
		var who []string
		for r := range readers.Info() {
			if r.Config.Durable == "" {
				continue
			}
			config, err := json.Marshal(r.Config)
			if err != nil {
				f.Fatal(err)
			}
			who = append(who, string(config))
		}
		if err := readers.Err(); err != nil {
			f.Fatal(err)
		}
		slices.Sort(who)
		all = append(all, is+"\n  "+strings.Join(who, "\n  "))
	}
	if err := streams.Err(); err != nil {
		f.Fatal(err)
	}
	slices.Sort(all)
	return strings.Join(all, "\n")
}

// TestForgetFailedNothingElse looks at what the events came from, and at the function: all of it stays.
func TestForgetFailedNothingElse(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	fn := f.function("fn-mail", "orders/{id}", http.StatusGone, nil)
	stock := f.function("fn-stock", "stock/{id}", http.StatusOK, nil)
	hold := stock.holds(t)
	f.dispatches()
	// There is something at the place of each failure in the streams that they came from, and the failures
	// are at other places in their own.
	schedules := schedule.Env{JS: f.js, Project: f.scope.Project, Env: f.scope.Env}
	if err := schedules.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := schedules.Apply(t.Context(), []schedule.Spec{{Name: "nightly", Cron: "@yearly"}, {Name: "weekly", Cron: "@yearly"}}); err != nil {
		t.Fatal(err)
	}
	tasks := subject.EnvStream(f.scope.Project, f.scope.Env, "TASKS")
	for range 5 {
		f.enqueue("mails")
		ev, err := event.New(event.DocumentCreated, "documents/news/"+failuresWord(), event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "bob"}, event.DocumentData{New: map[string]any{"n": 1}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.log.Append(t.Context(), strings.TrimPrefix(ev.Subject, "documents/"), commitlog.Any, ev); err != nil {
			t.Fatal(err)
		}
	}
	own := f.fails("fn-stock", forgetRejected)
	f.must("resend", own.ID)
	f.until("on its way", func() bool { return stock.deliveriesOf(own) == 1 })
	own.failure, _ = f.listed(own)
	xs := []lost{f.failsOn("fn-mail", forgetRejected, f.scope.Stream(), 2), f.failsOn("fn-mail", forgetRejected, tasks, 1),
		f.failsOn("fn-mail", forgetRejected, tasks, 3), f.failsOn("fn-mail", forgetRejected, schedules.Stream(), 1), f.failsOn("fn-mail", forgetRejected, f.scope.Stream(), 4)}
	twice := f.fails("fn-mail", forgetRejected)
	f.must("resend", twice.ID)
	f.gets(fn, 1)
	f.until("back on the list", func() bool {
		twice.failure, _ = f.listed(twice)
		return !twice.SentAgain && twice.status() == http.StatusGone
	})
	stay := []lost{own, f.fails("fn-stock", forgetHops), twice}

	was, had := f.everything(), f.messages(f.dead())
	check := func(when string, forgotten ...lost) {
		t.Helper()
		is := f.everything()
		for end := time.Now().Add(3 * time.Second); is != was && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			is = f.everything()
		}
		if is != was {
			t.Errorf("%s. NATS had\n%s\nand has\n%s", when, was, is)
		}
		has := f.messages(f.dead())
		for seq, m := range had {
			if slices.ContainsFunc(forgotten, func(x lost) bool { return x.seq == seq || strings.HasSuffix(m.Subject, fmt.Sprintf(".%d", x.seq)) }) {
				continue
			}
			if is := has[seq]; is == nil || is.Subject != m.Subject || !bytes.Equal(is.Data, m.Data) || fmt.Sprint(is.Header) != fmt.Sprint(m.Header) {
				t.Errorf("%s. Message %d of the failed events, on %s, isn't what it was", when, seq, m.Subject)
			}
		}
	}
	for i, x := range xs[:4] {
		f.says(f.must("forget", x.ID), []lost{x}, nil)
		check("One was forgotten", xs[:i+1]...)
	}
	f.stays(stay...)
	f.says(f.must("forget", "-function", "fn-mail"), []lost{xs[4], twice}, nil)
	check("All of a function were forgotten", append(slices.Clone(xs), twice)...)
	f.stays(stay[:2]...)

	// The function still gets what comes, a new failure is on the list, and it can be sent again.
	f.gets(fn, 1)
	f.write(f.path("orders"), 0)
	f.gets(fn, 2)
	x := f.one(fn)
	fn.answers(http.StatusOK)
	f.must("resend", x.ID)
	f.failed(fn, 0)
	f.quiet(fn, 3, "one event came, failed, and was sent again")
	hold()
	f.until("accepted", func() bool { _, ok := f.listed(own); return !ok })
	if n := stock.deliveriesOf(own); n != 1 {
		t.Errorf("fn-stock got the event that was on its way %d times, want once", n)
	}
	for _, x := range xs {
		if n := fn.deliveriesOf(x); n != 0 {
			t.Errorf("fn-mail got %s, which was forgotten, %d times", x.ID, n)
		}
	}
}

// forgetFull can't be written to.
type forgetFull struct{}

func (forgetFull) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// TestForgetFailedStore has a stream that deletes nothing, and an output that is full.
func TestForgetFailedStore(t *testing.T) {
	t.Parallel()
	f := newForgetting(t)
	if err := f.js.DeleteStream(t.Context(), f.dead()); err != nil {
		t.Fatal(err)
	}
	f.store(true)
	xs := []lost{f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetHops)}
	for _, args := range [][]string{{xs[0].ID}, {"-function", "fn-mail"}} {
		out, err := f.run("forget", args...)
		if of := f.said(out); err == nil || of[xs[0].ID] == "forgotten" || of[xs[1].ID] == "forgotten" {
			t.Errorf("forget %v, and NATS refuses to delete anything: %q, %v, want an error", args, out, err)
		}
	}
	if n := len(f.list("fn-mail")); n != 2 {
		t.Errorf("NATS refused to delete them, and the list has %d failures, want 2", n)
	}
	// It deletes all but one of a function's.
	most := f.other(f.scope.Project, "m-"+failuresWord())
	for i := range 3 {
		ys := []lost{most.fails("fn-mail", forgetRejected), most.fails("fn-mail", forgetExhausted), most.fails("fn-mail", forgetRejected)}
		stuck := regexp.MustCompile(fmt.Sprintf(`"seq": ?%d\b`, ys[i].seq))
		line := most.forgetLine(false, func(_ int, subject, body string) string {
			if strings.Contains(subject, ".MSG.DELETE.") && stuck.MatchString(body) {
				return strings.Replace(subject, most.dead(), "NO_SUCH_STREAM", 1)
			}
			return subject
		})
		out, err := most.run("forget", "-nats", line, "-function", "fn-mail")
		if err == nil {
			t.Errorf("forget all of a function, and NATS doesn't delete %s: no error:\n%s", ys[i].ID, out)
		}
		of, list := most.said(out), most.list("")
		for _, y := range ys {
			if _, listed := y.in(list); of[y.ID] == "forgotten" == listed || y.ID == ys[i].ID && !listed {
				t.Errorf("forget all of a function, and NATS doesn't delete %s: %q, %v. That %s is on the list is %t", ys[i].ID, out, err, y.ID, listed)
			}
		}
		if out, err := most.run("forget", "-function", "fn-mail"); err != nil {
			t.Errorf("forget the rest, once NATS deletes again: %q, %v", out, err)
		}
		most.gone(ys...)
	}

	// Where NATS deletes, and somebody can read it, the same goes well: so it is for these two reasons that it doesn't here.
	o := f.other(f.scope.Project, "e-"+failuresWord())
	for _, all := range []bool{false, true} {
		x := o.fails("fn-mail", forgetRejected)
		args := []string{x.ID}
		if all {
			args = []string{"-function", "fn-mail"}
		}
		if out, err := o.run("forget", args...); err != nil || o.said(out)[x.ID] != "forgotten" {
			t.Errorf("forget %v, and nothing is in its way: %q, %v", args, out, err)
		}
	}
	for _, all := range []bool{false, true} {
		x := o.fails("fn-mail", forgetRejected)
		args := []string{"forget", "-nats", o.nats, "-project", o.scope.Project, "-env", o.scope.Env, x.ID}
		if all {
			args = append(args[:len(args)-1], "-function", "fn-mail")
		}
		if err := functionsCmd(args, forgetFull{}); err == nil {
			t.Errorf("%v ends without an error, and nobody could read what it says", args)
		}
	}
}

func TestForgetFailedHelp(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var server string // the address of NATS in the environment
	program := func(args ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), self)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(), "TZ=Asia/Tokyo", failuresArgs + "=" + strings.Join(args, "\n")}
		if server != "" {
			cmd.Env = append(cmd.Env, "FLYERBASE_NATS_URL="+server)
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, _ := program("-h")
	for _, has := range []string{`(?m)^\s*forget\b.*<id>`, `(?m)^\s*forget\b.*-function\b`, `failed`, `resend`} {
		if !regexp.MustCompile(has).MatchString(out) {
			t.Errorf("flyerbase functions -h has no line like %s:\n%s", has, out)
		}
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "functions.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, has := range []string{"flyerbase functions forget", "flyerbase functions forget -function"} {
		if !strings.Contains(string(docs), has) {
			t.Errorf("docs/functions.md doesn't have %q", has)
		}
	}
	// As a program of its own: what goes wrong is its exit status.
	f := newForgetting(t)
	x := f.fails("fn-mail", forgetRejected)
	where := []string{"-nats", f.nats, "-project", f.scope.Project, "-env", f.scope.Env}
	if out, err := program(slices.Concat([]string{"forget"}, where, []string{x.ID + "0"})...); err == nil || !strings.Contains(out, x.ID+"0") {
		t.Errorf("flyerbase functions forget of an unknown id: %v\n%s", err, out)
	}
	out, err = program(slices.Concat([]string{"forget", x.ID}, where)...)
	if err != nil {
		t.Errorf("flyerbase functions forget: %v\n%s", err, out)
	}
	f.says(out, []lost{x}, nil)
	// Without -nats it goes by the environment, as resend does.
	y := f.fails("fn-mail", forgetHops)
	server = f.nats
	out, err = program(slices.Concat([]string{"forget"}, where[2:], []string{"-function", "fn-mail"})...)
	if err != nil {
		t.Errorf("flyerbase functions forget with $FLYERBASE_NATS_URL: %v\n%s", err, out)
	}
	f.says(out, []lost{y}, nil)
	f.gone(x, y)
}

// TestForgetFailedDemo is shown to whoever approves the change. It prints the same each time: every time of
// a failure is one from the docs, and an id is as many letters as it has.
func TestForgetFailedDemo(t *testing.T) {
	f := newForgetting(t)
	f.secret = "somebody" // whose mail isn't in what these commands print
	fn := f.function("fn-mail", "orders/{id}", http.StatusOK, nil)
	hold := fn.holds(t)
	f.dispatches()
	xs := []lost{f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetRejected), f.fails("fn-mail", forgetHops)}
	f.onDisk(xs...)
	quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = quiet.Close() }()
	at := regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
	names := []string{"1001-9c1e", "1002-77aa", "1003-0b5d"}
	run := func(args ...string) (string, error) {
		defer func(stderr *os.File) { os.Stderr = stderr }(os.Stderr)
		os.Stderr = quiet // where a command says what it knows, if it doesn't know this one
		return f.run(args[0], args[1:]...)
	}
	said := func(text string) string {
		text = at.ReplaceAllString(text, "2027-01-03T08:00:00Z")
		for i, x := range xs {
			text = strings.ReplaceAll(text, x.ID, names[i])
		}
		return text
	}
	show := func(args ...string) string {
		out, err := run(args...)
		text := out
		if err != nil {
			first, _, _ := strings.Cut(err.Error(), "\n")
			text += first + "\n"
		}
		fmt.Printf("$ flyerbase functions %s\n%s\n", said(strings.Join(args, " ")), said(text))
		return out
	}
	kept := func(x lost) string {
		if len(f.kept(x)) > 0 {
			return "is still in the list's store"
		}
		return "is gone"
	}
	fmt.Println("# fn-mail failed on three orders. The first one was a test, and nobody waits for its mail.")
	show("failed")
	one := show("forget", xs[0].ID)
	fmt.Printf("What was in that order %s.\n\n", kept(xs[0]))
	fmt.Println("# Somebody sends the second one again, and fn-mail hasn't answered yet.")
	if _, err := run("resend", xs[1].ID); err != nil {
		t.Error(err)
	}
	all := show("forget", "-function", "fn-mail")
	show("failed")
	hold()
	f.until("answered", func() bool { return len(f.list("fn-mail")) == 0 })
	fmt.Printf("fn-mail got the second order: %t, the others: %t\n", fn.deliveriesOf(xs[1]) == 1, fn.deliveriesOf(xs[0])+fn.deliveriesOf(xs[2]) > 0)
	f.says(one, xs[:1], nil)
	f.says(all, xs[2:], xs[1:2])
	f.gone(xs[0], xs[2])
}
