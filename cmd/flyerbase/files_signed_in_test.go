package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// The tests of the roadmap's item stay-signed-in-while-you-work-with-files: flyerbase storage with
// -refresh-token-file and -auth-url. The Auth API is a stayAuth, and the Storage API and its store
// are those of a filesWorld.

// signedFiles is a Storage API that takes the tokens of that Auth API.
type signedFiles struct {
	*filesWorld
	a    *stayAuth
	page int // how much a page of a listing has, if it isn't 0

	// These are guarded by the world's mu.
	over  map[string]bool // tokens that the Storage API takes no more
	last  map[string]bool // tokens that it takes once more
	sent  []string        // the token of each request that it got
	pages []string        // the pageToken of each page that it was asked for, in that order
	// first can do something, or answer, before the Storage API looks at a request's token. page is
	// the page of a listing that it is for, from 0 on.
	first func(rw http.ResponseWriter, token string, page int) (answered bool)
}

func newSignedFiles(t *testing.T, life int) *signedFiles {
	t.Helper()
	s := &signedFiles{filesWorld: newFilesWorld(t), a: newStayAuth(t, life), over: map[string]bool{}, last: map[string]bool{}}
	s.a.Config.Handler = s.onlyTheRefreshToken(s.a)
	s.instead(s.takes)
	s.storeInstead(func(_ http.ResponseWriter, r *http.Request, _ filesObject) bool {
		s.a.set(func() {
			for _, secret := range s.a.secrets {
				if strings.Contains(fmt.Sprint(r.URL, r.Header), secret) {
					t.Errorf("the store gets a token: %v %v", r.URL, r.Header)
				}
			}
		})
		return false
	})
	return s
}

// onlyTheRefreshToken wants no token in a request to the Auth API but the one refresh token in its
// form, where it belongs.
func (s *signedFiles) onlyTheRefreshToken(api http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			s.t.Errorf("the request for a token breaks off: %v", err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		form, _ := url.ParseQuery(string(body))
		if n := len(form["refresh_token"]); n != 1 {
			s.t.Errorf("the request for a token has %d refresh tokens in its form, want one", n)
		}
		form.Del("refresh_token")
		said := fmt.Sprint(r.URL, r.Header, form)
		s.a.set(func() {
			for _, secret := range s.a.secrets {
				if strings.Contains(said, secret) {
					s.t.Errorf("the Auth API gets a token that isn't for it: %s", said)
				}
			}
		})
		if got := r.Header.Get("Authorization"); got != "" {
			s.t.Errorf("the request for a token has the header Authorization: %s", got)
		}
		api.ServeHTTP(w, r)
	})
}

// takes answers for the Storage API unless the request has a token that is good. If it has one, the
// API gets the token that it knows.
func (s *signedFiles) takes(rw http.ResponseWriter, r *http.Request) bool {
	s.a.sees(r, nil)
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	var last, kept string
	var known bool
	s.a.set(func() { last, kept = s.a.last, s.a.kept; _, known = s.a.good[token] })
	if token == last && kept != "" && !s.a.saved(kept) {
		s.a.set(func() { last = s.a.last })
		if token == last { // or else there is a newer one by now
			s.t.Errorf("the command asks the Storage API for %s %s before the file has the new refresh token", r.Method, r.URL)
		}
	}
	q := r.URL.Query()
	s.mu.Lock()
	s.sent = append(s.sent, token)
	page := slices.Index(s.pages, q.Get("pageToken"))
	if page < 0 {
		page = len(s.pages)
		s.pages = append(s.pages, q.Get("pageToken"))
	}
	first, tooOften := s.first, len(s.sent) > 500
	s.mu.Unlock()
	if tooOften { // or else a command that never gives up goes on for ever
		filesAnswer(rw, http.StatusInternalServerError, `{"error":"asked too often"}`)
		return true
	}
	if first != nil && first(rw, token, page) {
		return true
	}
	s.mu.Lock()
	over := s.over[token]
	s.over[token] = over || s.last[token]
	sent := slices.Compact(slices.Clone(s.sent))
	s.mu.Unlock()
	if over || !known {
		filesAnswer(rw, http.StatusUnauthorized, `{"error":"invalid token `+strings.Join(sent, ", before that ")+`, or `+url.QueryEscape(token)+`"}`)
		return true
	}
	if s.page > 0 && q.Has("pageSize") {
		q.Set("pageSize", strconv.Itoa(s.page))
		r.URL.RawQuery = q.Encode()
	}
	r.Header.Set("Authorization", "Bearer "+s.token)
	return false
}

// ends is the end of a token for the Storage API.
func (s *signedFiles) ends(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over[token] = true
}

// outlasts has the answer to a request take longer than its token is good.
func (s *signedFiles) outlasts(token string) {
	time.Sleep(s.a.left(token) + 200*time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last[token] = true
}

// tokens are those of the requests since the last call.
func (s *signedFiles) tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent, s.pages = nil, nil
	return sent
}

