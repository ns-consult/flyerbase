package statebackup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/faults"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type memStore struct {
	mu   sync.Mutex
	objs map[string][]byte
	fail string // Put of a key that contains it fails
}

func (m *memStore) Put(_ context.Context, key string, body io.Reader, _ int64, _ string) error {
	b, err := io.ReadAll(body)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != "" && strings.Contains(key, m.fail) {
		return errors.New("no space")
	}
	if m.objs == nil {
		m.objs = map[string][]byte{}
	}
	m.objs[key] = b
	return err
}

func (m *memStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}

func (m *memStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func stream(t *testing.T, js jetstream.JetStream, c jetstream.StreamConfig) jetstream.Stream {
	t.Helper()
	s, err := js.CreateStream(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func publish(t *testing.T, js jetstream.JetStream, subj string, body []byte) uint64 {
	t.Helper()
	ack, err := js.Publish(context.Background(), subj, body)
	if err != nil {
		t.Fatal(err)
	}
	return ack.Sequence
}

// contents returns every event of a stream by its sequence.
func contents(t *testing.T, js jetstream.JetStream, name string) map[uint64]string {
	t.Helper()
	ctx := context.Background()
	s, err := js.Stream(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	st := s.CachedInfo().State
	out := map[uint64]string{}
	for seq := st.FirstSeq; seq <= st.LastSeq; seq++ {
		m, err := s.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[seq] = fmt.Sprintf("%s %v %x", m.Subject, m.Header, m.Data)
	}
	if uint64(len(out)) != st.Msgs {
		t.Fatalf("%s: read %d of %d events", name, len(out), st.Msgs)
	}
	return out
}

func same(a, b map[uint64]string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(slices.Collect(func(yield func(uint64) bool) {
		for k := range a {
			if !yield(k) {
				return
			}
		}
	}), func(k uint64) bool { return a[k] != b[k] })
}

// sameLeader gives a consumer the leader that its stream has. A copy comes from
// the stream's leader, and one that only follows the consumer learns of an ack
// a moment after the client does.
func sameLeader(t *testing.T, js jetstream.JetStream, stream, consumer string) {
	t.Helper()
	ctx := context.Background()
	for range 100 {
		s, err := js.Stream(ctx, stream)
		if err != nil {
			t.Fatal(err)
		}
		c, err := s.Consumer(ctx, consumer)
		if err != nil {
			t.Fatal(err)
		}
		want := s.CachedInfo().Cluster.Leader
		if want != "" && c.CachedInfo().Cluster.Leader == want {
			return
		}
		_, _ = js.Conn().Request("$JS.API.CONSUMER.LEADER.STEPDOWN."+stream+"."+consumer,
			fmt.Appendf(nil, `{"placement": {"preferred": %q}}`, want), 5*time.Second)
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%s and its consumer %s have different leaders", stream, consumer)
}

func TestCopyAndRestore(t *testing.T) {
	for _, servers := range []int{1, 3} {
		t.Run(fmt.Sprint(servers), func(t *testing.T) {
			defer func(n int) { partSize = n }(partSize)
			partSize = 300 << 10
			_, js := testenv.NATS(t)
			if servers > 1 {
				c := faults.NewCluster(t, servers)
				_, js = c.Connect(t)
			}
			ctx := context.Background()
			stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}, Replicas: servers})
			// Bytes that don't compress, so that there are many chunks and parts.
			noise := rand.NewChaCha8([32]byte{1})
			for i := range 40 {
				b := make([]byte, 50<<10)
				_, _ = noise.Read(b)
				publish(t, js, fmt.Sprintf("fb.p.e.auth.user.u%d", i), b)
			}
			s, err := js.Stream(ctx, "FB_P_E_AUTH")
			if err != nil {
				t.Fatal(err)
			}
			for _, seq := range []uint64{1, 7, 8} {
				if err := s.SecureDeleteMsg(ctx, seq); err != nil {
					t.Fatal(err)
				}
			}
			cons, err := s.CreateConsumer(ctx, jetstream.ConsumerConfig{Durable: "reader", AckPolicy: jetstream.AckExplicitPolicy, FilterSubject: "fb.p.e.auth.>"})
			if err != nil {
				t.Fatal(err)
			}
			if servers > 1 {
				sameLeader(t, js, "FB_P_E_AUTH", "reader")
			}
			b, err := cons.Fetch(5)
			if err != nil {
				t.Fatal(err)
			}
			for m := range b.Messages() {
				if err := m.DoubleAck(ctx); err != nil {
					t.Fatal(err)
				}
			}
			kv, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "FB_P_E_ROLLOUTS", History: 4, Replicas: servers})
			if err != nil {
				t.Fatal(err)
			}
			for i := range 6 {
				if _, err := kv.PutString(ctx, "pointer.a", fmt.Sprint(i)); err != nil {
					t.Fatal(err)
				}
			}
			names := []string{"FB_P_E_AUTH", "KV_FB_P_E_ROLLOUTS"}
			want := map[string]map[uint64]string{}
			for _, n := range names {
				want[n] = contents(t, js, n)
			}

			st := &memStore{}
			w := &Worker{Env: Env{JS: js, Project: "p", Env: "e", Store: st}}
			if n, err := w.Once(ctx); n != 2 || err != nil {
				t.Fatalf("copied %d: %v", n, err)
			}
			for _, n := range names {
				if err := js.DeleteStream(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
			// A service came up first and made its stream anew.
			stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}, Replicas: servers})

			ms, err := w.Latest(ctx, time.Time{})
			if err != nil || len(ms) != 2 {
				t.Fatalf("%d copies: %v", len(ms), err)
			}
			if ms[0].Parts < 5 {
				t.Errorf("only %d parts", ms[0].Parts)
			}
			for _, m := range ms {
				if err := w.Restore(ctx, m, RestoreOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			for _, n := range names {
				if !same(want[n], contents(t, js, n)) {
					t.Errorf("%s came back different", n)
				}
			}
			s, err = js.Stream(ctx, "FB_P_E_AUTH")
			if err != nil {
				t.Fatal(err)
			}
			if got := s.CachedInfo().Config.Replicas; got != servers {
				t.Errorf("%d replicas", got)
			}
			if cons, err = s.Consumer(ctx, "reader"); err != nil {
				t.Fatal(err)
			}
			m, err := cons.Next(jetstream.FetchMaxWait(5 * time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if md, _ := m.Metadata(); md.Sequence.Stream != 9 { // 2 to 6 were acknowledged, 7 and 8 deleted
				t.Errorf("the consumer goes on at %d, want 9", md.Sequence.Stream)
			}
			if err := w.Restore(ctx, ms[0], RestoreOptions{}); err != nil {
				t.Errorf("a second run: %v", err)
			}
			if seq := publish(t, js, "fb.p.e.auth.user.new", []byte("x")); seq != 41 {
				t.Errorf("the next event got %d, want 41", seq)
			}
			// It holds events now.
			if err := w.Restore(ctx, ms[0], RestoreOptions{}); !errors.Is(err, ErrNotEmpty) {
				t.Errorf("restore over events: %v", err)
			}
			if err := w.Restore(ctx, ms[0], RestoreOptions{Replace: true, Replicas: 1}); err != nil {
				t.Fatal(err)
			}
			if s, err = js.Stream(ctx, "FB_P_E_AUTH"); err != nil || s.CachedInfo().Config.Replicas != 1 {
				t.Errorf("replicas not changed: %v", err)
			}
			if !same(want["FB_P_E_AUTH"], contents(t, js, "FB_P_E_AUTH")) {
				t.Error("came back different the second time")
			}
		})
	}
}

func TestWhichStreams(t *testing.T) {
	_, js := testenv.NATS(t)
	for name, subj := range map[string]string{
		"FB_P_E_DB_DEFAULT": "fb.p.e.db.default.>",
		"FB_P_E_DLQ":        "fb.p.e.dlq.>",
		"FB_P_E_CONFIG":     "fb.p.e.config.*",
		"FB_P_E_NEWTHING":   "fb.p.e.newthing.>",
		"FB_P_E_X_AUTH":     "fb.p.e-x.auth.>", // environment e-x
		"FB_Q_E_AUTH":       "fb.q.e.auth.>",
		"OTHER":             "other",
	} {
		stream(t, js, jetstream.StreamConfig{Name: name, Subjects: []string{subj}})
	}
	// The model gateway writes the names as they are given.
	for _, b := range []string{"FB_P_E_RUNS", "FB_p_e_SWARMRUNS", "FB_p_e_BUDGETS", "FB_P_E_HIBERNATE", "FB_P_E_X_ROLLOUTS", "FIRESTORE_TXNS"} {
		if _, err := js.CreateKeyValue(context.Background(), jetstream.KeyValueConfig{Bucket: b}); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []string{"FB_P_E_SITES", "FB_P_E_FILES", "FB_Q_E_FILES"} {
		if _, err := js.CreateObjectStore(context.Background(), jetstream.ObjectStoreConfig{Bucket: b}); err != nil {
			t.Fatal(err)
		}
	}
	state := []string{"FB_P_E_CONFIG", "FB_P_E_NEWTHING", "KV_FB_P_E_RUNS", "KV_FB_p_e_SWARMRUNS"}
	for whole, want := range map[bool][]string{false: state, true: {"FB_P_E_CONFIG", "FB_P_E_DB_DEFAULT", "FB_P_E_NEWTHING", "KV_FB_P_E_RUNS",
		"KV_FB_p_e_SWARMRUNS", "OBJ_FB_P_E_FILES", "OBJ_FB_P_E_SITES"}} {
		got, err := Env{JS: js, Project: "p", Env: "e", whole: whole}.streams(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, i := range got {
			names = append(names, i.Config.Name)
		}
		if !slices.Equal(names, want) {
			t.Errorf("whole %t: got %v, want %v", whole, names, want)
		}
	}
}

func TestCopiesOnlyWhatChanged(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	s := stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}, Metadata: map[string]string{"a": "b"}})
	stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_CONFIG", Subjects: []string{"fb.p.e.config.*"}})
	st := &memStore{}
	env := Env{JS: js, Project: "p", Env: "e", Store: st}
	w := &Worker{Env: env}
	once := func(w *Worker, want int, when string) {
		t.Helper()
		if n, err := w.Once(ctx); err != nil || n != want {
			t.Fatalf("%s: copied %d, want %d: %v", when, n, want, err)
		}
	}
	for range 3 {
		publish(t, js, "fb.p.e.auth.user.a", []byte("1"))
	}
	once(w, 2, "first")
	once(w, 0, "nothing new")
	once(&Worker{Env: env}, 0, "nothing new, after a restart")
	publish(t, js, "fb.p.e.auth.user.a", []byte("2"))
	once(w, 1, "an event")
	if err := s.SecureDeleteMsg(ctx, 2); err != nil {
		t.Fatal(err)
	}
	once(w, 1, "an erased event")

	// A failed copy is no copy, and doesn't stop the other stream's.
	publish(t, js, "fb.p.e.auth.user.a", []byte("3"))
	publish(t, js, "fb.p.e.config.web", []byte("3"))
	st.fail = "FB_P_E_AUTH/"
	if n, err := w.Once(ctx); err == nil || n != 1 {
		t.Fatalf("copied %d: %v", n, err)
	}
	st.fail = "manifest.json"
	if n, err := w.Once(ctx); err == nil || n != 0 {
		t.Fatalf("copied %d: %v", n, err)
	}
	st.fail = ""
	ms, err := env.Latest(ctx, time.Time{})
	if err != nil || len(ms) != 2 || ms[0].Seen.Last != 4 || ms[1].Seen.Last != 1 {
		t.Fatalf("latest %+v: %v", ms, err)
	}
	once(w, 1, "after the failure")

	// NATS lost everything, and a service made the stream again.
	if err := js.DeleteStream(ctx, "FB_P_E_AUTH"); err != nil {
		t.Fatal(err)
	}
	stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}})
	publish(t, js, "fb.p.e.auth.user.a", []byte("after"))
	for _, w := range []*Worker{w, {Env: env}} {
		if n, err := w.Once(ctx); err == nil || n != 0 || !strings.Contains(err.Error(), "state restore") {
			t.Fatalf("a lost stream: copied %d: %v", n, err)
		}
	}
}

