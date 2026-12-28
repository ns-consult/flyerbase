package flyerbase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// These tests ask a flag server that is made up here, which answers as flagd does (OFREP, docs/config.md, "Serving flags").

// flagReader is what both Flags and Flag give.
type flagReader interface {
	Bool(name string, or bool) bool
	String(name string, or string) string
	Int(name string, or int64) int64
	Float(name string, or float64) float64
	JSON(name string, or json.RawMessage) json.RawMessage
	Why(name string) string
}

func flagWord() string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 5+rand.IntN(6))
	for i := range b {
		b[i] = letters[rand.IntN(len(letters))]
	}
	return string(b)
}

func flagIf(is bool, yes, no int) int {
	if is {
		return yes
	}
	return no
}

func flagOneOf[T any](of ...T) T { return of[rand.IntN(len(of))] }

// flagAsked is one request as it arrived.
type flagAsked struct {
	method, path, auth, kind string
	body                     []byte
}

// flagServer answers with status and answer, or as answers says for a path.
type flagServer struct {
	*httptest.Server
	mu      sync.Mutex
	asked   []flagAsked
	status  int
	answer  string
	answers func(path string) (int, string)
}

func newFlagServer(t *testing.T) *flagServer {
	t.Helper()
	s := &flagServer{status: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.asked = append(s.asked, flagAsked{r.Method, r.RequestURI, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), body})
		status, answer := s.status, s.answer
		if s.answers != nil {
			status, answer = s.answers(r.RequestURI)
		}
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *flagServer) set(status int, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.answer = status, answer
}

// took gives the requests since the last time.
func (s *flagServer) took() []flagAsked {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.asked
	s.asked = nil
	return a
}

// flagWant is a flag as the server has it, and what each way of reading it has to give: what is nil gives the second argument.
type flagWant struct {
	name string
	json string // what the server says of it
	b    *bool
	s    *string
	i    *int64
	f    *float64
	j    string
	why  []string // what Why has to have in it
	not  []string // and what it can't have, since it is about other flags
}

// flagMade makes up a flag.
func flagMade() flagWant {
	w := flagWant{name: flagWord() + flagOneOf("", "-"+flagWord(), "."+flagWord(), "_x")}
	name, _ := json.Marshal(w.name)
	variant, reason := flagWord(), flagOneOf("TARGETING_MATCH", "STATIC", "DEFAULT", "SPLIT")
	value := ""
	whole := func(written string, n int64, x float64) { value, w.i, w.f = written, &n, &x }
	part := func(written string, x float64) { value, w.f = written, &x }
	switch rand.IntN(20) {
	case 0, 1:
		b := rand.IntN(2) == 0
		value, w.b = fmt.Sprint(b), &b
	case 2:
		s := flagOneOf("", "true", "12", "null", "{}", "[1]", "a\"b\\\n<&>é\u2028", flagWord())
		raw, _ := json.Marshal(s)
		value, w.s = string(raw), &s
	case 3:
		n := rand.Int64() - rand.Int64()
		whole(fmt.Sprint(n), n, float64(n))
	case 4: // these lose digits as a float64
		n := flagOneOf[int64](9007199254740993, -9007199254740993, 9223372036854775807, -9223372036854775808, 1234567890123456789)
		whole(fmt.Sprint(n), n, float64(n))
	case 5:
		whole("0", 0, 0)
	case 6, 7: // whole numbers, written in another way
		n := flagOneOf(int64(rand.IntN(1000))+1, 9007199254740993, -9007199254740995, 9223372036854775807, -9223372036854775808, 1000000000000000001+2*rand.Int64N(1e17))
		written := flagOneOf(fmt.Sprintf("%d.0", n), fmt.Sprintf("%de0", n), fmt.Sprintf("%d0E-1", n))
		if digits, ok := strings.CutPrefix(fmt.Sprint(n), "-"); !ok && rand.IntN(3) == 0 {
			written = fmt.Sprintf("%s.%s0e+%d", digits[:1], digits[1:], len(digits)-1) // 1.20e+1
		}
		whole(written, n, float64(n))
	case 17: // these are whole or fit only once they have lost digits
		x := flagOneOf(9007199254740992.0, -9223372036854775808.0)
		part(map[float64]string{9007199254740992: "9007199254740992.5", -9223372036854775808: "-9223372036854775809"}[x], x)
	case 16:
		x := float64(rand.IntN(1000)) - 500 + flagOneOf(0.5, 0.25, 0.125)
		part(fmt.Sprint(x), x)
	case 8: // too large for an int64
		x := flagOneOf(9223372036854775808.0, -9223372036854777856.0, 1e19, 1e300)
		part(map[float64]string{9223372036854775808.0: "9223372036854775808", -9223372036854777856.0: "-9223372036854777856", 1e19: "1e19", 1e300: "1e+300"}[x], x)
	case 9:
		value = flagOneOf(`{}`, `[]`, `{"a": [1, {"b": null}], "n": 12345678901234567890.25}`, `[true, "`+flagWord()+`"]`, `{"`+flagWord()+`": 9007199254740993}`)
		w.j = value
	case 10, 11: // switched off, or without a default
		reason = flagOneOf("DISABLED", "DEFAULT")
		w.json = fmt.Sprintf(`{"key": %s, "reason": %q, "metadata": {}}`, name, reason)
		if rand.IntN(2) == 0 {
			w.json = fmt.Sprintf(`{"key": %s, "reason": %q, "value": null}`, name, reason)
		}
		w.why = []string{reason}
		return w
	case 12: // a value beside an error doesn't count
		code, details := flagOneOf("TYPE_MISMATCH", "PARSE_ERROR", "GENERAL"), "about "+flagWord()
		w.json = fmt.Sprintf(`{"key": %s, "errorCode": %q, "errorDetails": %q%s}`, name, code, details, flagOneOf("", `, "value": true, "variant": "on"`))
		w.why = []string{code, details}
		return w
	default:
		s := flagWord()
		value, w.s = `"`+s+`"`, &s
	}
	w.json = fmt.Sprintf(`{"value": %s, "key": %s, "reason": %q, "variant": %q, "metadata": {"n": 1}, "%s": [%s]}`, value, name, reason, variant, flagWord(), value)
	w.why = []string{variant, reason}
	return w
}