// does what flyerbase storage does with these arguments, and of FLYERBASE_* with only these
// variables: in this process, or as a program of its own.
func (s *signedFiles) does(program bool, env []string, args ...string) (r lookDataRun) {
	s.t.Helper()
	if program {
		dir, err := os.Getwd()
		if err != nil {
			s.t.Fatal(err)
		}
		p := startStayProgram(s.t, append(env, "PWD="+dir), append([]string{"storage"}, args...)...)
		select {
		case err := <-p.ended:
			if p.cmd.ProcessState == nil {
				s.t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			_ = p.cmd.Process.Kill()
			s.t.Fatalf("after 30 s the program still goes on: %q %q", p.out.String(), p.errOut.String())
		}
		r = lookDataRun{args: p.cmd.Args[1:], stdout: p.out.String(), stderr: p.errOut.String(), exit: p.cmd.ProcessState.ExitCode()}
	} else {
		r = s.here(env, args)
	}
	r.quiet(s.t)
	s.a.keeps(r.String())
	if strings.Contains(r.String(), s.store.secret) {
		s.t.Errorf("the command prints the signature of an address: %v", r)
	}
	return r
}

func (s *signedFiles) here(env, args []string) lookDataRun {
	s.t.Helper()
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
		f, err := os.Create(filepath.Join(s.t.TempDir(), "out"))
		if err != nil {
			s.t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		files[i] = f
	}
	r := lookDataRun{args: append([]string{"storage"}, args...)}
	func() {
		stdout, stderr := os.Stdout, os.Stderr
		defer func() { os.Stdout, os.Stderr = stdout, stderr }()
		os.Stdout, os.Stderr = files[0], files[1]
		ended := make(chan error, 1)
		go func() { ended <- storageCmd(slices.Clone(args), files[0], nil, nil) }()
		select {
		case err := <-ended:
			if err != nil { // as in main
				_, _ = fmt.Fprintln(os.Stderr, "flyerbase storage:", err)
				r.exit = 1
			}
		case <-time.After(time.Minute): // nothing here can stop it, and it would hold up the tests until their time is over
			panic(fmt.Sprintf("after a minute flyerbase %q still goes on", r.args))
		}
	}()
	for i, to := range []*string{&r.stdout, &r.stderr} {
		b, err := os.ReadFile(files[i].Name())
		if err != nil {
			s.t.Fatal(err)
		}
		*to = string(b)
	}
	return r
}

// writesNothing runs flyerbase storage as a program that can't write into any file.
func (s *signedFiles) writesNothing(args ...string) lookDataRun {
	s.t.Helper()
	self, err := os.Executable()
	if err != nil {
		s.t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(s.t.Context(), 30*time.Second)
	defer stop()
	cmd := exec.CommandContext(ctx, "sh", append([]string{"-c", `ulimit -f 0 && exec "$0" "$@"`, self, "storage"}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "FLYERBASE_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, lookDataEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_STORAGE_URL="+s.url, "FLYERBASE_AUTH_URL="+s.a.URL+s.a.at)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); cmd.ProcessState == nil {
		s.t.Fatal(err)
	}
	r := lookDataRun{args: cmd.Args[3:], stdout: out.String(), stderr: errOut.String(), exit: cmd.ProcessState.ExitCode()}
	r.quiet(s.t)
	s.a.keeps(r.String())
	return r
}

// signedArgs puts flags anywhere between the arguments, each with its value in one word or in two.
// Flags among the arguments are one word.
func signedArgs(args []string, flags ...[]string) []string {
	args = slices.Clone(args)
	var at []int // where the arguments begin, so that no flag parts another one from its value
	words := make([][]string, 0, len(args)+len(flags))
	for _, a := range args {
		words = append(words, []string{a})
	}
	for _, f := range flags {
		if rand.IntN(2) == 0 {
			f = []string{"-" + f[0], f[1]}
		} else if rand.IntN(2) == 0 {
			f = []string{f[0] + "=" + f[1]}
		}
		at = append(at, rand.IntN(len(words)+1))
		words = slices.Insert(words, at[len(at)-1], f)
	}
	return slices.Concat(words...)
}

// ask runs a command that gets its token with the refresh token in file. The two addresses are in
// flags or in the environment, and a token in the environment doesn't count.
func (s *signedFiles) ask(program bool, file string, args ...string) lookDataRun {
	s.t.Helper()
	const nobody = "http://127.0.0.1:1"
	flags := [][]string{{"-refresh-token-file", file}}
	env := []string{"FLYERBASE_TOKEN=" + []string{"", "other-" + s.token, "a b"}[rand.IntN(3)]}
	for _, c := range []struct{ flag, name, value string }{
		{"-url", "FLYERBASE_STORAGE_URL", s.url}, {"-auth-url", "FLYERBASE_AUTH_URL", s.a.URL + s.a.at + []string{"", "/"}[rand.IntN(2)]},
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
	return s.does(program, env, signedArgs(args, flags...)...)
}

// with runs a command with a token that somebody brings, as they can today.
func (s *signedFiles) with(token string, args ...string) lookDataRun {
	s.t.Helper()
	return s.does(false, []string{"FLYERBASE_STORAGE_URL=" + s.url, "FLYERBASE_TOKEN=" + token}, args...)
}

func (s *signedFiles) give() (token string) {
	s.a.set(func() { token = s.a.give() })
	return token
}

// folder puts files and folders into a folder of the bucket. It returns what a listing of it prints
// with a token that stays good, in how many pages.
func (s *signedFiles) folder(files, folders int) (name, prints string, pages int) {
	s.t.Helper()
	name = filesWord("f") + "/" + filesOddWord()
	for i := range files {
		s.add(fmt.Sprintf("%s/%s%d", name, filesWord(""), i), filesBytes(rand.IntN(100)), []string{"image/png", "text/plain", "video/mp4"}[rand.IntN(3)])
	}
	for i := range folders {
		s.add(fmt.Sprintf("%s/%s%d/%s", name, filesWord(""), i, filesWord("")), nil, "image/png")
	}
	s.tokens()
	r := s.with(s.give(), "list", s.bucket, name)
	if pages = len(s.tokens()); r.exit != 0 || strings.Count(r.stdout, "\n") != files+folders || pages != (files+folders+s.page-1)/s.page {
		s.t.Fatalf("a folder with %d files and %d folders, with a token that stays good, in %d pages of %d: %v", files, folders, pages, s.page, r)
	}
	return name, r.stdout, pages
}

// Each command gets one token when it starts, and does then what it does with a token.
func TestFilesSignedInCommands(t *testing.T) {
	s := newSignedFiles(t, 900)
	dir := filesDir(t)
	s.page = 2
	folder, listed, pages := s.folder(3, 2)
	large, small := filesBytes(200_000+rand.IntN(100_000)), []byte("Book fair, day two\n")
	name, other := filesWord("a")+"/"+filesOddWord()+".png", filesWord("b")+".txt"
	filesWrite(t, "large", large)
	filesWrite(t, "small", small)
	filesWrite(t, "empty", nil)
	s.add("closed/a", small, "text/plain")
	file := s.a.file()
	for i, c := range []struct {
		args     []string
		requests int
		says     string // if it fails
		file     string // what is there then
		data     []byte
	}{
		{[]string{"list", s.bucket, folder}, pages, "", "", nil},
		{[]string{"list", s.bucket}, 0, "", "", nil},
		{[]string{"put", s.bucket, name, "large"}, 1, "", name, large},
		{[]string{"get", s.bucket, name, "saved"}, 1, "", "", large},
		{[]string{"put", s.bucket, name, "small", "-type=text/x-odd"}, 1, "", name, small},
		{[]string{"get", s.bucket, name, "saved", "-overwrite"}, 1, "", "", small},
		{[]string{"put", s.bucket, other, "empty"}, 1, "", other, []byte{}},
		{[]string{"delete", s.bucket, name}, 1, "", "", nil},
		{[]string{"get", s.bucket, name, "new"}, 1, "does not exist", "", nil},
		{[]string{"get", s.bucket, "closed/a", "new"}, 1, "may not read", "", nil},
		{[]string{"put", s.bucket, "closed/a", "large"}, 1, "may not write", "closed/a", small},
		{[]string{"delete", s.bucket, "closed/a"}, 1, "may not delete", "closed/a", small},
	} {
		what := c.args[0]
		undo := func() {} // so that it can be done twice
		switch {
		case what == "delete" && c.says == "":
			undo = func() { s.add(name, small, "text/x-odd") }
		case what == "get" && !slices.Contains(c.args, "-overwrite"):
			undo = func() { _ = os.Remove("saved") }
		}
		want := s.with(s.give(), c.args...)
		undo()
		s.tokens()
		asked := len(s.a.all())
		got := s.ask(i%3 == 0, file, c.args...)
		if got.exit != want.exit || got.stdout != want.stdout || (got.exit != 0) != (c.says != "") || !strings.Contains(got.stderr, c.says) {
			t.Errorf("with -refresh-token-file, %v\nand with a token, %v", got, want)
		}
		if n := len(s.a.all()) - asked; n != 1 {
			t.Errorf("%s asks for a token %d times, want once", what, n)
		}
		sent := s.tokens()
		if c.requests > 0 && len(sent) != c.requests || len(slices.Compact(slices.Clone(sent))) != 1 {
			t.Errorf("%s asks the Storage API %d times, with %d tokens, want %d times with one", what, len(sent), len(slices.Compact(slices.Clone(sent))), c.requests)
		}
		if !s.a.saved(file) {
			t.Fatalf("after %s the file doesn't have the new refresh token", what)
		}
		if what == "get" && c.says == "" {
			if b, err := os.ReadFile("saved"); err != nil || !bytes.Equal(b, c.data) {
				t.Errorf("%v: %d bytes are saved, want %d: %v", got, len(b), len(c.data), err)
			}
		}
		if c.file != "" {
			if o, there := s.has(c.file); !there || !bytes.Equal(o.data, c.data) || slices.Contains(c.args, "-type=text/x-odd") && o.typ != "text/x-odd" {
				t.Errorf("%v: the store has %d bytes, want %d: %v, %s", got, len(o.data), len(c.data), there, o.typ)
			}
		}
		if _, there := s.has(name); what == "delete" && there {
			t.Errorf("%v: the file is still there", got)
		}
	}
	if listed == "" {
		t.Error("the listing was empty")
	}

	// A token that the Storage API doesn't take is no reason to go on for ever, nor to do half of
	// something. Whether a command that isn't a listing tries another one is its own affair.
	s.add(name, small, "text/plain")
	for _, always := range []bool{true, false} {
		for _, args := range [][]string{{"put", s.bucket, name, "large"}, {"get", s.bucket, name, "new"}, {"delete", s.bucket, name}} {
			refused := 0
			s.first = func(_ http.ResponseWriter, token string, _ int) bool {
				if always || refused == 0 {
					refused++
					s.ends(token)
				}
				return false
			}
			s.tokens()
			asked := len(s.a.all())
			r := s.ask(false, file, args...)
			if n, m := len(s.a.all())-asked, len(s.tokens()); n > 2 || m > 2 {
				t.Errorf("the Storage API refuses the token, and the command asks for %d tokens and asks the Storage API %d times: %v", n, m, r)
			}
			o, there := s.has(name)
			saved, err := os.ReadFile("new")
			done := map[string]bool{"put": bytes.Equal(o.data, large), "get": bytes.Equal(saved, small), "delete": !there}[args[0]]
			half := map[string]bool{"put": !done && !bytes.Equal(o.data, small), "get": !done && err == nil}[args[0]]
			if done != (r.exit == 0) || always && done || half || r.exit != 0 && !strings.Contains(r.stderr, "invalid token") {
				t.Errorf("the Storage API refuses the token (always: %v), and it is done: %v, or half done: %v, with %v", always, done, half, r)
			}
			s.add(name, small, "text/plain")
			_ = os.Remove("new")
		}
	}
	_ = os.Remove("saved")
	if got := filesNames(filesIn(t, dir)); !slices.Equal(got, []string{"empty", "large", "small"}) {
		t.Errorf("in the directory there are %q now", got)
	}
}

// signedNo is how the Auth API says no when it repeats the refresh token, as it is and as it stands
// in the form.
func signedNo(w http.ResponseWriter, r *http.Request, status int, code, words string) {
	token := r.PostForm.Get("refresh_token")
	stayNo(w, status, code, words+" "+token+", or "+url.QueryEscape(token))
}

// signedPages picks some of a listing's pages.
func signedPages(from, of, n int) []int { return rand.Perm(of - from)[:n] }

// A listing goes on past the end of its tokens, and shows everything once. It can learn of that end
// by the clock, or because the Storage API says so.
func TestFilesSignedInLongListing(t *testing.T) {
	for _, life := range []int{1, 900} {
		s := newSignedFiles(t, life)
		s.page = 1 + rand.IntN(4)
		folder, want, pages := s.folder(4*s.page, 2*s.page)
		file, elsewhere := s.a.file(), 0
		rounds := [][]int{signedPages(0, pages, 2), {0, pages - 1}, {2, 3, 4}, {}}
		if life == 1 {
			rounds = [][]int{{rand.IntN(2), 2 + rand.IntN(2)}, {}} // each of these takes a second
		}
		for i, outlasts := range rounds {
			refused := map[int]bool{}
			s.first = func(_ http.ResponseWriter, token string, page int) bool {
				if refused[page] || !slices.Contains(outlasts, page) {
					return false
				}
				refused[page] = true
				if s.a.elsewhere(file) { // another command has got a token with the same file
					elsewhere++
				}
				if life == 1 {
					s.outlasts(token)
				} else {
					s.ends(token)
				}
				return false
			}
			s.tokens()
			asked := len(s.a.all())
			r := s.ask(i == 0, file, "list", s.bucket, folder)
			sent := s.tokens()
			if r.exit != 0 || r.stdout != want {
				t.Errorf("%d pages, and tokens for %d s that end at the pages %v: %v\nwant\n%s", pages, life, outlasts, r, want)
			}
			n := len(s.a.all()) - asked
			if life > 1 && (len(outlasts) == 0 && n != 1 || n < 1+len(outlasts) || n > 2*pages) {
				t.Errorf("%d pages, and tokens for %d s that end at the pages %v: the command asks for %d tokens", pages, life, outlasts, n)
			}
			if len(sent) > 2*pages {
				t.Errorf("%d pages, and the command asks the Storage API %d times", pages, len(sent))
			}
			if !s.a.saved(file) {
				t.Errorf("the file doesn't have the newest refresh token")
			}
		}
		if elsewhere == 0 {
			t.Errorf("no other command has had the file")
		}
		if life == 1 {
			continue
		}
		// However long a token is good, and that is short here and there, a listing that is over in no
		// time takes one.
		s.first = nil
		for _, life := range []int{12, 35, 61, 130, 86_400} {
			s.a.set(func() { s.a.life = life })
			s.tokens()
			asked, began := len(s.a.all()), time.Now()
			r := s.ask(false, file, "list", s.bucket, folder)
			took := time.Since(began)
			if r.exit != 0 || r.stdout != want {
				t.Errorf("%d pages, and a token for %d s: %v\nwant\n%s", pages, life, r, want)
			}
			if n := len(s.a.all()) - asked; n != 1 && took < time.Duration(life)*time.Second/2 {
				t.Errorf("%d pages in %v, and a token for %d s: the command asks for %d tokens, want one", pages, took, life, n)
			}
		}
	}
}

// If there is no next token, or the Storage API doesn't take that one either, the listing ends with
// an error, and what it has shown by then stays. Nor does it ask for another token for any other
// reason.
func TestFilesSignedInListingEnds(t *testing.T) {
	s := newSignedFiles(t, 900)
	s.page = 2
	folder, want, pages := s.folder(5, 4)
	words := filesWord("because ")
	no := func(status int, code string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { signedNo(w, r, status, code, words) }
	}
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the Auth API points to another address, and the command asks that: %s %s", r.Method, r.URL)
	}))
	defer elsewhere.Close()
	var file string
	type end struct {
		how, says string
		auth      func(w http.ResponseWriter, r *http.Request) // answers for the Auth API
		storage   func(rw http.ResponseWriter, token string)   // answers for the Storage API
		tokens    int
		times     int // how often the command may ask for that page
	}
	ends := []end{
		{"the Auth API says no", words, no(http.StatusForbidden, "access_denied"), nil, 2, 1},
		{"the Auth API doesn't know the refresh token", words, no(http.StatusUnauthorized, "invalid_grant"), nil, 2, 1},
		{"the Auth API breaks", "Auth API", no(http.StatusInternalServerError, "server_error"), nil, 2, 1},
		{"the Auth API points elsewhere", "Auth API", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere.URL+"/v1/token", http.StatusTemporaryRedirect)
		}, nil, 2, 1},
		{"somebody else is at that address", "Auth API", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "<html>Welcome</html>")
		}, nil, 2, 1},
		{"the file is gone", "FILE", nil, func(http.ResponseWriter, string) {
			if err := os.Remove(file); err != nil {
				t.Error(err)
			}
		}, 1, 1},
		{"the file has something else", "FILE", nil, func(http.ResponseWriter, string) {
			if err := os.WriteFile(file, []byte("two words"), 0o600); err != nil {
				t.Error(err)
			}
		}, 1, 1},
		{"the file can't have the new refresh token", "FILE", func(http.ResponseWriter, *http.Request) {
			if err := os.RemoveAll(filepath.Dir(file)); err != nil {
				t.Error(err)
			}
		}, nil, 2, 1},
		{"the Storage API takes no token at all", "invalid token", nil, nil, 2, 2},
		{"the Storage API says no", "may not read", nil, func(rw http.ResponseWriter, _ string) {
			filesAnswer(rw, http.StatusForbidden, `{"error":"no"}`)
		}, 1, 1},
		{"the Storage API breaks", "500", nil, func(rw http.ResponseWriter, _ string) {
			filesAnswer(rw, http.StatusInternalServerError, `{"error":"broken"}`)
		}, 1, 1},
		{"the Storage API breaks when it gets the next token", "500", nil, func(rw http.ResponseWriter, _ string) {
			filesAnswer(rw, http.StatusInternalServerError, `{"error":"broken"}`)
		}, 2, 2},
	}
	for _, away := range stayAway {
		ends = append(ends, end{"the Auth API is away: " + away.how, "Auth API", away.fail, nil, 2, 1})
	}
	for i := range 2 * len(ends) { // each one at the first page and at a later one
		c := ends[i/2]
		file = s.a.file()
		at, times := i%2*(1+rand.IntN(pages-1)), 0
		s.first = func(rw http.ResponseWriter, token string, page int) bool {
			if page != at {
				return false
			}
			if times++; c.storage != nil && times == c.times {
				if c.storage(rw, token); c.says != "FILE" {
					return true
				}
			}
			s.ends(token)
			return false
		}
		asked := len(s.a.all())
		s.a.failsWith(func(w http.ResponseWriter, r *http.Request, nth int) bool {
			if c.auth == nil || nth == asked+1 {
				return false
			}
			c.auth(w, r)
			return c.says != "FILE"
		})
		s.tokens()
		began := time.Now()
		r := s.ask(i%5 == 0, file, "list", s.bucket, folder)
		took := time.Since(began)
		says := strings.ReplaceAll(c.says, "FILE", file)
		if r.exit != 1 || !strings.Contains(r.stderr, says) || strings.Contains(r.stderr, "two words") {
			t.Errorf("%s at page %d: %v, want an error with %q", c.how, at, r, says)
		}
		if shown := strings.Join(strings.SplitAfter(want, "\n")[:at*s.page], ""); r.stdout != shown {
			t.Errorf("%s at page %d: %v, want what is on the pages before, and that once:\n%s", c.how, at, r, shown)
		}
		if n := len(s.a.all()) - asked; n > c.tokens {
			t.Errorf("%s at page %d: the command asks for %d tokens, want at most %d", c.how, at, n, c.tokens)
		}
		if times > c.times {
			t.Errorf("%s: the command asks for page %d %d times, want at most %d", c.how, at, times, c.times)
		}
		if took > 10*time.Second {
			t.Errorf("%s: the command takes %v to say so", c.how, took)
		}
	}
}

