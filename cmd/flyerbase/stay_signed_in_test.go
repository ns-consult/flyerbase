package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// The tests of the roadmap's item stay-signed-in-from-a-terminal: flyerbase data with
// -refresh-token-file and -auth-url.

// stayAuth stands in for the Auth API. For the refresh token that is good at the moment it gives
// a token and a new refresh token, and the old one is good no more.
type stayAuth struct {
	*httptest.Server
	t    *testing.T
	at   string // the path that the API is under, such as /auth, or nothing
	life int    // for how many seconds a token is good

	mu      sync.Mutex
	refresh string               // the refresh token that is good
	same    bool                 // it gives the same refresh token again
	silent  bool                 // it gives none
	good    map[string]time.Time // until when each token is good
	last    string               // the newest token
	newest  time.Time            // until when that is good
	kept    string               // the file with the refresh token
	secrets []string             // a part of each token of either kind: no output may have it
	asked   []stayAsked
	late    int // requests to the Data API with a token that is good no more
	// fails answers instead, if it is set and says so.
	fails func(w http.ResponseWriter, r *http.Request, nth int) bool
}

// stayAsked is a request for a token.
type stayAsked struct {
	at   time.Time
	left time.Duration // for how long the newest token was still good then
}

func newStayAuth(t *testing.T, life int) *stayAuth {
	t.Helper()
	a := &stayAuth{t: t, life: life, good: map[string]time.Time{}}
	if rand.IntN(2) == 0 {
		a.at = "/" + lookDataWord("")
	}
	a.refresh = a.word("1//", []string{"+/=", "&a=%2B", "~.-_"})
	a.Server = httptest.NewServer(a)
	t.Cleanup(func() {
		a.CloseClientConnections()
		a.Close()
	})
	return a
}

// word makes up a token that has one of these in it, so that a form has to escape it.
func (a *stayAuth) word(begin string, with []string) string {
	const letters = "abcdefghijkmnopqrstuvwxyz0123456789"
	secret := make([]byte, 16)
	for i := range secret {
		secret[i] = letters[rand.IntN(len(letters))]
	}
	a.secrets = append(a.secrets, string(secret))
	return begin + string(secret) + with[rand.IntN(len(with))] + lookDataWord("")
}

func (a *stayAuth) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

// failsWith lets something else answer for the API.
func (a *stayAuth) failsWith(fails func(w http.ResponseWriter, r *http.Request, nth int) bool) {
	a.set(func() { a.fails = fails })
}

// give makes a token. The caller has a.mu.
func (a *stayAuth) give() string {
	token := a.word("eyJ", []string{"+/", "-._~", ""})
	a.last, a.newest = token, time.Now().Add(time.Duration(a.life)*time.Second)
	a.good[token] = a.newest
	return token
}

// left is for how long a token is still good.
func (a *stayAuth) left(token string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Until(a.good[token])
}

func (a *stayAuth) all() []stayAsked {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.asked)
}

// stayNo is how the Auth API says no.
func stayNo(w http.ResponseWriter, status int, code, words string) {
	lookDataReply(w, status, map[string]string{"error": code, "error_description": words})
}

func (a *stayAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != a.at+"/v1/token" || r.URL.RawQuery != "" {
		a.t.Errorf("the command asks the Auth API for %s %s, want POST %s/v1/token", r.Method, r.URL, a.at)
	}
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/x-www-form-urlencoded" {
		a.t.Errorf("the request for a token has the Content-Type %q, want a form", r.Header.Get("Content-Type"))
	}
	if err := r.ParseForm(); err != nil {
		a.t.Errorf("the request for a token has no form: %v", err)
	}
	a.mu.Lock()
	a.asked = append(a.asked, stayAsked{at: time.Now(), left: time.Until(a.newest)})
	fails, nth := a.fails, len(a.asked)
	a.mu.Unlock()
	if fails != nil && fails(w, r, nth) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if kind := r.PostForm.Get("grant_type"); kind != "refresh_token" {
		stayNo(w, http.StatusBadRequest, "invalid_request", "bad request")
		return
	}
	if got := r.PostForm.Get("refresh_token"); got != a.refresh {
		stayNo(w, http.StatusUnauthorized, "invalid_grant", "invalid token "+got)
		return
	}
	said := map[string]any{"access_token": a.give(), "issued_token_type": "urn:ietf:params:oauth:token-type:jwt", "token_type": "Bearer", "expires_in": a.life, "uid": "u1"}
	if !a.same {
		a.refresh = a.word("1//", []string{"+/=", "&a=%2B", "~.-_"})
	}
	if !a.silent {
		said["refresh_token"] = a.refresh
	}
	lookDataReply(w, http.StatusOK, said)
}

// file is a file with the refresh token, alone in its directory.
func (a *stayAuth) file() string {
	a.t.Helper()
	file := filepath.Join(a.t.TempDir(), lookDataWord("refresh "))
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := os.WriteFile(file, []byte(" "+a.refresh+"\r\n"), 0o600); err != nil {
		a.t.Fatal(err)
	}
	a.kept = file
	return file
}

// saved says whether the file has the refresh token that is good.
func (a *stayAuth) saved(file string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, err := os.ReadFile(file)
	return err == nil && strings.TrimSpace(string(b)) == a.refresh
}

// elsewhere is what another command does with the same file, unless the newest token is that old
// that the one here may be about to ask for the next.
func (a *stayAuth) elsewhere(file string) bool {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Until(a.newest) < time.Duration(a.life)*time.Second*2/3 {
		return false
	}
	a.refresh = a.word("1//", []string{"+/="})
	if err := os.WriteFile(file+".new", []byte(a.refresh), 0o600); err != nil {
		a.t.Error(err)
	}
	if err := os.Rename(file+".new", file); err != nil {
		a.t.Error(err)
	}
	return true
}

// flags are the two flags, in a form that lookDataFlags takes.
func (a *stayAuth) flags(file string) [][]string {
	return [][]string{{"-refresh-token-file", file}, {"-auth-url", a.URL + a.at + []string{"", "/"}[rand.IntN(2)]}}
}

// keeps wants no part of a token in what a command says.
func (a *stayAuth) keeps(said string) {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, s := range a.secrets {
		if strings.Contains(said, s) {
			a.t.Errorf("the command prints a token, the %d. of all: %.2000s", i+1, said)
			return
		}
	}
}

