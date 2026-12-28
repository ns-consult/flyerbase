package flyerbase_test

import (
	"bytes"
	"context"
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
	"math"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// enqueueWord makes up a word, another one at each call.
func enqueueWord(begin string) string {
	b := []byte(begin)
	for range 6 + rand.IntN(5) {
		b = append(b, "abcdefghijkmnopqrstuvwxyz"[rand.IntN(25)])
	}
	return string(b)
}

type enqueueAsked struct {
	path, auth, kind, cookie string
	raw                      []byte
	task                     tasks.Request
}

// fields are the names in the body, in order, and with those that say nothing, such as an empty id.
func (a enqueueAsked) fields() []string {
	var body map[string]json.RawMessage
	_ = json.Unmarshal(a.raw, &body)
	return slices.Sorted(maps.Keys(body))
}

// enqueueContext marks the context of a test's call.
type enqueueContext struct{}

// enqueueFront takes the requests of a client, keeps them, and has next answer.
type enqueueFront struct {
	*httptest.Server
	db     *flyerbase.Client
	token  string
	mu     sync.Mutex
	asked  []enqueueAsked
	tokens int
}

func newEnqueueFront(t *testing.T, token string, next http.Handler) *enqueueFront {
	t.Helper()
	f := &enqueueFront{token: token}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		one := enqueueAsked{path: r.Method + " " + r.URL.EscapedPath(), auth: r.Header.Get("Authorization"), kind: r.Header.Get("Content-Type"), cookie: r.Header.Get("Cookie"), raw: raw}
		if r.URL.RawQuery != "" {
			one.path += "?" + r.URL.RawQuery
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&one.task); err != nil && r.Method == http.MethodPost {
			t.Errorf("the API doesn't take the body %.300q: %v", raw, err)
		}
		f.mu.Lock()
		f.asked = append(f.asked, one)
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(f.Close)
	f.db = flyerbase.New(f.URL, func(context.Context) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokens++
		return f.token, nil
	})
	return f
}

// take gives the requests since the last call.
func (f *enqueueFront) take() []enqueueAsked {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.asked
	f.asked = nil
	return out
}

// enqueueTokens takes a token that is somebody's name: a service's or a user's.
type enqueueTokens struct{}

func (enqueueTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	kind, name, ok := strings.Cut(token, "-")
	if !ok {
		return nil, errors.New("no such token")
	}
	return json.Marshal(caller.Claims{Sub: name, Kind: kind})
}

// newEnqueueAPI is the API itself with its rules, in front of a NATS server of the test's own.
func newEnqueueAPI(t *testing.T) (*enqueueFront, tasks.Env) {
	t.Helper()
	_, js := testenv.NATS(t)
	env := tasks.Env{JS: js, Project: enqueueWord("p"), Env: "dev"}
	if err := env.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(filepath.Join("..", "..", "..", "internal", "tasks", "testdata", "ruleset"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&tasks.API{Env: env, Rules: rules.New(rs), Source: "//test/tasks", Verifier: enqueueTokens{}}).Register(mux)
	return newEnqueueFront(t, "workload-resizer", mux), env
}

// enqueueStored gives the messages of the stream, those that wait and those that are planned.
func enqueueStored(t *testing.T, env tasks.Env) []*jetstream.RawStreamMsg {
	t.Helper()
	s, err := env.JS.Stream(t.Context(), env.Stream())
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var all []*jetstream.RawStreamMsg
	for n := info.State.FirstSeq; n <= info.State.LastSeq; n++ {
		if m, err := s.GetMsg(t.Context(), n); err == nil {
			all = append(all, m)
		}
	}
	return all
}

type enqueueEvent struct {
	ID     string
	AuthID string `json:"authid"`
	Data   json.RawMessage
}

func enqueueEventOf(t *testing.T, m *jetstream.RawStreamMsg) (e enqueueEvent) {
	t.Helper()
	if err := json.Unmarshal(m.Data, &e); err != nil {
		t.Fatalf("%s: %v", m.Data, err)
	}
	return e
}

// enqueueExact reads JSON with every number as it is written.
func enqueueExact(t *testing.T, raw []byte) (v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Errorf("%.300q isn't JSON: %v", raw, err)
	}
	return v
}

