package conformance

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
)

// KeyHeader is where a posting says which one it is, so that a ledger enters it once.
const KeyHeader = "Idempotency-Key"

// OutsideChecks run after Checks when a Kit has a Ledger, in order.
var OutsideChecks = []Check{
	{"posts-once", "an event that comes again, also after a crash at the first posting, brings the postings it had with the same " + KeyHeader,
		postsOnce},
	{"dry-run-posts-nothing", "a dry run sends no POST, PUT, PATCH or DELETE", func(ctx context.Context, k *Kit) error {
		k.Ledger.begin(nil)
		_, err := k.send(ctx, k.fresh(), map[string]string{dispatch.DryRunHeader: "true"})
		k.Ledger.settle(ctx)
		if ps := k.Ledger.end(); len(ps) > 0 {
			return fmt.Errorf("the dry run sent %s", ps[0])
		}
		return err
	}},
}

// postsOnce delivers one event three times, and breaks the first delivery off at its
// first posting.
func postsOnce(ctx context.Context, k *Kit) error {
	e := k.fresh()
	first, stop := context.WithCancel(ctx)
	defer stop()
	broken := k.Ledger.begin(stop)
	_, err := k.send(first, e, nil)
	broken()
	if first.Err() != nil && ctx.Err() == nil {
		err = nil // the ledger broke it off
	}
	k.Ledger.settle(ctx)
	for range deliveries - 1 {
		if err != nil {
			break
		}
		k.Ledger.next()
		_, err = k.send(ctx, e, nil)
		k.Ledger.settle(ctx)
	}
	ps := k.Ledger.end()
	if fault := judge(ps); fault != nil {
		return fault
	}
	if err == nil && len(ps) == 0 {
		return errors.New("nothing was posted at all, so there is nothing to compare: the function has to post to the address of -outside, " +
			"and -event sends an event that it posts for")
	}
	return err
}

// deliveries is how often posts-once delivers its event.
const deliveries = 3

// fresh is the event under an id that wasn't used before.
func (k *Kit) fresh() *event.Event {
	e := *k.Event
	e.ID = event.NewID()
	return &e
}

// judge says at which posting a function would have entered something twice, and why.
func judge(ps []posting) error {
	byKey := map[string]posting{}
	// The keys of each posting: all, and those of each delivery.
	keys := map[content]map[string]bool{}
	within := map[content]*[deliveries + 1]map[string]bool{}
	for _, p := range ps {
		if p.key == "" {
			return fmt.Errorf("%s came without an %s", p, KeyHeader)
		}
		if was, ok := byKey[p.key]; !ok {
			byKey[p.key] = p
		} else if was.content != p.content {
			return fmt.Errorf("%s came with the %s %s of posting %d, but with another %s", p, KeyHeader, short(p.key), was.n, was.differs(p.content))
		}
		if keys[p.content] == nil {
			keys[p.content], within[p.content] = map[string]bool{}, &[deliveries + 1]map[string]bool{}
		}
		keys[p.content][p.key] = true
		in := within[p.content]
		if in[p.delivery] == nil {
			in[p.delivery] = map[string]bool{}
		}
		in[p.delivery][p.key] = true
	}
	// Backwards, to name the posting that brought the key too many.
	for _, p := range slices.Backward(ps) {
		most := 0
		for _, in := range within[p.content] {
			most = max(most, len(in))
		}
		if all := len(keys[p.content]); all > most && byKey[p.key].n == p.n {
			return fmt.Errorf("%s was there before under another %s, now it came with %s: %d keys in all, and at most %d within one delivery",
				p, KeyHeader, short(p.key), all, most)
		}
	}
	for _, p := range ps {
		if p.delivery == deliveries && byKey[p.key].n == p.n {
			return fmt.Errorf("%s came with the %s %s, which wasn't there before the last delivery", p, KeyHeader, short(p.key))
		}
	}
	return nil
}

// content is what makes two postings the same one to a ledger.
type content struct {
	method, address string
	body            [sha256.Size]byte
}

func (c content) differs(d content) string {
	var by []string
	if c.method != d.method {
		by = append(by, "method")
	}
	if c.address != d.address {
		by = append(by, "address")
	}
	if c.body != d.body {
		by = append(by, "body")
	}
	return strings.Join(by, " and ")
}

type posting struct {
	content
	key string
	// n counts the postings of a check from 1, and delivery its deliveries.
	n, delivery int
}