// sees wants no refresh token in a request to anybody but the Auth API.
func (a *stayAuth) sees(r *http.Request, body []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	said := fmt.Sprint(r.URL, r.Header, string(body))
	for _, s := range a.secrets {
		if strings.Contains(said, s) && !strings.Contains(r.Header.Get("Authorization"), "Bearer eyJ"+s) {
			a.t.Errorf("a refresh token goes to somebody else than the Auth API: %s", said)
			return
		}
	}
}

// gateway stands in for the Data API's listeners: each is over when its token is, and nobody
// gets by with one that has run out.
func (a *stayAuth) gateway() *watchDataAPI {
	a.t.Helper()
	api := newWatchDataAPI(a.t)
	api.fails = func(w http.ResponseWriter, r *http.Request) bool {
		a.sees(r, nil)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		var last, kept string
		a.set(func() { last, kept = a.last, a.kept })
		if saved := a.saved(kept); token == last && !saved {
			a.set(func() { saved = a.last != last }) // by now there is a newer one
			if !saved {
				a.t.Errorf("the command listens with its new token before the file has the new refresh token")
			}
		}
		left := a.left(token)
		if left <= 0 {
			a.set(func() { a.late++ })
			lookDataFail(w, http.StatusUnauthorized, "invalid token "+token)
			return true
		}
		api.set(func() {
			api.token = token
			n := len(api.asked)
			time.AfterFunc(left, func() {
				api.mu.Lock()
				defer api.mu.Unlock()
				if len(api.asked) != n {
					return // it listens anew by now
				}
				for s := range api.streams {
					s.send("expired", api.id(api.seq), map[string]any{"resumeAfter": "1"})
					close(s.over)
					delete(api.streams, s)
				}
			})
		})
		return false
	}
	return api
}

// watch starts flyerbase data watch in this process.
func (a *stayAuth) watch(api *watchDataAPI, file, what string, flags ...[]string) *watchDataRun {
	a.t.Helper()
	flags = append(append(flags, []string{"-url", api.URL + api.at}), a.flags(file)...)
	r := &watchDataRun{t: a.t, api: api, args: lookDataFlags("watch", what, flags...), done: make(chan struct{})}
	r.start()
	return r
}

// ends waits for the end of a watch, with an error that says all this and no token.
func (a *stayAuth) ends(r *watchDataRun, within time.Duration, says ...string) {
	a.t.Helper()
	select {
	case <-r.done:
	case <-time.After(within):
		a.t.Fatalf("the command goes on after %v, and should have ended with %q: %v", within, says, r)
	}
	r.over = true
	if r.err == nil {
		a.t.Fatalf("the command ends without an error, want one with %q: %v", says, r)
	}
	for _, s := range says {
		if !strings.Contains(r.err.Error(), s) {
			a.t.Errorf("the command ends with %q, want %q in it", r.err, s)
		}
	}
	a.keeps(r.err.Error() + r.String())
}

// asks waits until the command asks for a token for the nth time.
func (a *stayAuth) asks(r *watchDataRun, n int) {
	a.t.Helper()
	for until := time.Now().Add(20 * time.Second); len(a.all()) < n; time.Sleep(time.Millisecond) {
		over := false
		select {
		case <-r.done:
			over = true
		default:
		}
		if over || time.Now().After(until) {
			a.t.Fatalf("the command has asked for a token %d times, want %d (it has ended: %v, %v): %v", len(a.all()), n, over, r.err, r)
		}
	}
}

// stayThings are documents of one collection, each written once.
type stayThings struct {
	api  *watchDataAPI
	coll string
	n    int
	docs []map[string]any
}

func (s *stayThings) put() map[string]any {
	s.n++
	path := fmt.Sprintf("%s/%s-%d", s.coll, lookDataWord(""), s.n)
	s.api.put(path, lookDataAnything())
	d := s.api.doc(path)
	s.docs = append(s.docs, d)
	return d
}

// A watch goes on past the end of its tokens. It asks for each next one before the last one runs
// out, by the refresh token that the file has then, and shows every change once.
func TestStaySignedInWatchGoesOn(t *testing.T) {
	t.Parallel()
	a := newStayAuth(t, 2)
	file, api := a.file(), a.gateway()
	things := &stayThings{api: api, coll: lookDataWord("")}
	things.put()
	r := a.watch(api, file, things.coll)
	r.next(1)
	// Beside it goes one whose token is good for ten minutes, so it has no reason to ask for another.
	long := newStayAuth(t, 600)
	calm := long.watch(long.gateway(), long.file(), things.coll)
	listened := func() int { // with how many tokens
		tokens := map[string]bool{}
		for _, asked := range api.all() {
			tokens[asked.token] = true
		}
		return len(tokens)
	}
	used, others := 1, 0
	for began := time.Now(); listened() < 4 || others < 2; time.Sleep(time.Duration(20+rand.IntN(60)) * time.Millisecond) {
		if time.Since(began) > 25*time.Second {
			t.Fatalf("after %v the command has listened with %d tokens, and asked for one %d times: %v", time.Since(began), listened(), len(a.all()), r)
		}
		things.put()
		if n := len(a.all()); n > used && a.saved(file) { // it has a new one, so somebody else can have the next
			used = n
			if a.elsewhere(file) {
				others++
			}
		}
	}
	things.put()
	r.read = 0
	r.printsSome(watchDataLines("added", things.docs...)...)
	r.quiet()
	asked := a.all()
	late, early := 0, 0
	for _, ask := range asked[1:] {
		if ask.left <= 0 {
			late++
		}
		if ask.left > 1200*time.Millisecond {
			early++
		}
	}
	if n := (len(asked) - 1) / 2; late > n || early > n { // a machine that stalls makes one late now and then
		t.Errorf("the command asks for %d of %d tokens after the one before has run out, and for %d when more than half of its time is left", late, len(asked)-1, early)
	}
	if len(asked) > 2*listened() {
		t.Errorf("the command has listened with %d tokens, and asked for one %d times", listened(), len(asked))
	}
	a.mu.Lock()
	refused := a.late
	a.mu.Unlock()
	if refused >= listened()-1 {
		t.Errorf("the command has asked the Data API %d times with a token that had run out", refused)
	}
	if n := len(long.all()); n != 1 {
		t.Errorf("with a token that is good for ten minutes, the command has asked for %d in the first seconds", n)
	}
	calm.end()
	r.end()
	a.keeps(r.String() + r.err.Error())
}