// What a program gives arrives in the queue as it is, through the API itself.
func TestEnqueueTaskData(t *testing.T) {
	f, env := newEnqueueAPI(t)
	digits := strconv.Itoa(1+rand.IntN(9)) + strconv.FormatInt(1e17+rand.Int64N(9e17), 10) + strconv.FormatInt(1e17+rand.Int64N(9e17), 10)
	big1, _ := new(big.Int).SetString(digits, 10)
	word := enqueueWord("w")
	type photo struct {
		Path string   `json:"photo"`
		N    int64    `json:"n"`
		Big  *big.Int `json:"big"`
		None string   `json:"none,omitempty"`
		here int
	}
	for i, c := range []struct {
		data any
		json string
	}{
		{map[string]string{"photo": word}, `{"photo": "` + word + `"}`},
		{photo{Path: word, N: 9007199254740993, Big: big1, here: 1}, `{"photo": "` + word + `", "n": 9007199254740993, "big": ` + digits + `}`},
		{&photo{Path: "<b>&\"\\\u2028é😀"}, `{"photo": "<b>&\"\\\u2028é😀", "n": 0, "big": null}`},
		{json.RawMessage(` {"a": [` + digits + `, 1.50, 1e400, {"b": null}], "a b": {}} `), `{"a": [` + digits + `, 1.50, 1e400, {"b": null}], "a b": {}}`},
		{json.Number(digits), digits},
		{[]any{1, "x", nil, true}, `[1, "x", null, true]`},
		{word, `"` + word + `"`},
		{"", `""`},
		{0, `0`},
		{false, `false`},
		{int64(-9223372036854775808), `-9223372036854775808`},
		{map[string]any{}, `{}`},
		{[]int{}, `[]`},
		{[]byte("\x00\xffa"), `"AP9h"`},
		{time.Date(2026, 5, 6, 7, 8, 9, 123456789, time.UTC), `"2026-05-06T07:08:09.123456789Z"`},
		{strings.Repeat("x", 500000), `"` + strings.Repeat("x", 500000) + `"`},
	} {
		queue, id := enqueueWord("q")+"_-9", enqueueWord("id")
		switch i { // whatever the API takes: a digit first, one character and 100
		case 1:
			queue = strconv.Itoa(rand.IntN(10)) + "-" + queue
		case 2:
			queue = string(queue[1])
		case 3:
			queue = strings.Repeat("7", 100)
		case 4:
			queue = strconv.Itoa(rand.IntN(10))
		}
		if i%2 == 0 {
			id = ""
		}
		r, err := f.db.Enqueue(t.Context(), queue, flyerbase.Task{ID: id, Data: c.data})
		if err != nil {
			t.Fatalf("%.100s: %v", c.json, err)
		}
		if r.ID == "" || id != "" && r.ID != id || !r.At.IsZero() || r.Duplicate {
			t.Errorf("a new task with the id %q: the answer is %+v, want its id, no time and no duplicate", id, r)
		}
		asked := f.take()
		if len(asked) != 1 || asked[0].path != "POST /v1/queues/"+queue+"/tasks" || asked[0].auth != "Bearer "+f.token {
			t.Fatalf("the client asks %d times, %+v, want once for the queue %s", len(asked), asked, queue)
		}
		if q := asked[0].task; q.ID != id || !q.ScheduleTime.IsZero() || q.ScheduleDelaySeconds != 0 {
			t.Errorf("the client sends the id %q, the time %v and the delay %v, want %q and neither", q.ID, q.ScheduleTime, q.ScheduleDelaySeconds, id)
		}
		fields := []string{"data"}
		if id != "" {
			fields = append(fields, "id")
		}
		if got := asked[0].fields(); !slices.Equal(got, fields) || asked[0].kind != "application/json" {
			t.Errorf("the client sends %q as %q, want only what the task sets, %q, as application/json", got, asked[0].kind, fields)
		}
		all := enqueueStored(t, env)
		if len(all) != i+1 {
			t.Fatalf("%d tasks are in the queues, want %d", len(all), i+1)
		}
		e := enqueueEventOf(t, all[i])
		if all[i].Subject != env.QueueSubject(queue) || e.ID != r.ID || e.AuthID != "resizer" {
			t.Errorf("the task is at %s with the id %q, by %q, want %s, %q and resizer", all[i].Subject, e.ID, e.AuthID, env.QueueSubject(queue), r.ID)
		}
		if !reflect.DeepEqual(enqueueExact(t, e.Data), enqueueExact(t, []byte(c.json))) {
			t.Errorf("the function gets %.300s, want %.300s", e.Data, c.json)
		}
	}
}