// Without a token the commands do nothing at all.
func TestFilesSignedInRefusedAtTheStart(t *testing.T) {
	s := newSignedFiles(t, 900)
	dir := filesDir(t)
	folder, name := filesWord("f"), filesWord("a")
	s.add(folder+"/"+name, []byte("there"), "text/plain")
	s.add(name, []byte("there"), "text/plain")
	filesWrite(t, "here", []byte("here"))
	file := s.a.file()
	words := filesWord("because ")
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the Auth API points to another address, and the command asks that: %s %s", r.Method, r.URL)
		lookDataReply(w, http.StatusOK, map[string]any{"access_token": s.give(), "token_type": "Bearer", "expires_in": 900})
	}))
	defer elsewhere.Close()
	no := func(status int, code string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { signedNo(w, r, status, code, words) }
	}
	points := func(status int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL+"/v1/token", status) }
	}
	type answer struct {
		says string
		auth func(w http.ResponseWriter, r *http.Request)
	}
	answers := []answer{
		{words, no(http.StatusUnauthorized, "invalid_grant")}, {words, no(http.StatusForbidden, "access_denied")}, {words, no(http.StatusBadRequest, "invalid_request")},
		{"Auth API", no(http.StatusInternalServerError, "server_error")}, {"Auth API", no(http.StatusBadGateway, "")},
		{"Auth API", points(http.StatusFound)}, {"Auth API", points(http.StatusTemporaryRedirect)}, {"Auth API", points(http.StatusPermanentRedirect)},
		{"Auth API", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>Welcome</html>") }},
		{"Auth API", func(w http.ResponseWriter, _ *http.Request) { lookDataReply(w, http.StatusOK, map[string]any{}) }},
	}
	for _, away := range stayAway {
		answers = append(answers, answer{"Auth API", away.fail})
	}
	all := s.store.all()
	s.tokens()
	for i, c := range answers {
		s.a.failsWith(func(w http.ResponseWriter, r *http.Request, _ int) bool {
			c.auth(w, r)
			return true
		})
		for j, args := range [][]string{{"list", s.bucket, folder}, {"get", s.bucket, name, "here", "-overwrite"}, {"get", s.bucket, name, "new"}, {"put", s.bucket, name, "here"}, {"delete", s.bucket, name}} {
			asked, began := len(s.a.all()), time.Now()
			r := s.ask((i+j)%20 == 0, file, args...)
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, c.says) {
				t.Errorf("answer %d of the Auth API: %v, want an error with %q", i, r, c.says)
			}
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("answer %d of the Auth API: the command takes %v to say so: %v", i, took, r)
			}
			if n := len(s.a.all()) - asked; n != 1 {
				t.Errorf("answer %d of the Auth API: the command asks %d times: %v", i, n, r)
			}
			if n := len(s.tokens()); n != 0 {
				t.Errorf("answer %d of the Auth API: without a token the command asks the Storage API %d times: %v", i, n, r)
			}
		}
	}
	// Nobody is at the address.
	r := s.does(false, []string{"FLYERBASE_STORAGE_URL=" + s.url, "FLYERBASE_AUTH_URL=http://127.0.0.1:1"}, "delete", s.bucket, name, "-refresh-token-file", file)
	if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "Auth API") || len(s.tokens()) != 0 {
		t.Errorf("nobody is at the Auth API's address: %v", r)
	}
	if !maps.EqualFunc(all, s.store.all(), func(a, b filesObject) bool { return a.typ == b.typ && bytes.Equal(a.data, b.data) }) {
		t.Errorf("without a token the commands have changed what is in the store")
	}
	if got := filesIn(t, dir); !maps.Equal(got, map[string]string{"here": "here"}) {
		t.Errorf("without a token the commands have changed what is on this computer: %q", got)
	}
	if !s.a.saved(file) {
		t.Errorf("the file with the refresh token has changed, though there was no new one")
	}
}