func TestLatestBefore(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx := context.Background()
	stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}})
	w := &Worker{Env: Env{JS: js, Project: "p", Env: "e", Store: &memStore{}}}
	var times []time.Time
	for range 3 {
		publish(t, js, "fb.p.e.auth.user.a", []byte("1"))
		if _, err := w.Once(ctx); err != nil {
			t.Fatal(err)
		}
		times = append(times, time.Now())
		time.Sleep(5 * time.Millisecond)
	}
	for i, at := range times {
		ms, err := w.Latest(ctx, at)
		if err != nil || len(ms) != 1 || ms[0].Seen.Last != uint64(i+1) {
			t.Errorf("at %d: %+v %v", i, ms, err)
		}
	}
	if ms, err := w.Latest(ctx, times[0].Add(-time.Hour)); err != nil || len(ms) != 0 {
		t.Errorf("before the first: %+v %v", ms, err)
	}
}

func TestExpired(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	c := func(stream string, ago time.Duration, finished bool) entry {
		return entry{stream: stream, time: now.Add(-ago), dir: fmt.Sprintf("%s-%s-%v", stream, ago, finished), finished: finished}
	}
	const day = 24 * time.Hour
	all := []entry{
		c("A", 60*day, true),                     // replaced 59 days ago
		c("A", 59*day, true),                     // replaced 6 days ago, so it stays
		c("A", 6*day, true),                      // the same day has a later one
		c("A", 6*day-time.Hour, true),            // that day's last
		c("A", 5*day, false),                     // abandoned
		c("A", 23*time.Hour, true),               // the same hour has a later one
		c("A", 23*time.Hour-9*time.Minute, true), // that hour's last
		c("A", 22*time.Hour, true),               // its hour's only one
		c("A", time.Minute, false),               // being written
		c("B", 90*day, true),                     // the only one of its stream
		c("C", 90*day, true),                     // the newest that is finished
		c("C", 80*day, false),                    // abandoned
		c("D", 8*day, true),                      // replaced 7 days and an hour ago
		c("D", 7*day+time.Hour, true),            // replaced just now
		c("D", 30*time.Second, true),             // newest
		c("E", 30*time.Minute, true),             // the last hour's all stay
		c("E", 25*time.Minute, true),
		c("E", 20*time.Minute, true),
	}
	want := []int{0, 2, 4, 5, 11, 12}
	var got []int
	for _, x := range expired(all, 7*day, now) {
		got = append(got, slices.IndexFunc(all, func(e entry) bool { return e.dir == x.dir }))
	}
	if !slices.Equal(got, want) {
		t.Errorf("deletes %v, want %v", got, want)
	}
}