// A task with an id that is there already isn't added, and the answer says so. The id has any characters.
func TestEnqueueTaskTwice(t *testing.T) {
	f, env := newEnqueueAPI(t)
	for _, id := range []string{enqueueWord("photo-"), enqueueWord(`a b/%2F?#&"<é😀>.*`), strings.Repeat("ä", 250)} {
		q1, q2 := enqueueWord("q"), enqueueWord("r")
		before := len(enqueueStored(t, env))
		for i, queue := range []string{q1, q1, q2, q1} {
			r, err := f.db.Enqueue(t.Context(), queue, flyerbase.Task{ID: id, Data: i})
			if err != nil {
				t.Fatalf("%q: %v", id, err)
			}
			if again := i == 1 || i == 3; r.ID != id || r.Duplicate != again || !r.At.IsZero() {
				t.Errorf("%q, time %d: %+v, want the id, and a duplicate: %v", id, i+1, r, again)
			}
		}
		if all := enqueueStored(t, env); len(all) != before+2 || string(enqueueEventOf(t, all[before]).Data) != "0" || enqueueEventOf(t, all[before]).ID != id {
			t.Errorf("%q: %d tasks were added, want one in each queue, the first ones", id, len(all)-before)
		}
	}
	// Also one that waits. The answer has its time again.
	at, due := time.Now().Add(time.Duration(2+rand.IntN(700))*time.Hour), time.Time{}
	for i := range 2 {
		r, err := f.db.Enqueue(t.Context(), "later", flyerbase.Task{ID: "one", Data: i, At: at})
		if err != nil || r.ID != "one" || r.Duplicate != (i == 1) || r.At.Before(at) || r.At.After(at.Add(time.Second)) || i == 1 && !r.At.Equal(due) {
			t.Fatalf("a task that waits, time %d: %+v, %v, want it at %v or in the second after, both times the same, and a duplicate: %v", i+1, r, err, at, i == 1)
		}
		due = r.At
	}
	// Without an id, each is a task of its own.
	a, errA := f.db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1})
	b, errB := f.db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1})
	if errA != nil || errB != nil || a.ID == b.ID || b.Duplicate {
		t.Errorf("two tasks without an id: %+v and %+v, %v, %v", a, b, errA, errB)
	}
}