// The file is replaced as a whole, stays as private as it was, and is left alone if there is
// nothing new for it. One that can't be read or replaced is an error that names it.
func TestFilesSignedInFile(t *testing.T) {
	s := newSignedFiles(t, 900)
	filesDir(t)
	filesWrite(t, "here", []byte("here"))
	name := filesWord("a")
	put := func(file string) lookDataRun { return s.ask(false, file, "put", s.bucket, name, "here") }
	// The new text can only be made beside the file: this computer has no other place for it.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	for _, mode := range []os.FileMode{0o600, 0o640, 0o400} {
		file := s.a.file()
		if err := os.Chmod(file, mode); err != nil {
			t.Fatal(err)
		}
		was, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		old, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		if r := put(file); r.exit != 0 || !s.a.saved(file) {
			t.Errorf("the file has the new refresh token: %v, and %v", s.a.saved(file), r)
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
	for _, how := range []string{"the same", "no"} {
		s.a.set(func() { s.a.same, s.a.silent = true, how == "no" })
		file := s.a.file()
		was, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		if r := put(file); r.exit != 0 {
			t.Error(r)
		}
		if is, err := os.Stat(file); err != nil || !os.SameFile(was, is) || !is.ModTime().Equal(was.ModTime()) {
			t.Errorf("the Auth API gives %s refresh token, and the file is written all the same: %v", how, err)
		}
	}
	s.a.set(func() { s.a.same, s.a.silent = false, false })

	// Whoever reads the file while it gets another text finds a whole refresh token in it.
	file := s.a.file()
	given, found, stop, over := []string{}, map[string]bool{}, make(chan struct{}), make(chan error, 1)
	s.a.set(func() { given = append(given, s.a.refresh) })
	go func() {
		for {
			select {
			case <-stop:
				over <- nil
				return
			default:
			}
			b, err := os.ReadFile(file)
			if err != nil {
				over <- err
				return
			}
			found[strings.TrimSpace(string(b))] = true
		}
	}()
	for range 25 {
		if r := put(file); r.exit != 0 {
			t.Error(r)
		}
		s.a.set(func() { given = append(given, s.a.refresh) })
	}
	close(stop)
	if err := <-over; err != nil {
		t.Errorf("while the file gets another text, somebody can't read it: %v", err)
	}
	for text := range found {
		if !slices.Contains(given, text) {
			t.Errorf("while the file gets another text, somebody finds %d characters in it that aren't a refresh token", len(text))
		}
	}

	if err := s.store.Delete(t.Context(), s.bucket+"/"+name); err != nil {
		t.Fatal(err)
	}
	// Where no file can be written, the old one stays as it was.
	file = s.a.file()
	was, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s.tokens()
	if r := s.writesNothing("put", s.bucket, name, "here", "-refresh-token-file", file); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, file) || len(s.tokens()) != 0 {
		t.Errorf("no file can be written on this computer: %v, want an error that names the file, and no upload", r)
	}
	if is, err := os.ReadFile(file); err != nil || !bytes.Equal(is, was) {
		t.Errorf("no file can be written on this computer, and the refresh token's file has %d bytes now instead of %d: %v", len(is), len(was), err)
	}

	file = s.a.file()
	s.a.failsWith(func(http.ResponseWriter, *http.Request, int) bool {
		if err := os.RemoveAll(filepath.Dir(file)); err != nil {
			t.Error(err)
		}
		return false
	})
	s.tokens()
	if r := put(file); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, file) || len(s.tokens()) != 0 {
		t.Errorf("the file is gone when the new refresh token comes: %v", r)
	}
	s.a.failsWith(nil)
	asked, missing := len(s.a.all()), filepath.Join(t.TempDir(), "missing")
	files := map[string]string{"": "", missing: "", t.TempDir(): ""}
	for _, text := range []string{"", " \r\n", "two words", "a\nb"} {
		files[watchDataTokenFile(t, text)] = text
	}
	for file, text := range files {
		r := put(file)
		if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, file) || strings.TrimSpace(text) != "" && strings.Contains(r.stderr, text) {
			t.Errorf("a file %q with %q has no refresh token, want an error that names it and not what is in it: %v", file, text, r)
		}
	}
	if n, m := len(s.a.all())-asked, len(s.tokens()); n+m != 0 {
		t.Errorf("without a refresh token the commands ask the Auth API %d times and the Storage API %d times", n, m)
	}
	if _, there := s.has(name); there {
		t.Errorf("without a token the file is uploaded all the same")
	}
}