// flagOr says what a flag gives, or else the second argument.
func flagOr[T any](v *T, or T) T {
	if v != nil {
		return *v
	}
	return or
}

func flagSame(a, b []byte) bool {
	read := func(raw []byte) (v any, err error) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		err = d.Decode(&v)
		return v, err
	}
	x, errX := read(a)
	y, errY := read(b)
	return errX == nil && errY == nil && reflect.DeepEqual(x, y)
}

// check reads the flag in each way, with a second argument that is made up and with the zero value.
func (w flagWant) check(t *testing.T, f flagReader) {
	t.Helper()
	for _, zero := range []bool{true, false} {
		b, s, i, x, j := false, "", int64(0), 0.0, json.RawMessage(nil)
		if !zero {
			b, s, i, x, j = true, "or "+flagWord(), rand.Int64(), rand.Float64(), json.RawMessage(`{"or": "`+flagWord()+`"}`)
		}
		if got, want := f.Bool(w.name, b), flagOr(w.b, b); got != want {
			t.Errorf("Bool of %s, or %v: %v", w.json, b, got)
		}
		if got, want := f.String(w.name, s), flagOr(w.s, s); got != want {
			t.Errorf("String of %s, or %q: %q", w.json, s, got)
		}
		if got, want := f.Int(w.name, i), flagOr(w.i, i); got != want {
			t.Errorf("Int of %s, or %d: %d", w.json, i, got)
		}
		if got, want := f.Float(w.name, x), flagOr(w.f, x); got != want {
			t.Errorf("Float of %s, or %v: %v", w.json, x, got)
		}
		got := f.JSON(w.name, j)
		if w.j == "" && !bytes.Equal(got, j) || w.j != "" && !flagSame(got, []byte(w.j)) {
			t.Errorf("JSON of %s, or %s: %s", w.json, j, got)
		}
	}
	why := f.Why(w.name)
	for _, s := range w.why {
		if !strings.Contains(why, s) {
			t.Errorf("Why of %s doesn't have %q: %q", w.json, s, why)
		}
	}
	for _, s := range w.not {
		if strings.Contains(why, s) {
			t.Errorf("Why of %s has %q, which isn't about it: %q", w.json, s, why)
		}
	}
	if why == "" {
		t.Errorf("Why of %s is empty", w.json)
	}
}