// While the Auth API takes its time, the watch shows what changes.
func TestStaySignedInWatchDoesNotWait(t *testing.T) {
	t.Parallel()
	a := newStayAuth(t, 3)
	file, api := a.file(), a.gateway()
	things := &stayThings{api: api, coll: lookDataWord("")}
	things.put()
	answer := make(chan struct{})
	defer sync.OnceFunc(func() { close(answer) })()
	a.failsWith(func(_ http.ResponseWriter, _ *http.Request, nth int) bool {
		if nth == 2 {
			<-answer
		}
		return false
	})
	r := a.watch(api, file, things.coll)
	r.prints(watchDataLines("added", things.docs[0])...)
	a.asks(r, 2)
	r.prints(watchDataLines("added", things.put())...)
	answer <- struct{}{}
	first := api.all()[0].token
	for until := time.Now().Add(20 * time.Second); api.all()[len(api.all())-1].token == first; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("the command never listens with its second token: %v", r)
		}
	}
	r.prints(watchDataLines("added", things.put())...)
	r.quiet()
	r.end()
}

// stayAway are ways in which somebody can't be reached.
var stayAway = []struct {
	how  string
	fail func(w http.ResponseWriter, r *http.Request)
}{
	{"503", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "<html>no healthy upstream</html>", http.StatusServiceUnavailable)
	}},
	{"500", func(w http.ResponseWriter, _ *http.Request) {
		stayNo(w, http.StatusInternalServerError, "server_error", "internal error")
	}},
	{"hang up", func(w http.ResponseWriter, _ *http.Request) {
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}},
	{"break off", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"access_token": "`)
		w.(http.Flusher).Flush()
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}},
}

// If the Auth API can't be reached, the watch asks again as long as its token is good, and goes on
// meanwhile. It asks first when between half and a quarter of the token's time is left.
func TestStaySignedInWatchAsksAgain(t *testing.T) {
	t.Parallel()
	const life = 12 * time.Second // long enough for a machine that stands still for a second
	a := newStayAuth(t, 12)
	file, api := a.file(), a.gateway()
	things := &stayThings{api: api, coll: lookDataWord("")}
	things.put()
	at := rand.IntN(len(stayAway))
	a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
		if nth > 1 && a.all()[nth-1].left > life*3/20 {
			stayAway[(at+nth)%len(stayAway)].fail(w, r)
			return true
		}
		return false
	})
	r := a.watch(api, file, things.coll)
	r.prints(watchDataLines("added", things.docs[0])...)
	a.asks(r, 2)
	if left := a.all()[1].left; left > life*11/20 || left < life*4/20 {
		t.Errorf("a token for %v is good for %v more when the command asks for the next one, want between half and a quarter of its time", life, left)
	}
	r.prints(watchDataLines("added", things.put())...)
	first := api.all()[0].token
	for until := time.Now().Add(20 * time.Second); api.all()[len(api.all())-1].token == first; time.Sleep(time.Millisecond) {
		over := false
		select {
		case <-r.done:
			over = true
		default:
		}
		if over || time.Now().After(until) {
			t.Fatalf("the Auth API is there again before the first token has run out, and the command, which has asked %d times, never listens with the second one (it has ended: %v, %v): %v", len(a.all()), over, r.err, r)
		}
	}
	r.prints(watchDataLines("added", things.put())...)
	r.quiet()
	r.end()
	a.keeps(r.String() + r.err.Error())
	asked, pauses := a.all(), []time.Duration{}
	for i := 2; i < len(asked); i++ {
		pauses = append(pauses, asked[i].at.Sub(asked[i-1].at))
		if left := asked[i].left; left <= 0 {
			t.Errorf("the Auth API is there again when the token is good for %v more, and the command asks only %v after its end", life*3/20, -left)
		} else if left <= life*3/20 {
			break
		}
	}
	slices.Sort(pauses)
	if len(pauses) < 2 || pauses[len(pauses)/2] > life*2/20 {
		t.Errorf("while the Auth API is away the command waits %v before it asks again, want at most a twentieth of the %v that a token is good for", pauses, life)
	}
}

// If the Auth API stays away until the token has run out, that is the end, and not before.
func TestStaySignedInWatchEndsWithItsToken(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"away", "no answer"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			a := newStayAuth(t, 2)
			file, api := a.file(), a.gateway()
			things := &stayThings{api: api, coll: lookDataWord("")}
			things.put()
			hang, at := make(chan struct{}), rand.IntN(len(stayAway))
			defer close(hang)
			a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
				switch {
				case nth == 1:
					return false
				case how == "away":
					stayAway[(at+nth)%len(stayAway)].fail(w, r)
				default:
					<-hang
				}
				return true
			})
			r := a.watch(api, file, things.coll)
			r.prints(watchDataLines("added", things.docs[0])...)
			a.asks(r, 2)
			r.prints(watchDataLines("added", things.put())...)
			a.mu.Lock()
			end := a.newest
			a.mu.Unlock()
			a.ends(r, time.Until(end)+5*time.Second, "Auth API")
			if early := time.Until(end); early > 500*time.Millisecond {
				t.Errorf("the command ends %v before its token does", early)
			}
			if asked := a.all(); how == "away" {
				if len(asked) < 3 || len(asked) > 40 {
					t.Fatalf("the command has asked the Auth API %d times, want it to go on asking, with a pause each time", len(asked))
				}
				quickest := time.Hour
				for i := 2; i < len(asked); i++ {
					quickest = min(quickest, asked[i].at.Sub(asked[i-1].at))
				}
				if quickest > 500*time.Millisecond {
					t.Errorf("with a token for 2 s, the command waits %v before it asks again", quickest)
				}
			}
			if !a.saved(file) {
				t.Errorf("the file has another refresh token than before")
			}
		})
	}
}