func TestFilesSignedInFlags(t *testing.T) {
	s := newSignedFiles(t, 900)
	filesDir(t)
	filesWrite(t, "here", []byte("here"))
	name := filesWord("a")
	s.add(name, []byte("there"), "text/plain")
	file, at, storage := s.a.file(), s.a.URL+s.a.at, "FLYERBASE_STORAGE_URL="+s.url
	nobody := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("the command asks an Auth API that it has nothing to do with: %s %s", r.Method, r.URL)
	}))
	defer nobody.Close()
	given := s.give()
	token := watchDataTokenFile(t, given)
	commands := [][]string{{"list", s.bucket}, {"get", s.bucket, name, "new"}, {"put", s.bucket, name, "here"}, {"delete", s.bucket, name}}
	for _, c := range []struct {
		env   string
		flags [][]string
		names []string // what the error has to name
	}{
		{"", [][]string{{"-refresh-token-file", file}, {"-auth-url", at}, {"-token-file", token}}, []string{"-refresh-token-file", "-token-file"}},
		{at, [][]string{{"-refresh-token-file", file}, {"-token-file", ""}}, []string{"-refresh-token-file", "-token-file"}},
		{"", [][]string{{"-refresh-token-file", file}}, []string{"-auth-url", "FLYERBASE_AUTH_URL"}},
		{at, [][]string{{"-refresh-token-file", file}, {"-auth-url", ""}}, []string{"-auth-url"}},
		{at, [][]string{{"-refresh-token-file", file}, {"-auth-url", "auth.example.com"}}, []string{"auth.example.com"}},
		{"auth.example.com", [][]string{{"-refresh-token-file", file}}, []string{"auth.example.com"}},
		{"", [][]string{{"-auth-url", at}}, []string{"-refresh-token-file"}},
		{at, [][]string{{"-auth-url", at}, {"-token-file", token}}, []string{"-refresh-token-file"}},
		{at, [][]string{{"-refresh-token-file", ""}, {"-token-file", token}}, []string{"-refresh-token-file", "-token-file"}},
		{at, [][]string{{"-auth-url", ""}}, []string{"-auth-url"}},
		{"a b", [][]string{{"-auth-url", at}}, []string{"-refresh-token-file"}},
	} {
		for _, args := range commands {
			r := s.does(false, []string{storage, "FLYERBASE_AUTH_URL=" + c.env}, signedArgs(args, c.flags...)...)
			if r.exit != 1 || r.stdout != "" {
				t.Errorf("with the variable %q, %v, want an error", c.env, r)
			}
			for _, name := range c.names {
				if !strings.Contains(r.stderr, name) {
					t.Errorf("with the variable %q, %v, want an error that names %s", c.env, r, name)
				}
			}
		}
	}
	// An import goes past the Storage API, so it takes neither.
	for _, flag := range [][]string{{"-refresh-token-file", file}, {"-auth-url", at}} {
		var out bytes.Buffer
		if err := storageCmd(signedArgs([]string{"import", s.bucket}, flag), &out, s.store, s.js); err == nil || out.Len() > 0 || !strings.Contains(err.Error(), flag[0]) {
			t.Errorf("import with %s: %v, and it prints %q, want an error that names the flag", flag[0], err, out.String())
		}
	}
	if n, m := len(s.a.all()), len(s.tokens()); n+m > 0 {
		t.Fatalf("commands that make no sense have asked the Auth API %d times and the Storage API %d times", n, m)
	}

	// The variable alone changes nothing.
	for at, c := range []struct {
		env, flags []string
		want       string
	}{
		{[]string{"FLYERBASE_TOKEN=" + given}, nil, given},
		{[]string{"FLYERBASE_TOKEN=a b"}, []string{"-token-file", token}, given},
		{nil, nil, ""},
	} {
		s.instead(func(_ http.ResponseWriter, r *http.Request) bool {
			if got := r.Header.Get("Authorization"); got != "" && got != "Bearer "+c.want || got == "" && c.want != "" {
				t.Errorf("the Storage API gets the header Authorization: %q, want the token %q", got, c.want)
			}
			if c.want != "" {
				r.Header.Set("Authorization", "Bearer "+s.token)
			}
			return false
		})
		for i, args := range commands {
			r := s.does(false, append(c.env, storage, "FLYERBASE_AUTH_URL="+[]string{nobody.URL, "auth.example.com", "a b", "ftp://auth"}[(i+at)%4]), append(slices.Clone(args), c.flags...)...)
			if r.exit != 0 {
				t.Errorf("with a token as today and $FLYERBASE_AUTH_URL set, %v", r)
			}
			_ = os.Remove("new")
			s.add(name, []byte("there"), "text/plain")
		}
	}
	for i, addr := range []string{nobody.URL, "a b"} {
		t.Setenv("FLYERBASE_AUTH_URL", addr)
		var out bytes.Buffer
		if err := storageCmd([]string{"import", s.bucket}, &out, s.store, s.js); err != nil || i == 0 && !strings.Contains(out.String(), "registered 1") {
			t.Errorf("import with $FLYERBASE_AUTH_URL set: %v, and it prints %q", err, out.String())
		}
	}
}