func TestFlagsOfEachKind(t *testing.T) {
	srv, ctx := newFlagServer(t), t.Context()
	db := flyerbase.New(srv.URL, nil)
	for round := range 60 {
		var made []flagWant
		var entries, own []string
		for range rand.IntN(12) {
			w := flagMade()
			made, entries = append(made, w), append(entries, w.json)
			if len(w.why) == 2 {
				own = append(own, w.why[flagIf(strings.HasPrefix(w.why[1], "about "), 1, 0)]) // its variant or its details, which no other flag has
			}
		}
		if round == 0 { // texts that look like something else
			for _, s := range []string{"12", "-1.5", "true", "false", "null", "[]", "{}", ""} {
				w := flagWant{name: "text " + flagWord(), s: &s, why: []string{"STATIC"}}
				w.json = fmt.Sprintf(`{"key": %q, "value": %q, "reason": "STATIC"}`, w.name, s)
				made, entries = append(made, w), append(entries, w.json)
			}
		}
		for i := range made {
			made[i].not = append(slices.DeleteFunc(slices.Clone(own), func(s string) bool { return slices.Contains(made[i].why, s) }), "FLAG_NOT_FOUND")
		}
		srv.set(200, `{"flags": [`+strings.Join(entries, ", ")+`], "metadata": {"flags": "none"}}`)
		all, err := db.Flags(ctx, nil)
		if err != nil {
			t.Fatalf("Flags of %s: %v", srv.answer, err)
		}
		for _, w := range made {
			w.check(t, all)
			srv.set(200, w.json)
			one, err := db.Flag(ctx, w.name, nil)
			if err != nil {
				if strings.Contains(w.json, "errorCode") {
					continue // it is an error entry, which the server doesn't send with 200
				}
				t.Fatalf("Flag of %s: %v", w.json, err)
			}
			w.check(t, one)
			// It knows of no other.
			flagWant{name: w.name + "x", json: "a flag that wasn't asked for", why: []string{"FLAG_NOT_FOUND"}, not: own}.check(t, one)
		}
		flagWant{name: flagWord() + "-none", json: "a flag that isn't there", why: []string{"FLAG_NOT_FOUND"}, not: own}.check(t, all)
	}
}