// What else can keep a watch from its next token is the end of it too, at the latest when the
// token that it has runs out: the file is gone, or its place is when the new refresh token
// comes, or the Auth API points to another address, where the command doesn't go.
func TestStaySignedInWatchCantGoOn(t *testing.T) {
	t.Parallel()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the Auth API points to another address, and the command asks that: %s %s", r.Method, r.URL)
	}))
	defer elsewhere.Close()
	type watch struct {
		a    *stayAuth
		r    *watchDataRun
		says string
	}
	var watches []watch
	for _, why := range []string{"no file", "no place", "elsewhere"} {
		a := newStayAuth(t, 2)
		file, api := a.file(), a.gateway()
		things := &stayThings{api: api, coll: lookDataWord("")}
		things.put()
		gone := func() {
			if err := os.RemoveAll(filepath.Dir(file)); err != nil {
				t.Error(err)
			}
		}
		a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
			switch {
			case nth == 1:
				return false
			case why == "no place":
				gone()
				return false
			case why == "elsewhere":
				http.Redirect(w, r, elsewhere.URL+"/v1/token", http.StatusTemporaryRedirect)
			default:
				t.Errorf("the file is gone, and the command asks for a token")
			}
			return true
		})
		r := a.watch(api, file, things.coll)
		r.prints(watchDataLines("added", things.docs[0])...)
		says := file
		if why == "elsewhere" {
			says = "Auth API"
		}
		if why == "no file" {
			gone()
		}
		watches = append(watches, watch{a, r, says})
	}
	for _, w := range watches {
		w.a.ends(w.r, 10*time.Second, w.says)
	}
}

// When somebody says no, the watch says so and ends. When only the Data API does, it asks for
// one more token.
func TestStaySignedInWatchIsRefused(t *testing.T) {
	t.Parallel()
	for _, who := range []string{"the Auth API", "both", "the Data API while the Auth API is away", "the Data API now and then", "the Data API", "the Data API once it listens", "the rules"} {
		t.Run(who, func(t *testing.T) {
			t.Parallel()
			a := newStayAuth(t, 600)
			if who == "the Auth API" {
				a.life = 4 // so that it asks for the next one soon
			}
			file, api := a.file(), a.gateway()
			things := &stayThings{api: api, coll: lookDataWord("")}
			things.put()
			words := "forbidden: user disabled " + lookDataWord("")
			if who == "the Auth API" || who == "both" {
				a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
					if nth > 1 {
						stayNo(w, http.StatusForbidden, "access_denied", words+" "+r.PostForm.Get("refresh_token"))
					}
					return nth > 1
				})
			}
			if at := rand.IntN(len(stayAway)); who == "the Data API while the Auth API is away" {
				a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
					if nth > 1 {
						stayAway[(at+nth)%len(stayAway)].fail(w, r)
					}
					return nth > 1
				})
			}
			r := a.watch(api, file, things.coll)
			r.prints(watchDataLines("added", things.docs[0])...)
			var token string
			api.set(func() { token = api.token })
			if who == "the Data API" || who == "the Data API once it listens" {
				gateway := api.fails
				api.set(func() {
					api.fails = func(w http.ResponseWriter, r *http.Request) bool {
						gateway(httptest.NewRecorder(), r)
						says := "invalid token " + r.Header.Get("Authorization")
						if who == "the Data API" {
							lookDataFail(w, http.StatusUnauthorized, says)
							return true
						}
						w.Header().Set("Content-Type", "text/event-stream")
						(&watchDataStream{w: w}).send("error", "1", map[string]any{"error": says, "status": http.StatusUnauthorized})
						return true
					}
				})
			}
			refuse := func() {
				a.set(func() { clear(a.good) })
				api.last("error", map[string]any{"error": "invalid token " + token, "status": http.StatusUnauthorized})
			}
			most := 2
			switch who {
			case "the Data API now and then":
				for i := range 3 {
					refuse()
					api.waits(r, 2+i)
					r.prints(watchDataLines("added", things.put())...)
				}
				r.quiet()
				if n := len(a.all()); n != 4 {
					t.Errorf("the Data API has refused three tokens that it had taken before, and the command has asked for %d", n)
				}
				r.end()
				return
			case "the rules":
				api.last("error", map[string]any{"error": words, "status": http.StatusForbidden})
				a.ends(r, 15*time.Second, words)
				if n := len(a.all()); n != 1 {
					t.Errorf("the rules forbid it, and the command has asked for %d tokens", n)
				}
				return
			case "the Data API", "the Data API once it listens":
				refuse()
				a.ends(r, 15*time.Second)
				if said := r.err.Error(); !strings.Contains(said, "401") && !strings.Contains(said, "invalid token") {
					t.Errorf("the command ends with %q, want what the Data API said", said)
				}
				most = 3
			case "the Data API while the Auth API is away":
				refuse()
				a.ends(r, 15*time.Second)
				most = 3
			default:
				if who == "both" {
					refuse()
				}
				a.ends(r, 15*time.Second, words)
				a.mu.Lock()
				if time.Now().After(a.newest) {
					t.Errorf("the Auth API has said no, and the command goes on until its token has run out")
				}
				a.mu.Unlock()
			}
			if n := len(a.all()); n < 2 || n > most {
				t.Errorf("the command has asked for a token %d times, want one more than at its start", n)
			}
			if n := len(api.all()); n > 5 {
				t.Errorf("the command has asked the Data API %d times", n)
			}
			a.keeps(r.String())
		})
	}
}

// stayProgram is the program itself, under way.
type stayProgram struct {
	t           *testing.T
	cmd         *exec.Cmd
	out, errOut watchDataOut
	ended       chan error
}

func startStayProgram(t *testing.T, env []string, args ...string) *stayProgram {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &stayProgram{t: t, cmd: exec.CommandContext(t.Context(), self, args...), ended: make(chan error, 1)}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FLYERBASE_") {
			p.cmd.Env = append(p.cmd.Env, kv)
		}
	}
	p.cmd.Env = append(append(p.cmd.Env, lookDataEnv+"=1", "GORACE=atexit_sleep_ms=0"), env...)
	p.cmd.Stdout, p.cmd.Stderr = &p.out, &p.errOut
	// A shell that runs the tests in the background has Ctrl-C ignored, also for what they start.
	heard := make(chan os.Signal, 1)
	signal.Notify(heard, syscall.SIGINT)
	defer signal.Stop(heard)
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.ended <- p.cmd.Wait() }()
	return p
}

// prints waits until the program has printed all this and nothing else.
func (p *stayProgram) prints(want string) {
	p.t.Helper()
	for until := time.Now().Add(20 * time.Second); p.out.String() != want; time.Sleep(time.Millisecond) {
		if len(p.ended) > 0 || time.Now().After(until) {
			_ = p.cmd.Process.Kill()
			p.t.Fatalf("the program has printed %q and %q (it has ended: %v), want %q", p.out.String(), p.errOut.String(), len(p.ended) > 0, want)
		}
	}
}

func (p *stayProgram) signal(s os.Signal) {
	p.t.Helper()
	if err := p.cmd.Process.Signal(s); err != nil {
		p.t.Fatal(err)
	}
}