// Ctrl-C ends a command also while it waits for the Auth API, and that isn't as if all went well.
func TestFilesSignedInInterrupted(t *testing.T) {
	s := newSignedFiles(t, 900)
	s.page = 2
	folder, want, _ := s.folder(6, 0)
	name, here := filesWord("a"), filepath.Join(t.TempDir(), "here")
	if err := os.WriteFile(here, []byte("here"), 0o600); err != nil {
		t.Fatal(err)
	}
	other, saved := filesWord("b"), filepath.Join(t.TempDir(), "saved")
	s.add(other, []byte("there"), "text/plain")
	hang := make(chan struct{})
	defer close(hang)
	for _, c := range []struct {
		args   []string
		token  int // which one the Auth API takes its time for
		prints string
	}{
		{[]string{"put", s.bucket, name, here}, 1, ""},
		{[]string{"get", s.bucket, other, saved}, 1, ""},
		{[]string{"delete", s.bucket, other}, 1, ""},
		{[]string{"list", s.bucket, folder}, 1, ""},
		{[]string{"list", s.bucket, folder}, 2, strings.Join(strings.SplitAfter(want, "\n")[:4], "")},
	} {
		s.first = func(_ http.ResponseWriter, token string, page int) bool {
			if page == 2 {
				s.ends(token)
			}
			return false
		}
		s.tokens()
		asks, before := make(chan struct{}), len(s.a.all())
		s.a.failsWith(func(_ http.ResponseWriter, _ *http.Request, nth int) bool {
			if nth != before+c.token {
				return false
			}
			close(asks)
			<-hang
			return true
		})
		p := startStayProgram(t, []string{"FLYERBASE_STORAGE_URL=" + s.url}, append([]string{"storage"}, signedArgs(c.args, s.a.flags(s.a.file())...)...)...)
		select {
		case <-asks:
		case err := <-p.ended:
			t.Fatalf("%s doesn't ask for its token number %d, and ends with %v: %q %q", c.args[0], c.token, err, p.out.String(), p.errOut.String())
		case <-time.After(20 * time.Second):
			t.Fatalf("%s doesn't ask for its token number %d", c.args[0], c.token)
		}
		p.prints(c.prints)
		p.signal(syscall.SIGINT)
		select {
		case err := <-p.ended:
			if err == nil {
				t.Errorf("Ctrl-C ends %s while it waits for a token, and it says that all went well: %q", c.args[0], p.out.String())
			}
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
			t.Errorf("%s waits for a token, and goes on 10 s after Ctrl-C", c.args[0])
		}
		if got := p.out.String(); got != c.prints {
			t.Errorf("%s has printed %q, want %q", c.args[0], got, c.prints)
		}
		s.a.keeps(p.out.String() + p.errOut.String())
	}
	if _, there := s.has(name); there {
		t.Errorf("without a token the file is uploaded all the same")
	}
	if _, there := s.has(other); !there {
		t.Errorf("without a token the file is deleted all the same")
	}
	if _, err := os.Stat(saved); err == nil {
		t.Errorf("without a token there is something in the file that get should save to")
	}
}