// A task waits until a time or for a while, and the answer says when it is due.
func TestEnqueueTaskLater(t *testing.T) {
	f, env := newEnqueueAPI(t)
	const day = 24 * time.Hour
	zone := time.FixedZone("", -(3*3600 + 30*60))
	for what, task := range map[string]flyerbase.Task{
		"at a time":                    {At: time.Now().Add(time.Duration(60+rand.IntN(100000)) * time.Second)},
		"at a time in another zone":    {At: time.Now().Add(time.Hour + 123456789).In(zone)},
		"at a time almost 30 days off": {At: time.Now().Add(30*day - time.Minute)},
		"after a while":                {Delay: time.Duration(60+rand.IntN(100000)) * time.Second},
		"after a while with a part":    {Delay: 90*time.Second + 250*time.Millisecond},
		"after 30 days":                {Delay: 30 * day},
	} {
		queue, id := enqueueWord("q"), enqueueWord("id")
		data := map[string]any{"what": what, "list": []any{"a", 1.5}}
		task.ID, task.Data = id, data
		before := len(enqueueStored(t, env))
		from := time.Now()
		r, err := f.db.Enqueue(t.Context(), queue, task)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		to := time.Now()
		if !reflect.DeepEqual(data, map[string]any{"what": what, "list": []any{"a", 1.5}}) {
			t.Errorf("%s: Enqueue changes the task's data to %v", what, data)
		}
		asked := f.take()
		if len(asked) != 1 {
			t.Fatalf("%s: the client asks %d times, want once", what, len(asked))
		}
		if q := asked[0].task; !q.ScheduleTime.Equal(task.At) || time.Duration(q.ScheduleDelaySeconds*1e9+0.5) != task.Delay {
			t.Errorf("%s: the client sends the time %v and the delay %v, want %v and %v", what, q.ScheduleTime, q.ScheduleDelaySeconds, task.At, task.Delay)
		}
		fields := []string{"data", "id", "scheduleTime"}
		if task.At.IsZero() {
			fields[2] = "scheduleDelaySeconds"
		}
		if got := asked[0].fields(); !slices.Equal(got, fields) {
			t.Errorf("%s: the client sends %q, want only what the task sets, %q", what, got, fields)
		}
		early, late := task.At, task.At
		if task.At.IsZero() {
			early, late = from.Add(task.Delay), to.Add(task.Delay)
		}
		if r.ID != id || r.Duplicate || r.At.Before(early) || r.At.After(late.Add(time.Second)) {
			t.Errorf("%s: %+v, want it due between %v and a second after %v", what, r, early, late)
		}
		all := enqueueStored(t, env)
		if len(all) != before+1 || !strings.Contains(all[before].Subject, ".delay."+queue+".") {
			t.Fatalf("%s: %d tasks are there, the last at %s, want one more, planned", what, len(all), all[len(all)-1].Subject)
		}
		if got := all[before].Header.Get("Nats-Schedule"); got != "@at "+r.At.UTC().Format(time.RFC3339) {
			t.Errorf("%s: the task is planned %s, and the answer says %v", what, got, r.At)
		}
	}
	// A short delay isn't rounded away, and a time that has passed is at once.
	for _, ms := range []int{1500, 100 + rand.IntN(900)} {
		r, err := f.db.Enqueue(t.Context(), "soon", flyerbase.Task{Data: 1, Delay: time.Duration(ms) * time.Millisecond})
		if sent := f.take()[0].task.ScheduleDelaySeconds; err != nil || r.At.IsZero() || math.Abs(sent-float64(ms)/1000) > 1e-9 {
			t.Errorf("after %d ms: %+v, %v, and the client sends %v seconds", ms, r, err, sent)
		}
	}
	past := time.Now().Add(-time.Duration(1+rand.IntN(1e6)) * time.Second)
	r, err := f.db.Enqueue(t.Context(), "past", flyerbase.Task{Data: 1, At: past})
	if err != nil || !r.At.IsZero() || !f.take()[0].task.ScheduleTime.Equal(past) {
		t.Errorf("a time that has passed: %+v, %v, want it at once", r, err)
	}
}

// What makes no sense is refused before anything is sent, and before a token is asked for.
func TestEnqueueTaskRefuses(t *testing.T) {
	f, env := newEnqueueAPI(t)
	const month = 30 * 24 * time.Hour
	soon := time.Now().Add(time.Hour)
	for what, c := range map[string]struct {
		queue string
		task  flyerbase.Task
	}{
		"no queue":                     {"", flyerbase.Task{Data: 1}},
		"nothing at all":               {"q", flyerbase.Task{}},
		"no data":                      {"q", flyerbase.Task{ID: "a", Delay: time.Second}},
		"a time and a delay":           {"q", flyerbase.Task{Data: 1, At: soon, Delay: time.Second}},
		"a time that passed, a delay":  {"q", flyerbase.Task{Data: 1, At: soon.Add(-2 * time.Hour), Delay: time.Nanosecond}},
		"a delay below zero":           {"q", flyerbase.Task{Data: 1, Delay: -1}},
		"a time and a delay below 0":   {"q", flyerbase.Task{Data: 1, At: soon, Delay: -time.Hour}},
		"a delay over 30 days":         {"q", flyerbase.Task{Data: 1, Delay: month + 1}},
		"a delay of years":             {"q", flyerbase.Task{Data: 1, Delay: 1<<63 - 1}},
		"a time over 30 days ahead":    {"q", flyerbase.Task{Data: 1, At: time.Now().Add(month + time.Minute)}},
		"a time in 1000 years":         {"q", flyerbase.Task{Data: 1, At: time.Now().AddDate(1000, 0, 0)}},
		"a time in a year of 5 digits": {"q", flyerbase.Task{Data: 1, At: time.Date(12026, 1, 1, 0, 0, 0, 0, time.UTC)}},
		"an id that isn't UTF-8":       {"q", flyerbase.Task{Data: 1, ID: "a\xffb"}},
		"data that is no JSON":         {"q", flyerbase.Task{Data: map[string]any{"f": func() {}}}},
		"raw data that is no JSON":     {"q", flyerbase.Task{Data: json.RawMessage(`{"a":`)}},
	} {
		r, err := f.db.Enqueue(t.Context(), c.queue, c.task)
		if fe := (*flyerbase.Error)(nil); err == nil || r != nil || errors.As(err, &fe) || !strings.HasPrefix(err.Error(), "flyerbase: ") {
			t.Errorf("%s: %v, %v, want an error of the SDK's own", what, r, err)
		}
	}
	if asked := f.take(); len(asked) > 0 || f.tokens > 0 {
		t.Errorf("the client sends %v, and asks for %d tokens, want neither", asked, f.tokens)
	}
	if _, err := f.db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1}); err != nil || len(enqueueStored(t, env)) != 1 {
		t.Errorf("a task that is right: %v", err)
	}
}