// stops ends the program with Ctrl-C, which is no error.
func (p *stayProgram) stops() {
	p.t.Helper()
	p.signal(syscall.SIGINT)
	select {
	case err := <-p.ended:
		if err != nil || p.errOut.String() != "" {
			p.t.Errorf("after Ctrl-C the program ends with %v and says %q, want no error", err, p.errOut.String())
		}
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		p.t.Errorf("10 s after Ctrl-C the program still goes on")
	}
}

// A computer can sleep past the end of a token. After that the watch gets a new one and goes on.
func TestStaySignedInWatchAfterASleep(t *testing.T) {
	t.Parallel()
	a := newStayAuth(t, 2)
	file, api := a.file(), a.gateway()
	doc := lookDataWord("") + "/" + lookDataWord("")
	api.put(doc, map[string]any{"n": 1})
	p := startStayProgram(t, []string{"FLYERBASE_DATA_URL=" + api.URL + api.at, "FLYERBASE_AUTH_URL=" + a.URL + a.at}, lookDataFlags("watch", doc, []string{"-refresh-token-file", file})...)
	seen := "added\t" + doc + "\t{\"n\":1}\n"
	p.prints(seen)
	p.signal(syscall.SIGSTOP)
	a.mu.Lock()
	end := a.newest
	a.mu.Unlock()
	time.Sleep(time.Until(end) + 300*time.Millisecond)
	api.put(doc, map[string]any{"n": 2})
	p.signal(syscall.SIGCONT)
	seen += "changed\t" + doc + "\t{\"n\":2}\n"
	p.prints(seen)
	if !a.saved(file) {
		t.Errorf("the file doesn't have the newest refresh token")
	}
	p.stops()
	p.prints(seen)
}

// Ctrl-C ends a watch also while it waits for the Auth API.
func TestStaySignedInWatchInterrupted(t *testing.T) {
	t.Parallel()
	a := newStayAuth(t, 2)
	file, api := a.file(), a.gateway()
	doc := lookDataWord("") + "/" + lookDataWord("")
	api.put(doc, map[string]any{"n": 1})
	hang, there := make(chan struct{}), make(chan struct{})
	defer close(hang)
	a.failsWith(func(_ http.ResponseWriter, _ *http.Request, nth int) bool {
		if nth == 2 {
			close(there)
			<-hang
		}
		return nth > 1
	})
	p := startStayProgram(t, []string{"FLYERBASE_DATA_URL=" + api.URL + api.at}, lookDataFlags("watch", doc, a.flags(file)...)...)
	p.prints("added\t" + doc + "\t{\"n\":1}\n")
	select {
	case <-there:
	case <-time.After(20 * time.Second):
		t.Fatal("the program doesn't ask for its second token")
	}
	p.stops()
	p.prints("added\t" + doc + "\t{\"n\":1}\n")

	// At its start it has nothing to end in good order, so how it ends is its own affair.
	first := newStayAuth(t, 2)
	asks := make(chan struct{})
	first.failsWith(func(_ http.ResponseWriter, _ *http.Request, _ int) bool {
		close(asks)
		<-hang
		return true
	})
	p = startStayProgram(t, []string{"FLYERBASE_DATA_URL=" + api.URL + api.at}, lookDataFlags("watch", doc, first.flags(first.file())...)...)
	select {
	case <-asks:
	case <-time.After(20 * time.Second):
		t.Fatal("the program doesn't ask for a token")
	}
	p.signal(syscall.SIGINT)
	select {
	case err := <-p.ended:
		t.Logf("after Ctrl-C at its start the program ends with %v", err)
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Errorf("the program waits for its first token, and goes on 10 s after Ctrl-C")
	}
}

// stayData stands in for the Data API: it answers what one command asks.
type stayData struct {
	*httptest.Server
	a     *stayAuth
	file  string // which has to have the newest refresh token by then, if it is set
	mu    sync.Mutex
	asked []string // the tokens
	docs  int      // how many documents a list has
}

func (a *stayAuth) data() *stayData {
	a.t.Helper()
	d := &stayData{a: a, docs: 130}
	d.Server = httptest.NewServer(d)
	a.t.Cleanup(d.Close)
	return d
}

func (d *stayData) tokens() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.asked)
}

func (d *stayData) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		d.a.t.Error(err)
	}
	d.a.sees(r, body)
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	d.mu.Lock()
	d.asked = append(d.asked, token)
	d.mu.Unlock()
	if d.file != "" && !d.a.saved(d.file) {
		d.a.t.Errorf("the command asks the Data API for %s %s before the file has the new refresh token", r.Method, r.URL)
	}
	if d.a.left(token) <= 0 {
		lookDataFail(w, http.StatusUnauthorized, "invalid token "+token)
		return
	}
	path, one := strings.CutPrefix(r.URL.Path, "/v1/documents/")
	doc := func(path string) map[string]any {
		return map[string]any{"path": path, "data": map[string]any{"title": path}, "version": 41, "createTime": "2026-01-02T03:04:05Z", "updateTime": "2026-01-02T03:04:05Z"}
	}
	switch {
	case one && r.Method == http.MethodGet && strings.HasSuffix(path, "/none"):
		lookDataFail(w, http.StatusNotFound, "not found "+token)
	case one && r.Method == http.MethodGet:
		lookDataReply(w, http.StatusOK, doc(path))
	case one:
		lookDataReply(w, http.StatusOK, map[string]any{"path": path, "version": 42})
	case r.URL.Path == "/v1/query" && r.Method == http.MethodPost:
		var q struct {
			Collection string `json:"collection"`
			StartAfter string `json:"startAfter"`
		}
		if err := json.Unmarshal(body, &q); err != nil {
			d.a.t.Error(err)
		}
		from := 0
		_, _ = fmt.Sscan(q.StartAfter, &from)
		page := map[string]any{"readAt": 41}
		docs := []map[string]any{}
		for i := from; i < min(from+100, d.docs); i++ {
			docs = append(docs, doc(fmt.Sprintf("%s/d%d", q.Collection, i)))
		}
		if from+100 < d.docs {
			page["nextCursor"] = fmt.Sprint(from + 100)
		}
		page["documents"] = docs
		lookDataReply(w, http.StatusOK, page)
	default:
		d.a.t.Errorf("the command asks the Data API for %s %s", r.Method, r.URL)
		lookDataFail(w, http.StatusNotFound, "no such route")
	}
}