// The Auth API itself, with somebody who gets blocked while they list a folder.
func TestFilesSignedInWithTheAuthAPI(t *testing.T) {
	s := newSignedFiles(t, 900)
	s.page = 2
	folder, want, _ := s.folder(6, 0)
	project := "p" + lookDataWord("")
	people := &auth.Directory{JS: s.js, Project: project, Env: "dev", Source: "//auth/" + project + "/dev"}
	if err := people.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	keys, err := auth.EphemeralKeys("k1")
	if err != nil {
		t.Fatal(err)
	}
	issuer := &auth.Issuer{URL: "https://auth." + project + ".test", Audience: project, Keys: keys, TTL: 15 * time.Minute, RefreshTTL: time.Hour}
	svc := &auth.Service{Project: project, Env: "dev", Issuer: issuer, Upstream: &auth.Verifier{}, Dir: people, Hooks: &auth.Hooks{}, Config: &auth.Config{}}
	api := httptest.NewServer(s.onlyTheRefreshToken(svc.Handler()))
	defer api.Close()
	who, err := svc.SignInAnonymously(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	file := watchDataTokenFile(t, who.RefreshToken)
	block, over, page := false, "", 0
	s.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c, err := issuer.Verify(token)
		if err != nil || c.Subject != who.UID {
			t.Errorf("the command's token isn't one of %s: %v, %v", who.UID, c, err)
		}
		if page++; page == 2 { // a quarter of an hour later
			if over = token; block {
				if _, _, err := people.Block(t.Context(), who.UID, true, event.Origin{AuthType: event.AuthSystem, AuthID: "test", Sensitivity: event.Internal}); err != nil {
					t.Error(err)
				}
			}
		}
		if token == over {
			filesAnswer(rw, http.StatusUnauthorized, `{"error":"token is expired"}`)
			return true
		}
		q := r.URL.Query()
		q.Set("pageSize", strconv.Itoa(s.page))
		r.URL.RawQuery = q.Encode()
		r.Header.Set("Authorization", "Bearer "+s.token)
		return false
	})
	list := func() lookDataRun {
		page = 0
		return s.does(false, []string{"FLYERBASE_STORAGE_URL=" + s.url, "FLYERBASE_AUTH_URL=" + api.URL}, "list", s.bucket, folder, "-refresh-token-file", file)
	}
	for range 2 { // the second one with what the first one has left in the file
		if r := list(); r.exit != 0 || r.stdout != want {
			t.Errorf("the token ends after the first page: %v\nwant\n%s", r, want)
		}
	}
	block = true
	if r, shown := list(), strings.Join(strings.SplitAfter(want, "\n")[:2], ""); r.exit != 1 || r.stdout != shown || !strings.Contains(r.stderr, "user disabled") {
		t.Errorf("somebody is blocked after the first page: %v\nwant an error, and before it\n%s", r, shown)
	}
	if r := list(); r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, "user disabled") || page > 0 {
		t.Errorf("somebody blocked lists a folder: %v (the Storage API was asked %d times)", r, page)
	}
}