// What the rules or the API refuse arrives as an *Error, and a queue's name never leads elsewhere.
func TestEnqueueTaskErrors(t *testing.T) {
	f, env := newEnqueueAPI(t)
	want := func(what string, status int, is error, says, queue string, task flyerbase.Task) {
		t.Helper()
		r, err := f.db.Enqueue(t.Context(), queue, task)
		if fe := (*flyerbase.Error)(nil); r != nil || !errors.As(err, &fe) || fe.Status != status || !strings.Contains(fe.Message, says) || is != nil && !errors.Is(err, is) {
			t.Errorf("%s: %v, %v, want an *Error with %d that says %q", what, r, err, status, says)
		}
		if n := len(f.take()); n != 1 {
			t.Errorf("%s: the client asks %d times, want once", what, n)
		}
	}
	want("an id of 501 bytes", 400, nil, "500 bytes", "q", flyerbase.Task{Data: 1, ID: strings.Repeat("x", 501)})
	f.token = "user-alice"
	want("a queue that the rules close", 403, flyerbase.ErrPermissionDenied, "permission denied", "thumbnails", flyerbase.Task{Data: 1})
	f.token = "bad"
	want("a bad token", 401, flyerbase.ErrUnauthenticated, "token", "thumbnails", flyerbase.Task{Data: 1})
	f.token = ""
	want("nobody", 403, flyerbase.ErrPermissionDenied, "permission denied", "thumbnails", flyerbase.Task{Data: 1})
	f.token = "workload-resizer"
	// Such a name may be refused by the API or before.
	for _, queue := range []string{"Upper", "a b", "a/b", "../x", "..", ".", "a/../b", "q/tasks?x=", "q?x", "q#x", "%71", "a%2Fb", "q/", "/q", "é", "q\n", strings.Repeat("q", 101)} {
		if r, err := f.db.Enqueue(t.Context(), queue, flyerbase.Task{Data: 1}); err == nil || r != nil {
			t.Errorf("the queue %q: %+v, %v, want an error", queue, r, err)
		}
		for _, one := range f.take() {
			if want := "POST /v1/queues/" + url.PathEscape(queue) + "/tasks"; one.path != want {
				t.Errorf("the queue %q: the client asks %s, want %s or nothing", queue, one.path, want)
			}
			if queue == "." || queue == ".." { // proxies take these out of a path
				t.Errorf("the queue %q: the client asks %s, which is another path", queue, one.path)
			}
		}
	}
	if n := len(enqueueStored(t, env)); n != 0 {
		t.Errorf("%d tasks were added, want none", n)
	}
}