// Every command but history gets a token when it starts, with the refresh token in the file, and
// does then what it does with a token.
func TestStaySignedInOtherCommands(t *testing.T) {
	a := newStayAuth(t, 60)
	d, file := a.data(), a.file()
	wrong := []string{"FLYERBASE_TOKEN=" + lookDataWord("wrong."), "FLYERBASE_DATA_URL=" + d.URL}
	coll := lookDataWord("")
	for i, c := range []struct {
		command, path string
		fields        []string
		requests      int
		fails         bool
	}{
		{"get", coll + "/a", nil, 1, false},
		{"list", coll, nil, 2, false},
		{"set", coll + "/b", []string{`{"n": 1}`}, 1, false},
		{"update", coll + "/c", []string{`{"n": 1}`}, 1, false},
		{"delete", coll + "/d", nil, 1, false},
		{"get", coll + "/none", nil, 1, true},
	} {
		var token string
		a.set(func() { token = a.give() })
		d.file = ""
		with := func(flags ...[]string) []string {
			args := lookDataFlags(c.command, c.path, flags...)
			at := slices.Index(args, c.path) + 1
			return slices.Insert(args, at, c.fields...)
		}
		want := lookData(t, wrong, with([]string{"-token-file", watchDataTokenFile(t, token)})...)
		d.file = file
		run := lookData
		if i%2 == 0 {
			run = lookDataProgram
		}
		asked, before := len(a.all()), len(d.tokens())
		got := run(t, wrong, with(a.flags(file)...)...)
		if got.stdout != want.stdout || got.exit != want.exit || (got.exit != 0) != c.fails || !c.fails && got.stdout == "" {
			t.Errorf("with -refresh-token-file, %.2000v\nand with a token, %.2000v", got, want)
		}
		if c.fails && !strings.Contains(got.stderr, "does not exist") {
			t.Errorf("%v, want it to say that %s does not exist", got, c.path)
		}
		a.keeps(got.String())
		if n := len(a.all()) - asked; n != 1 {
			t.Errorf("%s asks for a token %d times, want once", c.command, n)
		}
		sent := d.tokens()[before:]
		if len(sent) != c.requests || len(slices.Compact(slices.Clone(sent))) != 1 || sent[0] == token {
			t.Errorf("%s sends %d requests with the tokens %q, want %d with its new one", c.command, len(sent), sent, c.requests)
		}
		if !a.saved(file) {
			t.Fatalf("after %s the file doesn't have the new refresh token", c.command)
		}
	}
}

// The file is replaced as a whole, stays as private as it was, and is left alone if there is
// nothing new for it. If it can't have the new refresh token, that is an error.
func TestStaySignedInFile(t *testing.T) {
	a := newStayAuth(t, 60)
	d := a.data()
	env := []string{"FLYERBASE_DATA_URL=" + d.URL, "FLYERBASE_AUTH_URL=" + a.URL + a.at}
	get := func(file string) lookDataRun {
		t.Helper()
		r := lookData(t, env, lookDataFlags("get", "posts/p1", []string{"-refresh-token-file", file})...)
		a.keeps(r.String())
		return r
	}
	for _, mode := range []os.FileMode{0o600, 0o640, 0o400} {
		file := a.file()
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		old, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		was, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if r := get(file); r.exit != 0 {
			t.Fatal(r)
		}
		if !a.saved(file) {
			t.Errorf("the file doesn't have the new refresh token")
		}
		if b, err := io.ReadAll(old); err != nil || !bytes.Equal(b, was) {
			t.Errorf("the old file has been written to, so that a crash can leave half a token: %d bytes, %v", len(b), err)
		}
		_ = old.Close()
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if more := info.Mode().Perm() & 0o077 &^ mode; more != 0 {
			t.Errorf("the file had the mode %v and has %v now, so others can read it", mode, info.Mode())
		}
		if left, err := os.ReadDir(filepath.Dir(file)); err != nil || len(left) != 1 {
			t.Errorf("beside the file there is something else now: %v, %v", left, err)
		}
	}
	// in runs the program in the file's directory, after something that a shell does.
	in := func(file, first string, more ...string) lookDataRun {
		t.Helper()
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		args := lookDataFlags("get", "posts/p1", []string{"-refresh-token-file", filepath.Base(file)})
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", first + `; exec "$0" "$@"`, self}, args...)...)
		cmd.Dir = filepath.Dir(file)
		cmd.Env = append(append(append(os.Environ(), lookDataEnv+"=1", "GORACE=atexit_sleep_ms=0"), env...), more...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		r := lookDataRun{args: args, stdout: stdout.String(), stderr: stderr.String(), exit: cmd.ProcessState.ExitCode()}
		a.keeps(r.String())
		return r
	}
	// The place for temporary files can be on another disk, or nowhere.
	file := a.file()
	if r := in(file, ":", "TMPDIR="+filepath.Join(t.TempDir(), "missing")); r.exit != 0 || !a.saved(file) {
		t.Errorf("the new refresh token is in the file: %v, and %v", a.saved(file), r)
	}
	// A program that may not write a single byte to a file breaks off in the middle of it.
	file = a.file()
	was, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	before := len(d.tokens())
	r := in(file, "ulimit -f 0")
	if is, err := os.ReadFile(file); err != nil || !bytes.Equal(is, was) {
		t.Errorf("the program breaks off while it writes, and of the %d bytes in the file %d are left: %v", len(was), len(is), err)
	}
	if r.exit == 0 || r.stdout != "" || len(d.tokens()) != before {
		t.Errorf("the new refresh token isn't in the file, and the command goes on: %v", r)
	}
	for _, how := range []string{"same", "none"} {
		a.set(func() { a.same, a.silent = true, how == "none" })
		file := a.file()
		was, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if r := get(file); r.exit != 0 {
			t.Fatal(r)
		}
		is, err := os.Stat(file)
		if err != nil || !os.SameFile(was, is) || !is.ModTime().Equal(was.ModTime()) {
			t.Errorf("the Auth API gives no new refresh token (%s), and the file is written all the same: %v", how, err)
		}
	}
	a.set(func() { a.same, a.silent = false, false })

	file = a.file()
	a.failsWith(func(http.ResponseWriter, *http.Request, int) bool {
		if err := os.RemoveAll(filepath.Dir(file)); err != nil {
			t.Error(err)
		}
		return false
	})
	before = len(d.tokens())
	if r := get(file); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, file) || len(d.tokens()) != before {
		t.Errorf("the file is gone when the new refresh token comes, and the command asks the Data API %d times: %v", len(d.tokens())-before, r)
	}
	a.failsWith(nil)

	asked := len(a.all())
	missing := filepath.Join(t.TempDir(), "missing")
	files := map[string]string{"": "", missing: "", t.TempDir(): ""}
	for _, text := range []string{"", " \r\n", "two words", "a\nb"} {
		files[watchDataTokenFile(t, text)] = text
	}
	for name, text := range files {
		r := get(name)
		if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, name) || strings.TrimSpace(text) != "" && strings.Contains(r.stderr, text) {
			t.Errorf("a file %q with %q is no refresh token, want an error that names it and not what is in it: %v", name, text, r)
		}
	}
	if len(a.all()) != asked || len(d.tokens()) != before {
		t.Errorf("without a refresh token the command asks somebody all the same")
	}
}