func TestFilesSignedInHelp(t *testing.T) {
	s := newSignedFiles(t, 900)
	help := s.here(nil, []string{"-h"})
	docs, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	visible := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(docs), "")
	_, section, _ := strings.Cut(visible, "\n## From a terminal\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range map[string]string{"flyerbase storage -h": help.stdout + help.stderr, "docs/storage.md, under From a terminal,": section} {
		for _, name := range []string{"-refresh-token-file", "-auth-url", "FLYERBASE_AUTH_URL"} {
			if !regexp.MustCompile(`(^|[^\w-])` + name + `\b`).MatchString(text) {
				t.Errorf("%s doesn't name %s", where, name)
			}
		}
	}
}

// signedClock writes when each line comes.
type signedClock struct {
	began time.Time
	all   strings.Builder
}

func (c *signedClock) Write(p []byte) (int, error) {
	c.all.Write(p)
	for line := range strings.Lines(string(p)) {
		fmt.Printf("%4.1f s  %s", time.Since(c.began).Seconds(), strings.ReplaceAll(line, "\t", "  "))
	}
	return len(p), nil
}

func TestFilesSignedInDemo(t *testing.T) {
	s := newSignedFiles(t, 1)
	s.bucket, s.page = "uploads", 2
	names := []string{"flyers/2026/", "flyers/book-fair.pdf", "flyers/choir.png", "flyers/flea-market.png", "flyers/jazz.png", "flyers/yoga.png"}
	s.add(names[0]+"may.png", nil, "image/png")
	for i, name := range names[1:] {
		s.add(name, filesBytes(20_000+1234*i), map[bool]string{true: "image/png", false: "application/pdf"}[strings.HasSuffix(name, ".png")])
	}
	s.first = func(_ http.ResponseWriter, token string, page int) bool {
		if page < 2 {
			s.outlasts(token)
		}
		return false
	}
	file := s.a.file()
	t.Setenv("FLYERBASE_STORAGE_URL", s.url)
	t.Setenv("FLYERBASE_AUTH_URL", s.a.URL+s.a.at)
	fmt.Println("Here a token is good for a second, and the first two pages of the listing take longer each.")
	fmt.Println("\n> flyerbase storage list uploads flyers -refresh-token-file refresh.txt")
	out := &signedClock{began: time.Now()}
	err := storageCmd([]string{"list", "uploads", "flyers", "-refresh-token-file", file}, out, nil, nil)
	if err != nil {
		fmt.Println("flyerbase storage:", err)
	}
	used := map[string]bool{}
	for _, token := range s.tokens() {
		used[token] = true
	}
	fmt.Printf("\nThat took %d tokens. refresh.txt has the newest refresh token: %v\n", len(used), s.a.saved(file))
	var got []string
	for line := range strings.Lines(out.all.String()) {
		name, _, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		got = append(got, name)
	}
	if err != nil || !slices.Equal(got, names) || len(used) < 3 || !s.a.saved(file) {
		t.Errorf("%d tokens, the names %q, and the error %v, want %q", len(used), got, err, names)
	}
}