// A task goes out once, whatever happens to its answer.
func TestEnqueueTaskOnce(t *testing.T) {
	var answer atomic.Value // the http.HandlerFunc that answers from now on
	f := newEnqueueFront(t, "t", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { answer.Load().(http.HandlerFunc)(w, r) }))
	say := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "0")
			if status/100 == 3 {
				w.Header().Set("Location", "/v1/queues/other/tasks")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for what, c := range map[string]struct {
		answer http.HandlerFunc
		status int // of an *Error, or 0
	}{
		"the connection breaks": {func(w http.ResponseWriter, _ *http.Request) {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.Close()
			}
		}, 0},
		"the answer breaks off":    {say(201, `{"id": "a"`), 0},
		"the answer is empty":      {say(201, ``), 0},
		"the answer has no id":     {say(200, `{}`), 0},
		"the answer is a web page": {say(200, `<html>`), 0},
		"a redirect with 307":      {say(307, ``), 307},
		"a redirect with 302":      {say(302, ``), 302},
		"too many":                 {say(429, `{"error": "slow down"}`), 429},
		"the API has trouble":      {say(500, `{"error": "internal error"}`), 500},
		"the API is away":          {say(503, ``), 503},
	} {
		for _, id := range []string{"", "photo-42"} {
			// The first one leaves an open connection, on which Go sends some requests again.
			answer.Store(say(201, `{"id": "first", "more": 1}`))
			if r, err := f.db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1, ID: id}); err != nil || r.ID != "first" {
				t.Fatalf("%+v, %v, want what the API says", r, err)
			}
			f.take()
			answer.Store(c.answer)
			r, err := f.db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1, ID: id})
			fe := (*flyerbase.Error)(nil)
			if r != nil || err == nil || errors.As(err, &fe) != (c.status != 0) || c.status != 0 && fe.Status != c.status {
				t.Errorf("%s: %v, %v, want an error, with the status %d", what, r, err, c.status)
			}
			if c.status == 429 && fe != nil && fe.Message != "slow down" {
				t.Errorf("%s: the message is %q, want the API's", what, fe.Message)
			}
			if asked := f.take(); len(asked) != 1 {
				t.Errorf("%s: the client asks %d times, want once: %+v", what, len(asked), asked)
			}
		}
	}

	answer.Store(say(201, `{"id": "a"}`))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if r, err := f.db.Enqueue(ctx, "q", flyerbase.Task{Data: 1}); !errors.Is(err, context.Canceled) || r != nil {
		t.Errorf("with a context that is over: %v, %v", r, err)
	}
	broken := errors.New("no token today")
	db := flyerbase.New(f.URL, func(context.Context) (string, error) { return "", broken })
	if r, err := db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1}); !errors.Is(err, broken) || r != nil {
		t.Errorf("without a token: %v, %v, want that error", r, err)
	}
	if n := len(f.take()); n != 0 {
		t.Errorf("the client asks %d times, want not at all", n)
	}
	enqueueOwnClient(t, f, &answer, say)
}