// At its start, every command ends with an error if it gets no token, and the Data API hears
// nothing. The refresh token goes nowhere but to the Auth API's own address.
func TestStaySignedInRefusedAtTheStart(t *testing.T) {
	a := newStayAuth(t, 60)
	d, file := a.data(), a.file()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the Auth API points to another address, and the command asks that: %s %s", r.Method, r.URL)
		a.mu.Lock()
		defer a.mu.Unlock()
		lookDataReply(w, http.StatusOK, map[string]any{"access_token": a.give(), "token_type": "Bearer", "expires_in": 60})
	}))
	defer elsewhere.Close()
	words := lookDataWord("because ")
	no := func(status int, code string) func(w http.ResponseWriter, r *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			stayNo(w, status, code, words+" "+r.PostForm.Get("refresh_token"))
		}
	}
	points := func(status int) func(w http.ResponseWriter, r *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/v1/token?of="+r.PostForm.Get("refresh_token"), status)
		}
	}
	type answer struct {
		says string
		fail func(w http.ResponseWriter, r *http.Request)
	}
	answers := []answer{
		{words, no(http.StatusUnauthorized, "invalid_grant")}, {words, no(http.StatusForbidden, "access_denied")}, {words, no(http.StatusBadRequest, "invalid_request")},
		{"Auth API", points(http.StatusMovedPermanently)}, {"Auth API", points(http.StatusFound)}, {"Auth API", points(http.StatusSeeOther)},
		{"Auth API", points(http.StatusTemporaryRedirect)}, {"Auth API", points(http.StatusPermanentRedirect)},
		{"Auth API", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>Welcome</html>") }},
		{"Auth API", func(w http.ResponseWriter, _ *http.Request) { lookDataReply(w, http.StatusOK, map[string]any{}) }},
	}
	for _, away := range stayAway {
		answers = append(answers, answer{"Auth API", away.fail})
	}
	fields := file + ".json"
	if err := os.WriteFile(fields, []byte(`{"n": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Nobody at all is at the last address.
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	answers = append(answers, answer{"Auth API", nil})
	for i, c := range answers {
		for _, command := range []string{"get", "list", "watch", "set", "update", "delete"} {
			path, flags, want := "posts/p1", a.flags(file), 1
			if command == "list" {
				path = "posts"
			}
			if c.fail == nil {
				flags[1][1], want = gone.URL, 0
			}
			a.failsWith(func(w http.ResponseWriter, r *http.Request, _ int) bool {
				c.fail(w, r)
				return true
			})
			if flags = append(flags, []string{"-url", d.URL}); command == "set" || command == "update" {
				flags = append(flags, []string{"-file", fields})
			}
			asked, began := len(a.all()), time.Now()
			r := lookData(t, nil, lookDataFlags(command, path, flags...)...)
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, c.says) {
				t.Errorf("answer %d of the Auth API: %v, want an error with %q", i, r, c.says)
			}
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("answer %d of the Auth API: the command takes %v to say so", i, took)
			}
			a.keeps(r.String())
			if n := len(a.all()) - asked; n != want {
				t.Errorf("answer %d of the Auth API: the command asks %d times, want %d: %v", i, n, want, r)
			}
		}
	}
	if n := len(d.tokens()); n != 0 {
		t.Errorf("without a token the commands have asked the Data API %d times", n)
	}
	if !a.saved(file) {
		t.Errorf("the file has changed, though there was no new refresh token")
	}
}

func TestStaySignedInFlags(t *testing.T) {
	a := newStayAuth(t, 60)
	d, file := a.data(), a.file()
	at, data := a.URL+a.at, "FLYERBASE_DATA_URL="+d.URL
	nobody := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the command asks an address that a flag overrules: %s %s", r.Method, r.URL)
	}))
	defer nobody.Close()

	var given string
	a.set(func() { given = a.give() })
	token := watchDataTokenFile(t, given)
	for _, c := range []struct {
		env, flags []string
		names      []string // what the error has to name
	}{
		{nil, []string{"-refresh-token-file", file, "-auth-url", at, "-token-file", token}, []string{"-refresh-token-file", "-token-file"}},
		{[]string{"FLYERBASE_AUTH_URL=" + at}, []string{"-token-file=", "-refresh-token-file", file}, []string{"-refresh-token-file", "-token-file"}},
		{nil, []string{"-refresh-token-file", file}, []string{"-auth-url", "FLYERBASE_AUTH_URL"}},
		{[]string{"FLYERBASE_AUTH_URL="}, []string{"-refresh-token-file", file}, []string{"-auth-url", "FLYERBASE_AUTH_URL"}},
		{[]string{"FLYERBASE_AUTH_URL=" + at}, []string{"-refresh-token-file", file, "-auth-url="}, []string{"-auth-url"}},
		{nil, []string{"-refresh-token-file", file, "-auth-url", "auth.example.com"}, []string{"auth.example.com"}},
		{nil, []string{"-auth-url", at}, []string{"-refresh-token-file"}},
		{nil, []string{"-auth-url", at, "-token-file", token}, []string{"-refresh-token-file"}},
	} {
		for _, command := range []string{"get", "watch"} {
			args := append([]string{"data", command, "posts/p1"}, c.flags...)
			r := lookData(t, append(c.env, data), args...)
			if r.exit != 1 || r.stdout != "" {
				t.Errorf("with %q, %v, want an error", c.env, r)
			}
			for _, name := range c.names {
				if !strings.Contains(r.stderr, name) {
					t.Errorf("with %q, %v, want an error that names %s", c.env, r, name)
				}
			}
		}
	}
	for _, flag := range []string{"-refresh-token-file=" + file, "-auth-url=" + at} {
		r := lookData(t, []string{data}, "data", "history", flag, "posts/p1")
		if name, _, _ := strings.Cut(flag, "="); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, name) {
			t.Errorf("%v, want history to refuse %s", r, name)
		}
	}
	if len(a.all())+len(d.tokens()) > 0 {
		t.Fatalf("commands that make no sense have asked the Auth API %d times and the Data API %d times", len(a.all()), len(d.tokens()))
	}

	// A flag counts more than the environment, and that address alone changes nothing.
	for _, env := range [][]string{{"FLYERBASE_AUTH_URL=" + nobody.URL, "FLYERBASE_TOKEN=" + given}, {"FLYERBASE_TOKEN=a b"}} {
		before := len(d.tokens())
		if r := lookData(t, append(env, data), lookDataFlags("get", "posts/p1", a.flags(file)...)...); r.exit != 0 || d.tokens()[before] == given {
			t.Errorf("with %q, %v, want it to ask for a token at %s", env, r, at)
		}
	}
	for _, env := range [][]string{{"FLYERBASE_TOKEN=" + given}, {"FLYERBASE_TOKEN=x"}} {
		flags := []string{}
		if env[0] == "FLYERBASE_TOKEN=x" {
			flags = []string{"-token-file", token}
		}
		before := len(d.tokens())
		r := lookData(t, append(env, data, "FLYERBASE_AUTH_URL="+nobody.URL), append([]string{"data", "get", "posts/p1"}, flags...)...)
		if r.exit != 0 || d.tokens()[before] != given {
			t.Errorf("with a token as today and $FLYERBASE_AUTH_URL set, %v", r)
		}
	}
}

// The Auth API itself, with somebody who gets blocked.
func TestStaySignedInWithTheAuthAPI(t *testing.T) {
	_, js := testenv.NATS(t)
	project := "p" + lookDataWord("")
	dir := &auth.Directory{JS: js, Project: project, Env: "dev", Source: "//auth/" + project + "/dev"}
	if err := dir.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	keys, err := auth.EphemeralKeys("k1")
	if err != nil {
		t.Fatal(err)
	}
	issuer := &auth.Issuer{URL: "https://auth." + project + ".test", Audience: project, Keys: keys, TTL: 15 * time.Minute, RefreshTTL: time.Hour}
	svc := &auth.Service{Project: project, Env: "dev", Issuer: issuer, Upstream: &auth.Verifier{}, Dir: dir, Hooks: &auth.Hooks{}, Config: &auth.Config{}}
	api := httptest.NewServer(svc.Handler())
	defer api.Close()
	who, err := svc.SignInAnonymously(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	file := watchDataTokenFile(t, who.RefreshToken)
	asked := 0
	data := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		c, err := issuer.Verify(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil || c.Subject != who.UID {
			t.Errorf("the command's token isn't one of %s: %v, %v", who.UID, c, err)
		}
		lookDataReply(w, http.StatusOK, map[string]any{"path": "posts/p1", "data": map[string]any{"n": asked}, "version": 1})
	}))
	defer data.Close()
	get := func() lookDataRun {
		return lookData(t, []string{"FLYERBASE_DATA_URL=" + data.URL, "FLYERBASE_AUTH_URL=" + api.URL}, "data", "get", "posts/p1", "-refresh-token-file", file)
	}
	for range 2 { // the second one with what the first one has left in the file
		if r := get(); r.exit != 0 {
			t.Fatal(r)
		}
	}
	if _, _, err := dir.Block(t.Context(), who.UID, true, event.Origin{AuthType: event.AuthSystem, AuthID: "test", Sensitivity: event.Internal}); err != nil {
		t.Fatal(err)
	}
	if r := get(); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "user disabled") || asked != 2 {
		t.Errorf("somebody blocked asks for a document: %v (the Data API was asked %d times)", r, asked)
	}
}

func TestStaySignedInHelp(t *testing.T) {
	var help bytes.Buffer
	if err := dataCmd([]string{"-h"}, io.Discard, &help); err != nil {
		t.Fatal(err)
	}
	docs, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	visible := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, section, _ := strings.Cut(visible, "\n## From a terminal\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range map[string]string{"flyerbase data -h": help.String(), "docs/data-api.md, under From a terminal,": section} {
		for _, name := range []string{"-refresh-token-file", "-auth-url", "FLYERBASE_AUTH_URL"} {
			if !regexp.MustCompile(`(^|[^\w-])` + name + `\b`).MatchString(text) {
				t.Errorf("%s doesn't name %s", where, name)
			}
		}
	}
}

func TestStaySignedInDemo(t *testing.T) {
	a := newStayAuth(t, 2)
	file, api := a.file(), a.gateway()
	api.put("posts/p1", map[string]any{"title": "Jazz night"})
	began := time.Now()
	fmt.Println("Here a token is good for 2 seconds. In a real project it is a quarter of an hour.")
	fmt.Println("\n> flyerbase data watch posts -auth-url https://auth.example.com -refresh-token-file refresh.txt")
	r := a.watch(api, file, "posts")
	shown := 0
	show := func() {
		r.next(1)
		lines := strings.SplitAfter(r.out.String(), "\n")
		for ; shown < r.read; shown++ {
			fmt.Printf("%4.1f s  %s", time.Since(began).Seconds(), strings.ReplaceAll(lines[shown], "\t", "  "))
		}
	}
	show()
	for i, title := range []string{"Book fair", "Flea market"} {
		time.Sleep(time.Until(began.Add(time.Duration(i+1) * 1200 * time.Millisecond)))
		api.put(fmt.Sprintf("posts/p%d", i+2), map[string]any{"title": title})
		show()
	}
	tokens := map[string]bool{}
	for _, asked := range api.all() {
		tokens[asked.token] = true
	}
	for until := time.Now().Add(5 * time.Second); !a.saved(file) && time.Now().Before(until); { // it may be about to get the next one
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Printf("\nUntil now the watch has used %d tokens. refresh.txt has the newest refresh token: %v\n", len(tokens), a.saved(file))
	if len(tokens) < 2 || !a.saved(file) {
		t.Errorf("the watch has used %d tokens after %v", len(tokens), time.Since(began))
	}
	r.quiet()
	r.end()
}