func (p posting) String() string {
	return fmt.Sprintf("posting %d (%s %s, in delivery %d)", p.n, p.method, short(p.address), p.delivery)
}

// short is s in quotes, on one line and not longer than one can read.
func short(s string) string {
	const most = 200
	if len(s) > most {
		return fmt.Sprintf("%q...", s[:most])
	}
	return fmt.Sprintf("%q", s)
}

// Ledger plays the service outside that a function posts to.
type Ledger struct {
	srv *http.Server

	mu       sync.Mutex
	postings []posting
	delivery int // 0 while no check looks at the postings
	// cut breaks the delivery off, and broken is closed once it has ended. Both are
	// nil but for a delivery that is to be broken off.
	cut    func()
	broken chan struct{}
	open   int       // requests that it is answering
	last   time.Time // when it last had something to do
}

// NewLedger listens at addr until Close.
func NewLedger(ctx context.Context, addr string) (*Ledger, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	l := &Ledger{}
	l.srv = &http.Server{Handler: http.HandlerFunc(l.answer), ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = l.srv.Serve(ln) }()
	return l, nil
}

// Close stops listening.
func (l *Ledger) Close() error { return l.srv.Close() }

func (l *Ledger) answer(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.open++
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		l.open--
		l.last = time.Now()
		l.mu.Unlock()
	}()
	status := http.StatusOK
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		body := sha256.New()
		if _, err := io.Copy(body, r.Body); err != nil {
			w.WriteHeader(http.StatusBadRequest) // only a part of it came
			return
		}
		l.take(posting{key: strings.Join(r.Header.Values(KeyHeader), ", "),
			content: content{method: r.Method, address: r.RequestURI, body: [sha256.Size]byte(body.Sum(nil))}})
		status = http.StatusCreated
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "{}")
}

// take enters a posting. Where the delivery is to be broken off, it does that first.
func (l *Ledger) take(p posting) {
	l.mu.Lock()
	p.delivery = l.delivery
	cut, broken := l.cut, l.broken
	l.mu.Unlock()
	if cut != nil {
		cut()
		<-broken
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if p.delivery > 0 {
		p.n = len(l.postings) + 1
		l.postings = append(l.postings, p)
	}
}

// begin starts to count postings, as those of delivery 1. With cut, which breaks that
// delivery off, the caller says by the function that begin returns when it has ended.
func (l *Ledger) begin(cut func()) (ended func()) {
	l.settle(context.Background()) // what an earlier check's delivery still sends
	l.mu.Lock()
	defer l.mu.Unlock()
	l.postings, l.delivery, l.cut, l.broken = nil, 1, cut, make(chan struct{})
	broken := l.broken
	return func() { close(broken) }
}

func (l *Ledger) next() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delivery++
	l.cut = nil
}

func (l *Ledger) end() []posting {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delivery, l.cut = 0, nil
	return l.postings
}

// settle waits until the ledger has had nothing to do for a moment, because a function
// can go on posting when its delivery is over.
func (l *Ledger) settle(ctx context.Context) {
	const moment = 100 * time.Millisecond
	from := time.Now()
	for ctx.Err() == nil && time.Since(from) < 10*time.Second {
		l.mu.Lock()
		quiet := l.open == 0 && time.Since(l.last) >= moment
		l.mu.Unlock()
		if quiet && time.Since(from) >= moment {
			return
		}
		time.Sleep(moment / 10)
	}
}

// ReadEvent makes the event in a file the one that the checks send, with every
// attribute and the data as they are there.
func (k *Kit) ReadEvent(file string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var e event.Event
	if err := event.Unmarshal(raw, &e); err != nil {
		return fmt.Errorf("%s isn't an event in CloudEvents' JSON: %w", file, err)
	}
	if err := e.Validate(); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	k.Event, k.raw = &e, raw
	return nil
}

// request is the dispatcher's request for e.
func (k *Kit) request(ctx context.Context, e *event.Event) (*http.Request, error) {
	raw := k.raw
	if raw == nil {
		var err error
		if raw, err = json.Marshal(e); err != nil {
			return nil, err
		}
	}
	req, err := dispatch.BinaryRequest(ctx, k.URL, raw)
	if err == nil && e.ID != k.Event.ID {
		req.Header.Set("ce-id", e.ID)
	}
	return req, err
}