// enqueueOwnClient: the program's own HTTP client is used with all that it has, and stays as it was, also
// while others use it.
func enqueueOwnClient(t *testing.T, f *enqueueFront, answer *atomic.Value, say func(int, string) http.HandlerFunc) {
	t.Helper()
	var used, opened, closed, changed atomic.Int64
	jar := enqueueJar{}
	own := &http.Client{Jar: jar, Timeout: 20 * time.Second}
	own.Transport = enqueueTransport(func(r *http.Request) (*http.Response, error) {
		used.Add(1)
		if own.CheckRedirect != nil {
			changed.Add(1)
		}
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err == nil {
			opened.Add(1)
			resp.Body = &enqueueBody{ReadCloser: resp.Body, closed: &closed}
		}
		return resp, err
	})
	asks := func(what string, status int) {
		t.Helper()
		r, err := flyerbase.New(f.URL, nil, flyerbase.WithHTTPClient(own)).Enqueue(t.Context(), "q", flyerbase.Task{Data: 1})
		if fe := (*flyerbase.Error)(nil); status == 0 && (err != nil || r.ID != "a") || status != 0 && (!errors.As(err, &fe) || fe.Status != status) {
			t.Errorf("%s: %+v, %v", what, r, err)
		}
		asked := f.take()
		if len(asked) != 1 || used.Swap(0) != 1 || asked[0].auth != "" || !strings.Contains(string(asked[0].raw), `"data"`) {
			t.Errorf("%s: the client asks %+v, want once, through that HTTP client, without a token", what, asked)
		} else if asked[0].cookie != "jar=own" {
			t.Errorf("%s: the cookies are %q, want those of its jar", what, asked[0].cookie)
		}
	}
	asks("with an HTTP client of the program's", 0)
	answer.Store(say(307, ``))
	asks("a redirect with an HTTP client of the program's", 307)
	if own.CheckRedirect != nil || changed.Load() > 0 {
		t.Error("the program's own HTTP client is changed, for a while or for good")
	}
	followed := 0
	own.CheckRedirect = func(*http.Request, []*http.Request) error { followed++; return nil }
	asks("a redirect with an HTTP client that follows them", 307)
	if own.CheckRedirect == nil || own.CheckRedirect(nil, nil) != nil || followed != 1 || own.Jar == nil || own.Timeout != 20*time.Second || own.Transport == nil {
		t.Errorf("the program's own HTTP client is changed, or its redirects were followed (%d)", followed-1)
	}
	if o, c := opened.Load(), closed.Load(); o != c {
		t.Errorf("%d answers came, and %d were closed", o, c)
	}

	// Its time limit counts, and so does the end of the context, while the API is still at it. The function
	// that gives the token gets that context too.
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
			say(201, `{"id": "slow"}`)(w, r)
		}
	}
	answer.Store(http.HandlerFunc(slow))
	from := time.Now()
	limited := &http.Client{Timeout: 100 * time.Millisecond}
	if r, err := flyerbase.New(f.URL, nil, flyerbase.WithHTTPClient(limited)).Enqueue(t.Context(), "q", flyerbase.Task{Data: 1}); err == nil || r != nil || time.Since(from) > 5*time.Second {
		t.Errorf("with a time limit of 100 ms: %+v, %v after %v", r, err, time.Since(from))
	}
	ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), enqueueContext{}, "mine"), 100*time.Millisecond)
	defer cancel()
	from = time.Now()
	var got any
	db := flyerbase.New(f.URL, func(ctx context.Context) (string, error) { got = ctx.Value(enqueueContext{}); return "t", nil })
	if r, err := db.Enqueue(ctx, "q", flyerbase.Task{Data: 1}); !errors.Is(err, context.DeadlineExceeded) || r != nil || time.Since(from) > 5*time.Second {
		t.Errorf("with a context that ends after 100 ms: %+v, %v after %v", r, err, time.Since(from))
	}
	if got != "mine" {
		t.Error("the function that gives the token doesn't get the call's context")
	}
	f.take()

	// Many at once, with one client.
	answer.Store(say(201, `{"id": "a"}`))
	own.CheckRedirect = nil
	used.Store(0)
	changed.Store(0)
	db = flyerbase.New(f.URL, nil, flyerbase.WithHTTPClient(own))
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			for range 20 {
				if r, err := db.Enqueue(t.Context(), "q", flyerbase.Task{Data: 1}); err != nil || r.ID != "a" {
					t.Errorf("many at once: %+v, %v", r, err)
				}
			}
		})
	}
	all.Wait()
	if n := len(f.take()); n != 160 || used.Load() != 160 || changed.Load() > 0 {
		t.Errorf("many at once: %d requests, want 160, and the HTTP client was changed %d times", n, changed.Load())
	}
}

// enqueueJar has one cookie for every address.
type enqueueJar struct{}

func (enqueueJar) SetCookies(*url.URL, []*http.Cookie) {}
func (enqueueJar) Cookies(*url.URL) []*http.Cookie {
	return []*http.Cookie{{Name: "jar", Value: "own"}}
}

// enqueueBody counts the answers that are closed.
type enqueueBody struct {
	io.ReadCloser
	once   sync.Once
	closed *atomic.Int64
}

func (b *enqueueBody) Close() error {
	b.once.Do(func() { b.closed.Add(1) })
	return b.ReadCloser.Close()
}

type enqueueTransport func(*http.Request) (*http.Response, error)