// What it sends is one request, with the token, the context as it is, and the client that the program gave it.
func TestFlagsRequest(t *testing.T) {
	data, cfg, ctx := newFlagServer(t), newFlagServer(t), t.Context()
	for _, s := range []*flagServer{data, cfg} {
		s.answers = func(path string) (int, string) {
			if strings.HasSuffix(path, "/flags") {
				return 200, `{"flags": []}`
			}
			return 200, `{"key": "x", "value": true, "variant": "on", "reason": "STATIC"}`
		}
	}
	tokens, through := 0, 0
	token := func(context.Context) (string, error) { tokens++; return fmt.Sprintf("token-%d", tokens), nil }
	client := &http.Client{Transport: flagTransport(func(r *http.Request) (*http.Response, error) {
		through++
		return http.DefaultTransport.RoundTrip(r)
	})}
	for i, c := range []struct {
		db   *flyerbase.Client
		at   *flagServer
		path string
	}{
		{flyerbase.New(data.URL, token, flyerbase.WithHTTPClient(client)), data, ""},
		{flyerbase.New(data.URL+"/", token, flyerbase.WithHTTPClient(client)), data, ""},
		{flyerbase.New(data.URL, token, flyerbase.WithHTTPClient(client), flyerbase.WithConfigURL(cfg.URL)), cfg, ""},
		{flyerbase.New(data.URL, token, flyerbase.WithConfigURL(cfg.URL+"/a/"), flyerbase.WithHTTPClient(client)), cfg, "/a"},
	} {
		word := flagWord()
		for _, k := range []struct {
			about flyerbase.FlagContext
			want  string
		}{
			{nil, `{}`},
			{flyerbase.FlagContext{}, `{}`},
			{flyerbase.FlagContext{"plan": word, "targetingKey": "device-1", "flyerbase": map[string]any{"uid": "mallory"}, "n": int64(9007199254740993), "list": []string{"<b>"}},
				`{"plan": "` + word + `", "targetingKey": "device-1", "flyerbase": {"uid": "mallory"}, "n": 9007199254740993, "list": ["<b>"]}`},
			{flyerbase.FlagContext{"raw": json.RawMessage(`{"n": 1.10}`)}, `{"raw": {"n": 1.10}}`},
		} {
			before := maps.Clone(k.about)
			for _, name := range []string{"", "new-checkout", "a b", "a?b#c", "%41", "é"} {
				data.took()
				cfg.took()
				tokens, through = 0, 0
				var err error
				if name == "" {
					_, err = c.db.Flags(ctx, k.about)
				} else {
					_, err = c.db.Flag(ctx, name, k.about)
				}
				asked := c.at.took()
				if err != nil || len(asked) != 1 || len(data.took())+len(cfg.took()) > 0 || tokens != 1 || through != 1 {
					t.Fatalf("client %d, flag %q: %v, %d requests with %d tokens, %d through the client", i, name, err, len(asked), tokens, through)
				}
				a, want := asked[0], c.path+"/ofrep/v1/evaluate/flags"
				if name != "" {
					want += "/" + name
				}
				if got, err := url.PathUnescape(a.path); a.method != "POST" || err != nil || got != want || strings.ContainsAny(a.path, "?#") ||
					a.auth != "Bearer token-1" || !strings.HasPrefix(a.kind, "application/json") {
					t.Errorf("client %d, flag %q: %s %s %q %q, want POST %s", i, name, a.method, a.path, a.auth, a.kind, want)
				}
				if !flagSame(a.body, []byte(`{"context": `+k.want+`}`)) {
					t.Errorf("client %d, flag %q: sends %s, want the context %s", i, name, a.body, k.want)
				}
			}
			if !reflect.DeepEqual(before, k.about) {
				t.Errorf("the program's context has become %v", k.about)
			}
		}
	}
	// The flags' address is only theirs, and a guest's token, which is empty, isn't sent.
	guest := flyerbase.New(data.URL, flyerbase.StaticToken(""), flyerbase.WithConfigURL(cfg.URL))
	for _, ask := range []func() error{
		func() error { _, err := guest.Flags(ctx, nil); return err },
		func() error { _, err := guest.Flag(ctx, "x", nil); return err },
	} {
		cfg.took()
		if err, asked := ask(), cfg.took(); err != nil || len(asked) != 1 || asked[0].auth != "" {
			t.Errorf("with an empty token: %v, %q, want one request without Authorization", err, asked)
		}
		data.took()
		_, _ = guest.Doc("posts/p1").Get(ctx) // whatever this server says to it
		if n, other := len(data.took()), len(cfg.took()); n != 1 || other != 0 {
			t.Errorf("a document is asked for %d times at the Data API and %d times at the flags' address", n, other)
		}
	}
	// These make no sense, and nobody is asked, not even for a token.
	db := flyerbase.New(data.URL, token)
	data.took()
	tokens = 0
	ours := func(what string, f flagReader, err error) {
		t.Helper()
		flagFails(t, what, f, err)
		if err != nil && !strings.HasPrefix(err.Error(), "flyerbase: ") {
			t.Errorf("%s: the error is %q, want one that begins with flyerbase: ", what, err)
		}
	}
	for _, name := range []string{"", ".", ".."} {
		f, err := db.Flag(ctx, name, nil)
		ours(fmt.Sprintf("the flag %q", name), f, err)
	}
	bad := flyerbase.FlagContext{"f": func() {}}
	f, err := db.Flags(ctx, bad)
	ours("a context that can't be JSON", f, err)
	g, err := db.Flag(ctx, "x", bad)
	ours("a context that can't be JSON", g, err)
	if n := len(data.took()); n > 0 || tokens > 0 {
		t.Errorf("%d requests and %d tokens for what makes no sense", n, tokens)
	}
}

type flagTransport func(*http.Request) (*http.Response, error)

func (f flagTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// flagFails wants an error, and flags that answer with the second argument all the same.
func flagFails(t *testing.T, what string, f flagReader, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: no error", what)
		return
	}
	for _, name := range []string{"banner", "x", flagWord()} {
		flagWant{name: name, json: what, why: []string{err.Error()}}.check(t, f)
	}
}