func TestPrune(t *testing.T) {
	st := &memStore{objs: map[string][]byte{}}
	w := &Worker{Env: Env{Store: st}}
	old, fresh := time.Now().Add(-20*24*time.Hour).UTC().Format(stamp), time.Now().Add(-9*24*time.Hour).UTC().Format(stamp)
	newest := time.Now().UTC().Format(stamp)
	for _, d := range []string{old, fresh, newest} {
		for _, f := range []string{"part-000001", "part-000002", "manifest.json"} {
			st.objs["state/S/"+d+"/"+f] = []byte("{}")
		}
	}
	st.objs["state/S/readme"] = nil
	st.objs["log/S/x"] = nil
	if err := w.prune(context.Background(), DefaultKeep); err != nil {
		t.Fatal(err)
	}
	if len(st.objs) != 8 || slices.ContainsFunc(slices.Collect(func(y func(string) bool) {
		for k := range st.objs {
			if !y(k) {
				return
			}
		}
	}), func(k string) bool { return strings.Contains(k, old) }) {
		t.Errorf("left: %v", st.objs)
	}
}

// A copy with a part missing or cut short leaves no half a stream.
func TestRestoreDamaged(t *testing.T) {
	defer func(n int) { partSize = n }(partSize)
	partSize = 200 << 10
	_, js := testenv.NATS(t)
	ctx := context.Background()
	stream(t, js, jetstream.StreamConfig{Name: "FB_P_E_AUTH", Subjects: []string{"fb.p.e.auth.>"}})
	b := make([]byte, 100<<10)
	noise := rand.NewChaCha8([32]byte{2})
	for range 10 {
		_, _ = noise.Read(b)
		publish(t, js, "fb.p.e.auth.user.a", b)
	}
	st := &memStore{}
	w := &Worker{Env: Env{JS: js, Project: "p", Env: "e", Store: st}}
	if _, err := w.Once(ctx); err != nil {
		t.Fatal(err)
	}
	ms, err := w.Latest(ctx, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	m := ms[0]
	good := bytes.Clone(st.objs[m.part(2)])

	delete(st.objs, m.part(1))
	if err := w.Restore(ctx, m, RestoreOptions{Replace: true}); err == nil {
		t.Fatal("restored without its first part")
	}
	if n := len(contents(t, js, "FB_P_E_AUTH")); n != 10 {
		t.Fatalf("the stream was touched: %d events", n)
	}
	st.objs[m.part(1)] = good // wrong bytes
	if err := w.Restore(ctx, m, RestoreOptions{Replace: true}); err == nil {
		t.Fatal("restored from wrong bytes")
	}
	if s, err := js.Stream(ctx, "FB_P_E_AUTH"); err == nil && s.CachedInfo().State.Msgs > 0 {
		t.Errorf("half a stream: %+v", s.CachedInfo().State)
	}
}