func (f enqueueTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEnqueueTaskDocs(t *testing.T) {
	docs, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "sdk-go.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(docs), "\n## Task queues\n")
	if !ok {
		t.Fatal(`docs/sdk-go.md has no "## Task queues"`)
	}
	section, _, _ = strings.Cut(section, "\n## ")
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
	build.Default.CgoEnabled = false // no C is needed to know the types
	sdk, err := (&types.Config{Importer: std}).Check("github.com/ns-consult/flyerbase/sdk/go/flyerbase", fset, files, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range regexp.MustCompile("(?s)```go\n(.*?)```").FindAllStringSubmatch(section, -1) {
		if !strings.Contains(m[1], ".Enqueue(") {
			continue
		}
		found = found || strings.Contains(m[1], ".Enqueue(ctx, ") && strings.Contains(m[1], "flyerbase.Task{")
		code := m[1]
		if !strings.Contains("\n"+code, "\npackage ") { // a few lines, and not a whole program
			imports := "\"context\"\n\"github.com/ns-consult/flyerbase/sdk/go/flyerbase\"\n"
			for _, name := range []string{"encoding/json", "errors", "fmt", "log", "os", "strings", "time"} {
				if regexp.MustCompile(`\b` + path.Base(name) + `\.`).MatchString(code) {
					imports += strconv.Quote(name) + "\n"
				}
			}
			code = "package p\nimport (\n" + imports + ")\nfunc f(ctx context.Context, db *flyerbase.Client) error {\n" + pushMessageImport.ReplaceAllString(code, "") + "\nreturn nil\n}"
		}
		file, err := parser.ParseFile(fset, "example.go", code, 0)
		if err != nil {
			t.Errorf("an example in docs/sdk-go.md isn't Go: %v\n%s", err, m[1])
			continue
		}
		_, _ = (&types.Config{Importer: pushMessageSDK{std, sdk}, Error: func(err error) {
			// It may leave a variable unused, use one that the text explains, and return what fits its function.
			if e := (types.Error{}); !errors.As(err, &e) || !e.Soft && !regexp.MustCompile(`^(undefined: \w+$|too many return values|not enough return values)`).MatchString(e.Msg) {
				t.Errorf("an example in docs/sdk-go.md doesn't compile: %v\n%s", err, m[1])
			}
		}}).Check("p", fset, []*ast.File{file}, nil)
	}
	if !found {
		t.Error("docs/sdk-go.md, under Task queues, has no Go example with Enqueue(ctx, and flyerbase.Task{")
	}
	text := strings.Join(strings.Fields(section), " ")
	for _, word := range []string{"`ID`", "`Data`", "`At`", "`Delay`", "`Duplicate`", "30 days"} {
		if !strings.Contains(text, word) {
			t.Errorf("docs/sdk-go.md, under Task queues, says nothing of %s", word)
		}
	}
	if !regexp.MustCompile(`(?i)\b(ten|10) minutes\b`).MatchString(text) {
		t.Error("docs/sdk-go.md, under Task queues, doesn't say for how long an id is remembered: 10 minutes")
	}
	if !regexp.MustCompile(`(?i)\b(again|twice|second time|retry|repeat)\b`).MatchString(text) {
		t.Error("docs/sdk-go.md, under Task queues, doesn't say what is safe to do when an answer gets lost")
	}
}

func TestEnqueueTaskDemo(t *testing.T) {
	f, _ := newEnqueueAPI(t)
	say := func(format string, args ...any) {
		if testing.Verbose() {
			fmt.Printf(format+"\n", args...)
		}
	}
	photo := map[string]string{"photo": "photos/42.jpg"}
	for i, task := range []flyerbase.Task{{ID: "photo-42", Data: photo}, {ID: "photo-42", Data: photo}, {ID: "photo-43", Data: maps.Clone(photo), Delay: time.Hour}, {ID: "photo-44"}} {
		r, err := f.db.Enqueue(t.Context(), "thumbnails", task)
		say(`db.Enqueue(ctx, "thumbnails", flyerbase.Task{ID: %q, Data: %v, Delay: %v})`, task.ID, task.Data, task.Delay)
		if i == 3 {
			say("  error: %v", err)
			if err == nil {
				t.Error("a task without data is no error")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		due := "at once"
		if !r.At.IsZero() {
			due = "in " + time.Until(r.At).Round(time.Minute).String()
		}
		say("  id %s, due %s, there already: %v", r.ID, due, r.Duplicate)
		if r.ID != task.ID || r.Duplicate != (i == 1) || r.At.IsZero() != (i < 2) {
			t.Errorf("task %d: %+v", i+1, r)
		}
	}
}