func TestFlagsGoOnWithout(t *testing.T) {
	srv, ctx := newFlagServer(t), t.Context()
	db := flyerbase.New(srv.URL, flyerbase.StaticToken("tok"))
	both := func(what string, db *flyerbase.Client, ctx context.Context, look func(error)) {
		t.Helper()
		all, err := db.Flags(ctx, nil)
		flagFails(t, "Flags, "+what, all, err)
		look(err)
		one, err := db.Flag(ctx, "banner", nil)
		flagFails(t, "Flag, "+what, one, err)
		look(err)
	}
	details := "about " + flagWord()
	for _, c := range []struct {
		status  int
		answer  string
		is      string // the only one of the SDK's errors that it is
		message string
	}{
		{400, `{"errorCode": "PARSE_ERROR", "errorDetails": "` + details + `"}`, "", details},
		{400, `{"key": "banner", "errorCode": "TYPE_MISMATCH", "value": true}`, "", "TYPE_MISMATCH"},
		{401, `{"errorCode": "INVALID_TOKEN", "errorDetails": "` + details + `"}`, "unauthenticated", details},
		{403, `{"error": "` + details + `"}`, "denied", details},
		{404, `{"key": "banner", "errorCode": "FLAG_NOT_FOUND", "errorDetails": "` + details + `"}`, "not found", details},
		{404, "not found\n", "not found", ""},
		{400, `{"errorCode": "GENERAL", "errorDetails": "not this", "error": "` + details + `"}`, "", details},
		{409, `{"errorCode": "` + details + `", "message": "nor this"}`, "", details},
		{429, ``, "", ""},
		{300, `{"flags": [], "key": "banner", "value": true}`, "", ""},
		{304, ``, "", ""},
		{500, `{"errorDetails": "` + details + `"}`, "", details},
		{503, `{"flags": [{"key": "banner", "value": true, "variant": "on"}], "key": "banner", "value": true}`, "", ""},
	} {
		srv.set(c.status, c.answer)
		srv.took()
		both(fmt.Sprintf("status %d with %s", c.status, c.answer), db, ctx, func(err error) {
			var e *flyerbase.Error
			if !errors.As(err, &e) || e.Status != c.status || !strings.Contains(e.Message, c.message) || strings.Contains(e.Message, "not this") {
				t.Errorf("status %d with %s: %v", c.status, c.answer, err)
			}
			for name, k := range map[string]error{"unauthenticated": flyerbase.ErrUnauthenticated, "denied": flyerbase.ErrPermissionDenied, "not found": flyerbase.ErrNotFound} {
				if errors.Is(err, k) != (name == c.is) {
					t.Errorf("status %d with %s: %v is %v: %v", c.status, c.answer, err, k, errors.Is(err, k))
				}
			}
		})
		if n := len(srv.took()); n != 2 {
			t.Errorf("status %d with %s: %d requests for two calls", c.status, c.answer, n)
		}
	}
	fine := func(error) {}
	for _, answer := range []string{"", "null", "{}", "[]", `{"flags": null}`, `{"flags": {"banner": true}}`, "<html></html>", `{"flags": [{"key": "banner", "value": true}`,
		`{"key": "banner", "value": tru`, `"banner"`} {
		srv.set(200, answer)
		both(fmt.Sprintf("the answer %q", answer), db, ctx, fine)
	}
	oops := errors.New("no token " + flagWord())
	srv.set(200, `{"flags": [], "key": "banner"}`)
	srv.took()
	both("no token", flyerbase.New(srv.URL, func(context.Context) (string, error) { return "", oops }), ctx, func(err error) {
		if !errors.Is(err, oops) {
			t.Errorf("without a token: %v", err)
		}
	})
	if n := len(srv.took()); n > 0 {
		t.Errorf("%d requests without a token", n)
	}
	ended, end := context.WithCancel(ctx)
	end()
	both("the context has ended", db, ended, func(err error) {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("with a context that has ended: %v", err)
		}
	})
	// The network fails before the server answers, or in the middle of what it says.
	broken := errors.New("the cable is out " + flagWord())
	for what, answer := range map[string]func() (*http.Response, error){
		"no network": func() (*http.Response, error) { return nil, broken },
		"a network that ends in the middle": func() (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"key": "banner", "flags": [`), flagBroken{broken}))}, nil
		},
	} {
		client := &http.Client{Transport: flagTransport(func(r *http.Request) (*http.Response, error) {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return answer()
		})}
		both(what, flyerbase.New(srv.URL, nil, flyerbase.WithHTTPClient(client)), ctx, func(err error) {
			if !errors.Is(err, broken) {
				t.Errorf("%s: %v, in which errors.Is doesn't find the network's own error", what, err)
			}
		})
	}
	srv.Close()
	both("no server", db, ctx, fine)
}

// flagBroken is what comes of an answer that ends too early.
type flagBroken struct{ err error }

func (b flagBroken) Read([]byte) (int, error) { return 0, b.err }

// flagTokens takes a token "for alice" as alice's.
type flagTokens struct{}

func (flagTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	who, ok := strings.CutPrefix(token, "for ")
	if !ok {
		return nil, errors.New("not a token")
	}
	return json.Marshal(caller.Claims{Sub: who, Roles: []string{"beta"}})
}

// Through the Config API's own server, the flags are those of whoever the token is for.
func TestFlagsOfWhoeverAsks(t *testing.T) {
	flagd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Context struct {
				TargetingKey string `json:"targetingKey"`
				Plan         string `json:"plan"`
				Flyerbase    struct {
					UID   string   `json:"uid"`
					Roles []string `json:"roles"`
				} `json:"flyerbase"`
			} `json:"context"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		c := in.Context
		entry := map[string]any{"key": "you", "reason": "TARGETING_MATCH", "variant": "v",
			"value": strings.Join(append([]string{c.TargetingKey, c.Flyerbase.UID, c.Plan}, c.Flyerbase.Roles...), "|")}
		switch r.URL.Path {
		case "/ofrep/v1/evaluate/flags":
			_ = json.NewEncoder(w).Encode(map[string]any{"flags": []any{entry}})
		case "/ofrep/v1/evaluate/flags/you":
			_ = json.NewEncoder(w).Encode(entry)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"key": "other", "errorCode": "FLAG_NOT_FOUND", "errorDetails": "flag does not exist"}`)
		}
	}))
	defer flagd.Close()
	at, err := url.Parse(flagd.URL)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer((&config.Proxy{Flagd: at, Auth: caller.Authenticator{Verifier: flagTokens{}}}).Handler())
	defer api.Close()
	alice, plan := flagWord(), flagWord()
	about := flyerbase.FlagContext{"plan": plan, "targetingKey": "device-7", "flyerbase": map[string]any{"uid": "bob", "roles": []string{"admin"}}}
	for _, c := range []struct {
		token flyerbase.TokenSource
		want  string
	}{
		{flyerbase.StaticToken("for " + alice), alice + "|" + alice + "|" + plan + "|beta"},
		{nil, "device-7||" + plan},
		{flyerbase.StaticToken(""), "device-7||" + plan},
	} {
		db := flyerbase.New("http://127.0.0.1:1", c.token, flyerbase.WithConfigURL(api.URL))
		all, err := db.Flags(t.Context(), about)
		if err != nil || all.String("you", "") != c.want {
			t.Errorf("Flags: %q, %v, want %q", all.String("you", ""), err, c.want)
		}
		one, err := db.Flag(t.Context(), "you", about)
		if err != nil || one.String("you", "") != c.want {
			t.Errorf("Flag: %q, %v, want %q", one.String("you", ""), err, c.want)
		}
		none, err := db.Flag(t.Context(), "other", about)
		flagFails(t, "a flag that isn't there", none, err)
		if !errors.Is(err, flyerbase.ErrNotFound) {
			t.Errorf("a flag that isn't there: %v", err)
		}
	}
	db := flyerbase.New(api.URL, flyerbase.StaticToken("stolen"))
	f, err := db.Flags(t.Context(), about)
	flagFails(t, "a bad token", f, err)
	if !errors.Is(err, flyerbase.ErrUnauthenticated) {
		t.Errorf("a bad token: %v", err)
	}
}

// Flags stay as they were when they were asked for, for all that read them at the same time.
func TestFlagsStayAsTheyWere(t *testing.T) {
	srv, ctx := newFlagServer(t), t.Context()
	db := flyerbase.New(srv.URL, nil)
	const was, is = `{"key": "a", "value": true, "variant": "early"}, {"key": "j", "value": {"n": [1, 2]}}`, `{"key": "a", "value": false, "variant": "late"}, {"key": "j", "value": []}`
	srv.answers = func(path string) (int, string) {
		entries := []string{was, is}[flagIf(len(srv.asked) > 3, 1, 0)] // the first three requests get the first
		a, j, _ := strings.Cut(entries, "}, {")
		switch path[strings.LastIndex(path, "/")+1:] {
		case "a":
			return 200, a + "}"
		case "j":
			return 200, "{" + j
		}
		return 200, `{"flags": [` + entries + `]}`
	}
	// ask gives the two flags as Flags has them, and as Flag does.
	ask := func() (all, a, j flagReader) {
		all, errAll := db.Flags(ctx, nil)
		a, errA := db.Flag(ctx, "a", nil)
		j, errJ := db.Flag(ctx, "j", nil)
		if errAll != nil || errA != nil || errJ != nil {
			t.Fatal(errAll, errA, errJ)
		}
		return all, a, j
	}
	all, a, j := ask()
	newAll, newA, newJ := ask()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				for what, f := range map[string][4]flagReader{"Flags": {all, all, newAll, newAll}, "Flag": {a, j, newA, newJ}} {
					// What one of them does with the JSON is nobody else's business.
					got := f[1].JSON("j", nil)
					if !f[0].Bool("a", false) || f[2].Bool("a", true) || !flagSame(got, []byte(`{"n": [1, 2]}`)) || !flagSame(f[3].JSON("j", nil), []byte(`[]`)) ||
						!strings.Contains(f[0].Why("a"), "early") || !strings.Contains(f[2].Why("a"), "late") || f[0].Why("b") == "" {
						t.Errorf("what %s gave has changed: %v, %v, %s, %s, %q", what, f[0].Bool("a", false), f[2].Bool("a", true), got, f[3].JSON("j", nil), f[0].Why("a"))
						return
					}
					for i := range got {
						got[i] = 'x'
					}
				}
			}
		})
	}
	wg.Wait()
}

func TestFlagsDocs(t *testing.T) {
	raw, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "\n## Flags\n")
	if !ok {
		t.Fatal(`docs/sdk-go.md has no section "## Flags"`)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, s := range []string{".Flags(ctx, flyerbase.FlagContext{", ".Flag(ctx, ", ".Bool(", "`String`", "`Int`", "`Float`", "`JSON`", "`Why`", "`ErrNotFound`", "`WithConfigURL`"} {
		if !strings.Contains(section, s) {
			t.Errorf("the section on flags in docs/sdk-go.md doesn't have %s", s)
		}
	}
}

func TestFlagsDemo(t *testing.T) {
	srv := newFlagServer(t)
	srv.set(200, `{"flags": [
		{"key": "banner", "value": true, "variant": "on", "reason": "TARGETING_MATCH"},
		{"key": "page-size", "value": 80, "variant": "many", "reason": "STATIC"},
		{"key": "summer-sale", "reason": "DISABLED"}]}`)
	db := flyerbase.New(srv.URL, nil)
	flags, err := db.Flags(t.Context(), flyerbase.FlagContext{"plan": "pro"})
	fmt.Println(`flags, err := db.Flags(ctx, flyerbase.FlagContext{"plan": "pro"})`)
	fmt.Println("err:", err)
	got := []any{flags.Bool("banner", false), flags.Int("page-size", 20), flags.Bool("summer-sale", false), flags.String("greeting", "Hello")}
	for i, s := range []string{`flags.Bool("banner", false)`, `flags.Int("page-size", 20)`, `flags.Bool("summer-sale", false)  // is switched off`, `flags.String("greeting", "Hello")  // isn't there`} {
		fmt.Printf("%s: %v\n", s, got[i])
	}
	if err != nil || !slices.Equal(got, []any{true, int64(80), false, "Hello"}) {
		t.Errorf("%v, %v", got, err)
	}
	srv.set(503, `{"errorDetails": "the flag server is being restarted"}`)
	flags, err = db.Flags(t.Context(), nil)
	fmt.Println("\nThe server is away, and the program goes on:")
	fmt.Println("err:", err)
	fmt.Println(`flags.Int("page-size", 20):`, flags.Int("page-size", 20))
	if err == nil || flags.Int("page-size", 20) != 20 {
		t.Errorf("%v, %v", flags.Int("page-size", 20), err)
	}
}
