package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// One of these tests runs the program itself: this test binary, which is flyerbase when it
// is started with lookAfterFilesEnv.
const lookAfterFilesEnv = "FLYERBASE_TEST_LOOK_AFTER_FILES"

func init() {
	if os.Getenv(lookAfterFilesEnv) != "" {
		_ = os.Unsetenv(lookAfterFilesEnv)
		main()
		os.Exit(0)
	}
}

// filesWord makes up a word that begins so, another one at each call.
func filesWord(begin string) string {
	const letters = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ"
	b := []byte(begin)
	for range 5 + rand.IntN(6) {
		b = append(b, letters[rand.IntN(len(letters))])
	}
	return string(b)
}

// filesOddWord is one with characters that mean something in an address.
func filesOddWord() string {
	return filesWord("") + []string{" ", "?a=b", "#", "%2F", "%", "+", "é", "&", ";", ":", "~", `"`, `\`, "..", "日本", "@", "'"}[rand.IntN(17)] + filesWord("")
}

// filesOddest has all of those, with a space at either end.
func filesOddest() string {
	return " " + filesWord("") + ` ?a=b#%2F%+é&;:~"\\..日本@'` + filesWord("") + " "
}

func filesBytes(n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{byte(rand.IntN(256)), byte(rand.IntN(256)), byte(rand.IntN(256))})
	_, _ = r.Read(b)
	return b
}

type filesObject struct {
	data []byte
	typ  string
	size int64 // instead of its own, if there is one
	gen  string
}

// filesStore is an object store in memory. What it signs is at address.
type filesStore struct {
	mu      sync.Mutex
	objects map[string]filesObject
	keys    []string // sorted, or nil once there are others
	address string
	secret  string
}

func (s *filesStore) set(key string, o filesObject) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key], s.keys = o, nil
}

func (s *filesStore) at(key string) (filesObject, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key]
	return o, ok
}

func (s *filesStore) all() map[string]filesObject {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.objects)
}

func (s *filesStore) Put(_ context.Context, key string, body io.Reader, _ int64, typ string) error {
	b, err := io.ReadAll(body)
	if err == nil {
		s.set(key, filesObject{data: b, typ: typ})
	}
	return err
}

func (s *filesStore) PutGeneration(_ context.Context, key string, body io.Reader, _ int64, typ, gen string) error {
	b, err := io.ReadAll(body)
	if err == nil {
		s.set(key, filesObject{data: b, typ: typ, gen: gen})
	}
	return err
}

func (s *filesStore) Mark(_ context.Context, key, typ, gen string) error {
	o, ok := s.at(key)
	if !ok {
		return storage.ErrNotFound
	}
	o.typ, o.gen = typ, gen
	s.set(key, o)
	return nil
}

func (s *filesStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	s.keys = nil
	return nil
}

func (s *filesStore) Stat(_ context.Context, key string) (storage.Info, error) {
	o, ok := s.at(key)
	if !ok {
		return storage.Info{}, storage.ErrNotFound
	}
	return storage.Info{Size: max(o.size, int64(len(o.data))), ContentType: o.typ, Generation: o.gen}, nil
}

func (s *filesStore) Head(ctx context.Context, key string) (int64, string, error) {
	i, err := s.Stat(ctx, key)
	return i.Size, i.ContentType, err
}

func (s *filesStore) SignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return s.address + "/" + base64.RawURLEncoding.EncodeToString([]byte(key)) + "?X-Signature=" + s.secret, nil
}

func (s *filesStore) ListPage(_ context.Context, prefix, after string, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keys == nil {
		s.keys = slices.Sorted(maps.Keys(s.objects))
	}
	from, _ := slices.BinarySearch(s.keys, max(prefix, after))
	var out []string
	for _, k := range s.keys[from:] {
		if !strings.HasPrefix(k, prefix) || len(out) == limit {
			break
		}
		if k > after {
			out = append(out, k)
		}
	}
	return out, nil
}

// filesRules says who may do what: nobody anything with what is under "closed/", only its
// owner reads what is under "mine/", and what is under "images/" has to be an image.
type filesRules struct{ owner string }

func (r filesRules) Evaluate(_ context.Context, q rules.Request) (rules.Decision, error) {
	typ, _ := q.Resource.Properties["contentType"].(string)
	name := q.Resource.ID
	no := strings.HasPrefix(name, "closed/") || strings.HasPrefix(name, "mine/") && q.Subject.ID != r.owner ||
		strings.HasPrefix(name, "images/") && q.Action == "writeObject" && !strings.HasPrefix(typ, "image/")
	return rules.Decision{Allow: !no}, nil
}

// filesWorld is a Storage API with its store, each at an address of its own.
type filesWorld struct {
	t      *testing.T
	store  *filesStore
	bucket string
	token  string
	url    string // the API's
	front  http.HandlerFunc
	js     jetstream.JetStream

	mu    sync.Mutex
	asked []*http.Request // what the API was asked
	// answers can answer in place of the API, and serves in place of the store. Either says
	// whether it did.
	answers func(w http.ResponseWriter, r *http.Request) bool
	serves  func(w http.ResponseWriter, r *http.Request, o filesObject) bool
	leaked  []string // what the store shouldn't have been told
	most    int      // the largest file that the API takes
}

func newFilesWorld(t *testing.T) *filesWorld {
	t.Helper()
	_, js := testenv.NATS(t)
	w := &filesWorld{t: t, js: js, bucket: strings.ToLower(filesWord("b")), token: filesWord("tok.") + "-" + filesWord("_"),
		store: &filesStore{objects: map[string]filesObject{}, secret: filesWord("sig")}, most: 3<<20 + rand.IntN(3<<20)}
	owner := filesWord("owner-")
	api := &storage.API{Blobs: w.store, Rules: filesRules{owner}, JS: js, Project: "demo", Env: "dev", MaxSize: int64(w.most),
		Auth: caller.Authenticator{TrustPayloadHeader: true}, Source: "//flyerbase/projects/demo/envs/dev/storage"}
	if err := api.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	handler := api.Handler()
	prefix := []string{"", "/" + filesWord("api")}[rand.IntN(2)]
	w.front = func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.asked = append(w.asked, r.Clone(context.Background()))
		answers := w.answers
		w.mu.Unlock()
		if answers != nil && answers(rw, r) {
			return
		}
		r.Header.Del(caller.PayloadHeader)
		if a := r.Header.Get("Authorization"); a == "Bearer "+w.token {
			b, _ := json.Marshal(caller.Claims{Sub: owner})
			r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		} else if a != "" {
			filesAnswer(rw, http.StatusUnauthorized, `{"error":"invalid token"}`)
			return
		}
		http.StripPrefix(prefix, handler).ServeHTTP(rw, r)
	}
	front := httptest.NewServer(w.front)
	t.Cleanup(front.Close)
	w.url = front.URL + prefix + []string{"", "/"}[rand.IntN(2)]
	store := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		serves := w.serves
		if r.Header.Get("Authorization") != "" || strings.Contains(fmt.Sprint(r.Header, r.URL), w.token) {
			w.leaked = append(w.leaked, fmt.Sprint(r.Header))
		}
		w.mu.Unlock()
		key, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(r.URL.Path, "/"))
		o, ok := w.store.at(string(key))
		if !ok || r.URL.Query().Get("X-Signature") != w.store.secret || r.Method != http.MethodGet {
			http.Error(rw, "<Error>no such key</Error>", http.StatusNotFound)
			return
		}
		if serves != nil && serves(rw, r, o) {
			return
		}
		rw.Header().Set("Content-Type", o.typ)
		_, _ = rw.Write(o.data)
	}))
	t.Cleanup(store.Close)
	w.store.address = store.URL
	t.Cleanup(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(w.leaked) > 0 {
			t.Errorf("the store got the token, which is for the API alone: %s", w.leaked[0])
		}
	})
	t.Setenv("FLYERBASE_STORAGE_URL", "http://127.0.0.1:1")
	t.Setenv("FLYERBASE_TOKEN", "")
	return w
}

func filesAnswer(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (w *filesWorld) instead(answers func(w http.ResponseWriter, r *http.Request) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.answers = answers
}

func (w *filesWorld) storeInstead(serves func(w http.ResponseWriter, r *http.Request, o filesObject) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.serves = serves
}

// requests are those since the last call.
func (w *filesWorld) requests() []*http.Request {
	w.mu.Lock()
	defer w.mu.Unlock()
	asked := w.asked
	w.asked = nil
	return asked
}

func (w *filesWorld) add(name string, data []byte, typ string) {
	w.store.set(w.bucket+"/"+name, filesObject{data: data, typ: typ})
}

func (w *filesWorld) has(name string) (filesObject, bool) { return w.store.at(w.bucket + "/" + name) }

// ask runs a command as the token's owner. The flags for the address and the token stand
// anywhere, or are in the environment.
func (w *filesWorld) ask(args ...string) (string, error) {
	w.t.Helper()
	insert := func(flag string, value string) {
		some := [][]string{{"-" + flag, value}, {"--" + flag + "=" + value}}[rand.IntN(2)]
		at := rand.IntN(len(args) + 1)
		for at > 0 && strings.HasPrefix(args[at-1], "-") && !strings.Contains(args[at-1], "=") && args[at-1] != "-overwrite" {
			at--
		}
		args = slices.Insert(slices.Clone(args), at, some...)
	}
	if rand.IntN(2) == 0 {
		w.t.Setenv("FLYERBASE_STORAGE_URL", w.url)
	} else {
		w.t.Setenv("FLYERBASE_STORAGE_URL", "http://127.0.0.1:1")
		insert("url", w.url)
	}
	if rand.IntN(2) == 0 {
		w.t.Setenv("FLYERBASE_TOKEN", w.token)
	} else {
		w.t.Setenv("FLYERBASE_TOKEN", "not-"+w.token)
		file := filepath.Join(w.t.TempDir(), filesWord("token"))
		if err := os.WriteFile(file, []byte(w.token+"\n"), 0o600); err != nil {
			w.t.Fatal(err)
		}
		insert("token-file", file)
	}
	var out bytes.Buffer
	err := storageCmd(args, &out, nil, nil)
	if said := fmt.Sprint(out.String(), err); strings.Contains(said, w.token) || strings.Contains(said, w.store.secret) {
		w.t.Errorf("flyerbase storage %q says the token or the signature of an address: %s", args, said)
	}
	return out.String(), err
}

// fine is ask for what has to work.
func (w *filesWorld) fine(args ...string) string {
	w.t.Helper()
	out, err := w.ask(args...)
	if err != nil {
		w.t.Fatalf("flyerbase storage %q: %v\n%s", args, err, out)
	}
	return out
}

// refused wants an error with these words in it, and nothing on the standard output.
func (w *filesWorld) refused(args []string, words ...string) {
	w.t.Helper()
	out, err := w.ask(args...)
	if err == nil || out != "" {
		w.t.Errorf("flyerbase storage %q: error %v, and it prints %q, want just an error", args, err, out)
		return
	}
	for _, word := range words {
		if !strings.Contains(err.Error(), word) {
			w.t.Errorf("flyerbase storage %q: the error doesn't say %q: %v", args, word, err)
		}
	}
}

func filesDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	return dir
}

func filesWrite(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(name, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// filesIn is what is in a directory of this computer, by name.
func filesIn(t *testing.T, dir string) map[string]string {
	t.Helper()
	in, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range in {
		out[e.Name()] = "a directory"
		if !e.IsDir() {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[e.Name()] = string(b)
		}
	}
	return out
}

func filesNames(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }

func filesLines(out string) []string {
	if out == "" {
		return []string{}
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	slices.Sort(lines)
	return lines
}

func TestLookAfterFilesList(t *testing.T) {
	w := newFilesWorld(t)
	folder := filesWord("f") + "/" + filesOddest()
	var want []string
	line := func(name string, size int64, typ string) {
		want = append(want, fmt.Sprintf("%s\t%d\t%s", name, size, typ))
	}
	put := func(name string, size int64, typ string) {
		w.store.set(w.bucket+"/"+name, filesObject{size: size, typ: typ})
	}
	// More than two of the API's largest pages, and folders among them.
	for i := range 2100 + rand.IntN(200) {
		name, size, typ := fmt.Sprintf("%s/%s-%d", folder, filesWord(""), i), rand.Int64N(1<<rand.IntN(50)+1), []string{"image/png", "text/plain; charset=utf-8", "application/x-" + filesWord("")}[rand.IntN(3)]
		if i%40 == 0 {
			sub := name + filesOddWord()
			put(sub+"/a", 1, typ)
			put(sub+"/b/c", 1, typ)
			want = append(want, sub+"/")
			continue
		}
		put(name, size, typ)
		line(name, size, typ)
	}
	put(folder+"/large", 9007199254740993, "video/mp4")
	line(folder+"/large", 9007199254740993, "video/mp4")
	put(folder+"/empty", 0, "text/css")
	line(folder+"/empty", 0, "text/css")
	put(folder+"/a\u009bb\u202ec", 7, "x/\x1b[2J\u2066y")
	want = append(want, folder+`/a\u009bb\u202ec`+"\t7\t"+`x/\u001b[2J\u2066y`)
	put(folder+"/d\u0085/e", 7, "image/png")
	want = append(want, folder+`/d\u0085/`)
	put(folder+"x", 1, "image/png") // beside it
	slices.Sort(want)
	check := func(out string, want []string) {
		t.Helper()
		got := filesLines(out)
		if slices.Equal(got, want) {
			return
		}
		for i := range max(len(got), len(want)) {
			if i >= len(got) || i >= len(want) || got[i] != want[i] {
				t.Fatalf("%d lines, want %d. Sorted, they differ from number %d on: %q, want %q", len(got), len(want), i, append(got, "")[min(i, len(got))], append(want, "")[min(i, len(want))])
			}
		}
	}
	for _, name := range []string{folder, folder + "/"} {
		check(w.fine("list", w.bucket, name), want)
	}

	// A page can end early, with nothing on it, and still not be the last one.
	early := 0
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if q := r.URL.Query(); early < 2 {
			early++
			filesAnswer(rw, http.StatusOK, fmt.Sprintf(`{"files":[],"folders":[],"nextPageToken":"early %d&%s"}`, early, w.bucket))
			return true
		} else if q.Get("pageToken") == "early 2&"+w.bucket {
			q.Del("pageToken")
			r.URL.RawQuery = q.Encode()
		}
		return false
	})
	check(w.fine("list", w.bucket, folder), want)
	w.instead(nil)

	// However many pages there are, and however many of them in a row have nothing on them.
	pages, size := 0, fmt.Sprint(10+rand.IntN(20))
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		token, empty := q.Get("pageToken"), 0
		if after, ok := strings.CutPrefix(token, "nothing "); ok {
			_, _ = fmt.Sscan(after, &empty)
			_, token, _ = strings.Cut(after, " ")
		} else if pages%30 == 0 {
			empty = 12 + rand.IntN(10)
		}
		if pages++; pages > 2000 {
			filesAnswer(rw, http.StatusTeapot, `{"error":"the same pages again and again"}`)
			return true
		}
		if empty > 1 {
			next, _ := json.Marshal(fmt.Sprintf("nothing %d %s", empty-1, token))
			filesAnswer(rw, http.StatusOK, `{"files":[],"folders":[],"nextPageToken":`+string(next)+`}`)
			return true
		}
		q.Set("pageToken", token)
		if token == "" {
			q.Del("pageToken")
		}
		q.Set("pageSize", size)
		r.URL.RawQuery = q.Encode()
		return false
	})
	check(w.fine("list", w.bucket, folder), want)
	w.instead(nil)

	// The bucket itself, and only what is in there. What the rules keep from you isn't there.
	top, other := filesWord("top"), newFilesBucket(w)
	put(top, 3, "image/gif")
	put("closed/"+top, 3, "image/gif")
	put("mine/"+top, 3, "image/gif")
	w.store.set(other+"/"+top, filesObject{size: 5, typ: "image/webp"})
	first, _, _ := strings.Cut(folder, "/")
	root := []string{first + "/", "mine/", top + "\t3\timage/gif"}
	slices.Sort(root)
	check(w.fine("list", w.bucket), root)
	check(w.fine("list", w.bucket, ""), root)
	check(w.fine("list", other), []string{top + "\t5\timage/webp"})
	check(w.fine("list", w.bucket, "mine"), []string{"mine/" + top + "\t3\timage/gif"})
	for _, nothing := range []string{"closed", "nowhere/" + top, top} {
		check(w.fine("list", w.bucket, nothing), []string{})
	}
	t.Setenv("FLYERBASE_TOKEN", "")
	var out bytes.Buffer
	if err := storageCmd([]string{"list", "-url", w.url, w.bucket}, &out, nil, nil); err != nil {
		t.Fatal(err)
	}
	check(out.String(), slices.DeleteFunc(root, func(s string) bool { return s == "mine/" }))
	w.requests()
	if asked := func() []*http.Request { w.fine("list", w.bucket); return w.requests() }(); asked[0].Header.Get("Authorization") != "Bearer "+w.token {
		t.Errorf("the API gets the header %q", asked[0].Header.Get("Authorization"))
	}

	// Without the last page the list isn't whole, and that is an error.
	for _, bad := range []string{`{"error":"it is ` + top + `"}`, "<html>", "{}", `{"files":null,"folders":[]}`, `{"files":[{}],"folders":[]}`, `{"files":[]}`, `{"folders":[]}`, `{"files":[{"name":"x","contentType":"image/png"}],"folders":[]}`, `{"files":[{"size":3,"contentType":"image/png"}],"folders":[]}`, `{"files":{},"folders":[]}`, "[]", ""} {
		n, status := 0, http.StatusOK
		if strings.Contains(bad, "error") {
			status = http.StatusInternalServerError
		}
		w.instead(func(rw http.ResponseWriter, _ *http.Request) bool {
			if n++; n == 2 {
				filesAnswer(rw, status, bad)
			}
			return n == 2
		})
		if out, err := w.ask("list", w.bucket, folder); err == nil || status == 500 && (!strings.Contains(err.Error(), top) || !strings.Contains(err.Error(), "500")) {
			t.Errorf("the second page is a %d with %s: error %v, after %d lines", status, bad, err, len(filesLines(out)))
		}
	}
}

func newFilesBucket(*filesWorld) string { return strings.ToLower(filesWord("other")) }

func TestLookAfterFilesGet(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	want := map[string]string{}
	check := func(what string) {
		t.Helper()
		if got := filesIn(t, dir); !maps.Equal(got, want) {
			t.Fatalf("%s: in the directory there are %q, want %q with what was in them", what, filesNames(got), filesNames(want))
		}
	}
	saved := func(out, file string, size int) {
		t.Helper()
		if strings.Count(out, "\n") != 1 || !strings.Contains(out, file) || !strings.Contains(strings.ReplaceAll(out, file, ""), fmt.Sprint(size)) {
			t.Errorf("get prints %q, want one line with %s and its %d bytes", out, file, size)
		}
	}
	for i, size := range []int{0, 1, 3000 + rand.IntN(5000), 1<<20 + rand.IntN(1000), 6 << 20, 10, 20} {
		folder, last := filesOddWord()+"/"+filesWord("")+"/", filesOddWord()+".png"
		switch i {
		case 0:
			folder, last = filesOddest()+"/", filesOddest()
		case 1:
			folder = "" // at the top of the bucket
		case 2:
			folder, last = "", filesOddest()
		}
		data := filesBytes(size)
		w.add(folder+last, data, "image/png")
		out := w.fine("get", w.bucket, folder+last)
		want[last] = string(data)
		check("without a FILE")
		saved(out, last, size)

		file := filesWord("as") + ".x"
		out = w.fine("get", w.bucket, folder+last, file)
		want[file] = string(data)
		check("with a FILE")
		saved(out, file, size)

		// It is a file as any other one, and not one that only you may read.
		plain, err := os.Create(filepath.Join(t.TempDir(), "plain"))
		if err != nil {
			t.Fatal(err)
		}
		_ = plain.Close()
		as, _ := os.Stat(plain.Name())
		if is, err := os.Stat(file); err != nil || is.Mode() != as.Mode() {
			t.Errorf("the file has the mode %v (%v), and any other new file %v", is.Mode(), err, as.Mode())
		}

		// Into a directory, under its own name.
		sub := filesWord("dir")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		want[sub] = "a directory"
		out = w.fine("get", w.bucket, folder+last, sub+[]string{"", "/"}[i%2])
		check("into a directory")
		saved(out, filepath.Join(sub, last), size)
		if got := filesIn(t, sub); !maps.Equal(got, map[string]string{last: string(data)}) {
			t.Fatalf("in the directory %s there are %q, want just %q", sub, filesNames(got), last)
		}

		// What is there stays. Only the flag changes that.
		newer := filesBytes(100 + rand.IntN(100))
		w.add(folder+last, newer, "image/png")
		w.refused([]string{"get", w.bucket, folder + last}, last, "-overwrite")
		w.refused([]string{"get", w.bucket, folder + last, file}, file, "-overwrite")
		w.refused([]string{"get", w.bucket, folder + last, sub}, filepath.Join(sub, last), "-overwrite")
		check("what is there")
		if got := filesIn(t, sub); got[last] != string(data) {
			t.Fatalf("%s/%s isn't what it was", sub, last)
		}
		args := []string{"get", w.bucket, folder + last, file}
		out = w.fine(slices.Insert(args, rand.IntN(5), "-overwrite")...)
		want[file] = string(newer)
		check("with -overwrite")
		saved(out, file, len(newer))
		w.fine("get", w.bucket, "-overwrite", folder+last, sub)
		if got := filesIn(t, sub); !maps.Equal(got, map[string]string{last: string(newer)}) {
			t.Fatalf("with -overwrite, in the directory %s there are %q, want just the new %q", sub, filesNames(got), last)
		}
	}

	// A directory isn't a file that could be written over.
	in, name := filesWord("dir"), filesWord("name")
	w.add("a/"+name, []byte("x"), "text/plain")
	for _, d := range []string{name, in, filepath.Join(in, name)} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	filesWrite(t, filepath.Join(in, name, "kept"), []byte("kept"))
	w.refused([]string{"get", "-overwrite", w.bucket, "a/" + name, in}, filepath.Join(in, name))
	w.refused([]string{"get", w.bucket, "a/" + name, in}, filepath.Join(in, name))
	// Without a FILE the name is the file's, and not that of a directory to save it in.
	w.add(name, []byte("x"), "text/plain")
	for _, of := range []string{name, "a/" + name} {
		w.refused([]string{"get", w.bucket, of}, name)
		w.refused([]string{"get", "-overwrite", w.bucket, of}, name)
	}
	if got := filesIn(t, name); len(got) > 0 {
		t.Errorf("in the directory with the file's name there are %q now", filesNames(got))
	}
	want[in], want[name] = "a directory", "a directory"
	check("over a directory")
	if got := filesIn(t, in); !maps.Equal(got, map[string]string{name: "a directory"}) {
		t.Errorf("in %s there are %q", in, filesNames(got))
	}
	gone := filepath.Join(filesWord("gone"), "x")
	w.refused([]string{"get", w.bucket, "a/" + name, gone})
	// A link counts as something that is there, whatever it points to.
	link := filesWord("link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "nothing"), link); err != nil {
		t.Fatal(err)
	}
	w.refused([]string{"get", w.bucket, "a/" + name, link}, link, "-overwrite")
	if to, err := os.Readlink(link); err != nil {
		t.Errorf("the link is gone: %q, %v", to, err)
	}

	// With -overwrite the new file takes the place of the old one. It isn't written into that:
	// whoever still has the old one, by another link to it or open, keeps it as it was.
	old, fresh := string(filesBytes(300)), filesBytes(200)
	w.add("b/"+name, fresh, "text/plain")
	linked, second, target := filesWord("file"), filesWord("second"), filepath.Join(t.TempDir(), "target")
	filesWrite(t, linked, []byte(old))
	filesWrite(t, target, []byte(old))
	if err := errors.Join(os.Link(linked, second), os.Remove(link), os.Symlink(target, link)); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(linked)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	for _, file := range []string{linked, link} {
		w.fine("get", "-overwrite", w.bucket, "b/"+name, file)
		if i, err := os.Lstat(file); err != nil || !i.Mode().IsRegular() {
			t.Errorf("with -overwrite %s is %v (%v), want the new file itself", file, i.Mode(), err)
		}
		if b, err := os.ReadFile(file); err != nil || !bytes.Equal(b, fresh) {
			t.Errorf("with -overwrite %s has %d bytes (%v), want the new %d", file, len(b), err, len(fresh))
		}
	}
	for what, file := range map[string]string{"the other link to it": second, "what a link pointed to": target} {
		if b, err := os.ReadFile(file); err != nil || string(b) != old {
			t.Errorf("with -overwrite %s has changed: %d bytes, %v", what, len(b), err)
		}
	}
	if b, err := io.ReadAll(reader); err != nil || string(b) != old {
		t.Errorf("who had the old file open reads %d bytes now (%v), want the old %d", len(b), err, len(old))
	}
}

// Files can be larger than the memory.
func TestLookAfterFilesLarge(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	const parts = 64 // of a megabyte
	part, sum := filesBytes(1<<20), sha256.New()
	for range parts {
		_, _ = sum.Write(part)
	}
	name := filesWord("large") + ".mp4"
	w.add(name, nil, "video/mp4")
	w.storeInstead(func(rw http.ResponseWriter, _ *http.Request, _ filesObject) bool {
		rw.Header().Set("Content-Length", fmt.Sprint(parts<<20))
		for range parts {
			_, _ = rw.Write(part)
		}
		return true
	})
	sent := sha256.New()
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		n, _ := io.CopyBuffer(struct{ io.Writer }{sent}, r.Body, make([]byte, 32<<10))
		filesAnswer(rw, http.StatusCreated, fmt.Sprintf(`{"name":%q,"size":%d,"contentType":"video/mp4"}`, name, n))
		return true
	})
	for _, args := range [][]string{{"get", w.bucket, name}, {"put", w.bucket, name, name}} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out := w.fine(args...)
		runtime.ReadMemStats(&after)
		if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > parts/2 {
			t.Errorf("%s of a file of %d MiB takes %d MiB of memory on its way, so a large file doesn't fit", args[0], parts, used)
		}
		if !strings.Contains(out, fmt.Sprint(parts<<20)) {
			t.Errorf("%s of a file of %d bytes prints %q", args[0], parts<<20, out)
		}
	}
	got := sha256.New()
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.Copy(got, f); err != nil || !bytes.Equal(got.Sum(nil), sum.Sum(nil)) {
		t.Errorf("the large file isn't the one in the store: %v", err)
	}
	if !bytes.Equal(sent.Sum(nil), sum.Sum(nil)) {
		t.Error("the large file isn't uploaded as it is")
	}
}

// filesHalf serves the first half of a file and then breaks off.
func filesHalf(told bool, during func()) func(http.ResponseWriter, *http.Request, filesObject) bool {
	return func(rw http.ResponseWriter, _ *http.Request, o filesObject) bool {
		if told {
			rw.Header().Set("Content-Length", fmt.Sprint(len(o.data)))
		}
		_, _ = rw.Write(o.data[:len(o.data)/2])
		_ = http.NewResponseController(rw).Flush()
		if during != nil {
			during()
		}
		panic(http.ErrAbortHandler)
	}
}

func TestLookAfterFilesGetBreaksOff(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	name, before := filesWord("")+".pdf", string(filesBytes(500))
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	data := filesBytes(200_000 + rand.IntN(100_000))
	w.add("docs/"+name, data, "application/pdf")
	// under is what there is under the name while the download goes on.
	under := func(want string) func() {
		return func() {
			time.Sleep(20 * time.Millisecond) // for the half to be written
			if b, err := os.ReadFile(filepath.Join(dir, name)); want == "" && !errors.Is(err, fs.ErrNotExist) || want != "" && string(b) != want {
				t.Errorf("during the download there are %d bytes under the name (%v), want the %d from before", len(b), err, len(want))
			}
		}
	}
	page := func(status int, header, value string) func(http.ResponseWriter, *http.Request) bool {
		return func(rw http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/login") {
				_, _ = io.WriteString(rw, "<html>Who are you?</html>")
				return true
			}
			rw.Header().Set(header, value)
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, "<html>Hello</html>")
			return true
		}
	}
	store := func(status int) func(http.ResponseWriter, *http.Request, filesObject) bool {
		return func(rw http.ResponseWriter, _ *http.Request, _ filesObject) bool {
			http.Error(rw, "<Error>later</Error>", status)
			return true
		}
	}
	for _, there := range []string{"", before} {
		want, flags := map[string]string{}, []string{}
		if there != "" {
			filesWrite(t, name, []byte(there))
			want[name], flags = there, []string{"-overwrite"}
		}
		args := slices.Concat([]string{"get"}, flags, []string{w.bucket, "docs/" + name})
		for what, c := range map[string]struct {
			api    func(http.ResponseWriter, *http.Request) bool
			store  func(http.ResponseWriter, *http.Request, filesObject) bool
			signed string
		}{
			"it breaks off":                       {store: filesHalf(true, under(there))},
			"it breaks off, and nobody knew when": {store: filesHalf(false, under(there))},
			"the store says no":                   {store: store(http.StatusForbidden)},
			"the store has lost it":               {store: store(http.StatusNotFound)},
			"the store is busy":                   {store: store(http.StatusServiceUnavailable)},
			"the store has nothing to say":        {store: store(http.StatusAccepted)},
			"the store isn't there":               {signed: "http://127.0.0.1:1"},
			"a web page":                          {api: page(http.StatusOK, "Content-Type", "text/html")},
			"a page to sign in":                   {api: page(http.StatusFound, "Location", "/login")},
			"another page":                        {api: page(http.StatusSeeOther, "Location", "/login")},
			"an answer without an address":        {api: page(http.StatusTemporaryRedirect, "X-Nothing", "")},
			"an answer with an empty address":     {api: page(http.StatusTemporaryRedirect, "Location", "")},
			"moved for good":                      {api: page(http.StatusMovedPermanently, "Location", "/login")},
			"moved for good, as it is":            {api: page(http.StatusPermanentRedirect, "Location", "/login")},
		} {
			w.instead(c.api)
			w.storeInstead(c.store)
			address := w.store.address
			if c.signed != "" {
				w.store.address = c.signed
			}
			out, err := w.ask(args...)
			w.store.address = address
			if err == nil || out != "" {
				t.Errorf("%s: error %v, and get prints %q, want just an error", what, err, out)
			}
			if got := filesIn(t, dir); !maps.Equal(got, want) {
				t.Fatalf("%s: there are %q in the directory, want %q as before", what, filesNames(got), filesNames(want))
			}
			if got := filesIn(t, tmp); len(got) > 0 {
				t.Fatalf("%s: %q are left among the temporary files", what, filesNames(got))
			}
		}
		w.instead(nil)
		// The whole file takes the name only at its end.
		w.storeInstead(func(rw http.ResponseWriter, _ *http.Request, o filesObject) bool {
			_, _ = rw.Write(o.data[:len(o.data)/2])
			_ = http.NewResponseController(rw).Flush()
			under(there)()
			_, _ = rw.Write(o.data[len(o.data)/2:])
			return true
		})
		w.fine(args...)
		if got := filesIn(t, tmp); len(got) > 0 {
			t.Fatalf("%q are left among the temporary files", filesNames(got))
		}
		if got := filesIn(t, dir); !maps.Equal(got, map[string]string{name: string(data)}) {
			t.Fatalf("after all there are %q, want just the whole %q", filesNames(got), name)
		}
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}

	// Somebody else saves a file under the name meanwhile. It stays.
	w.storeInstead(func(http.ResponseWriter, *http.Request, filesObject) bool {
		filesWrite(t, filepath.Join(dir, name), []byte(before))
		return false
	})
	w.refused([]string{"get", w.bucket, "docs/" + name}, name, "-overwrite")
	if got := filesIn(t, dir); !maps.Equal(got, map[string]string{name: before}) {
		t.Errorf("a file that came during the download: there are %q, want just that file", filesNames(got))
	}
}

func TestLookAfterFilesPut(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	is := func(name string, data []byte, types ...string) {
		t.Helper()
		o, ok := w.has(name)
		if !ok || !bytes.Equal(o.data, data) {
			t.Fatalf("%q is there: %v, with %d bytes, want the %d that were uploaded", name, ok, len(o.data), len(data))
		}
		if !slices.ContainsFunc(types, func(typ string) bool { return o.typ == typ || strings.HasPrefix(o.typ, typ+";") }) {
			t.Errorf("%q has the type %q, want %q", name, o.typ, types)
		}
	}
	printed := func(out, name string, size int) {
		t.Helper()
		o, _ := w.has(name)
		if want := fmt.Sprintf("%s\t%d\t%s\n", name, size, o.typ); out != want {
			t.Errorf("put prints %q, want %q, as list does", out, want)
		}
	}
	for _, size := range []int{0, 1, 5000, w.most - 1, w.most} {
		file, name, data := filesOddWord(), filesOddWord()+"/"+filesOddest()+".png", filesBytes(size)
		filesWrite(t, file, data)
		out := w.fine("put", w.bucket, name, file)
		is(name, data, "image/png")
		printed(out, name, size)
	}
	if n := len(w.store.all()); n != 5 {
		t.Errorf("there are %d files, want 5", n)
	}

	// The type goes by the name there, then by the one here.
	types := map[string][]string{"png": {"image/png"}, "jpg": {"image/jpeg"}, "jpeg": {"image/jpeg"}, "gif": {"image/gif"}, "webp": {"image/webp"}, "svg": {"image/svg+xml"},
		"pdf": {"application/pdf"}, "html": {"text/html"}, "css": {"text/css"}, "js": {"text/javascript", "application/javascript"}, "json": {"application/json"},
		"txt": {"text/plain"}, "csv": {"text/csv"}, "md": {"text/markdown"}, "mp3": {"audio/mpeg"}, "mp4": {"video/mp4"}, "zip": {"application/zip", "application/x-zip-compressed"}}
	data := filesBytes(20)
	filesWrite(t, "plain", data)
	filesWrite(t, "music.mp3", data)
	for ending, want := range types {
		name := filesWord("x") + "." + []string{ending, strings.ToUpper(ending)}[rand.IntN(2)]
		w.fine("put", w.bucket, name, []string{"plain", "music.mp3"}[rand.IntN(2)])
		is(name, data, want...)
		here := filesWord("here.x") + "." + []string{ending, strings.ToUpper(ending)}[rand.IntN(2)]
		filesWrite(t, here, data)
		for _, unknown := range []string{filesWord("x"), filesWord("x.png/"), filesWord("x") + "." + filesWord("qq")} {
			w.fine("put", w.bucket, unknown, here)
			is(unknown, data, want...)
		}
	}
	for _, unknown := range []string{filesWord("x"), filesWord("x") + "." + filesWord("qq"), filesWord("png")} {
		w.fine("put", w.bucket, unknown, "plain")
		is(unknown, data, "application/octet-stream")
	}
	for _, typ := range []string{"image/" + filesWord("x-"), "text/plain; charset=" + filesWord("")} {
		name := filesWord("x") + ".png"
		printed(w.fine(slices.Insert([]string{"put", w.bucket, name, "plain"}, 1+rand.IntN(4), "-type="+typ)...), name, len(data))
		if o, _ := w.has(name); o.typ != typ {
			t.Errorf("with -type %q the type is %q", typ, o.typ)
		}
	}

	// Marks that turn the direction of text are escaped as in a list, with every command.
	marked, spelt := "a\u202e"+filesWord("")+"\u2066.png", ""
	spelt = strings.NewReplacer("\u202e", `\u202e`, "\u2066", `\u2066`).Replace(marked)
	if out, want := w.fine("put", w.bucket, "m/"+marked, "plain", "-type", "x/\u2067y"), "m/"+spelt+"\t20\tx/"+`\u2067y`+"\n"; out != want {
		t.Errorf("put prints %q, want %q", out, want)
	}
	is("m/"+marked, data, "x/\u2067y")
	if out := w.fine("get", w.bucket, "m/"+marked); !strings.Contains(out, spelt) || strings.Contains(out, marked) {
		t.Errorf("get prints %q, want %q in it", out, spelt)
	}
	if out := w.fine("delete", w.bucket, "m/"+marked); !strings.Contains(out, "m/"+spelt) || strings.Contains(out, marked) {
		t.Errorf("delete prints %q, want %q in it", out, "m/"+spelt)
	}
	// The API refuses such a name today. What it stores under it is still printed so.
	control := "c\x1b[2J\u009b\n" + filesWord("")
	w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		_, _ = io.Copy(io.Discard, r.Body)
		b, _ := json.Marshal(map[string]any{"name": control, "size": 20, "contentType": "x/\x1by"})
		filesAnswer(rw, map[string]int{http.MethodPut: http.StatusCreated}[r.Method]+map[string]int{http.MethodDelete: http.StatusOK}[r.Method], string(b))
		return true
	})
	for _, args := range [][]string{{"put", w.bucket, control, "plain"}, {"delete", w.bucket, control}} {
		if out := w.fine(args...); strings.Count(out, "\n") != 1 || strings.ContainsAny(out, "\x1b\u009b") || !strings.Contains(out, `c\u001b[2J\u009b`) {
			t.Errorf("%s prints %q, want one line with escapes", args[0], out)
		}
	}
	w.instead(nil)

	// It takes the place of the one that has the name, and nothing else changes.
	name, newer := filesWord("again")+".txt", filesBytes(30)
	w.fine("put", w.bucket, name, "plain")
	was := w.store.all()
	filesWrite(t, "newer", newer)
	w.fine("put", w.bucket, name, "newer")
	is(name, newer, "text/plain")
	now := w.store.all()
	delete(was, w.bucket+"/"+name)
	delete(now, w.bucket+"/"+name)
	if len(was) != len(now) {
		t.Errorf("there were %d other files, and now there are %d", len(was), len(now))
	}

	// What the rules say goes by the type and the token.
	w.fine("put", w.bucket, "images/a.png", "plain")
	w.refused([]string{"put", w.bucket, "images/a.pdf", "plain"}, "may not write", "images/a.pdf")
	w.refused([]string{"put", w.bucket, "images/a.png", "plain", "-type", "text/plain"}, "may not write", "images/a.png", "403")
	w.fine("put", w.bucket, "mine/a.png", "plain")
}

func TestLookAfterFilesDelete(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	folder, last := filesWord("f"), filesOddest()
	name := folder + "/" + last
	names := []string{name, name + "x", name + "/x", folder + "/" + filesWord(""), last, "closed/" + last, "mine/" + last}
	for _, n := range names {
		w.add(n, []byte(n), "image/png")
	}
	other := newFilesBucket(w)
	w.store.set(other+"/"+name, filesObject{data: []byte("other")})
	filesWrite(t, last, []byte("here"))
	left := func(gone ...string) {
		t.Helper()
		all := w.store.all()
		for _, n := range names {
			if _, ok := all[w.bucket+"/"+n]; ok == slices.Contains(gone, n) {
				t.Errorf("%q is there: %v, after deleting %q", n, ok, gone)
			}
		}
		if len(all) != len(names)-len(gone)+1 {
			t.Errorf("there are %d files, want %d", len(all), len(names)-len(gone)+1)
		}
		if !maps.Equal(filesIn(t, dir), map[string]string{last: "here"}) {
			t.Error("the file on this computer has changed")
		}
	}
	w.refused([]string{"delete", w.bucket, folder}, folder, "does not exist", "404")
	w.refused([]string{"delete", w.bucket, folder + "/"})
	w.refused([]string{"delete", w.bucket, folder + "/no" + last}, folder+"/no", "does not exist", "404")
	w.refused([]string{"delete", w.bucket, "closed/" + last}, "may not delete", "closed/", "403")
	left()
	out := w.fine("delete", w.bucket, name)
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, name) || !strings.Contains(out, "deleted") {
		t.Errorf("delete prints %q, want one line with %q and deleted", out, name)
	}
	left(name)
	w.refused([]string{"delete", w.bucket, name}, "does not exist")
	w.fine("delete", w.bucket, "mine/"+last)
	left(name, "mine/"+last)
}

func TestLookAfterFilesSaysWhatWentWrong(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	filesWrite(t, "here", []byte("here"))
	gone := filesWord("gone") + "/" + filesOddWord()
	w.add("closed/a", []byte("x"), "image/png")
	w.refused([]string{"get", w.bucket, "closed/a"}, "may not read", "closed/a", "403")
	w.refused([]string{"get", w.bucket, "closed/b"}, "may not read", "closed/b", "403")
	w.refused([]string{"get", w.bucket, gone, "new"}, gone, "does not exist", "404")
	w.refused([]string{"put", w.bucket, "closed/a", "here"}, "may not write", "closed/a", "403")
	w.refused([]string{"delete", w.bucket, "closed/b"}, "may not delete", "closed/b", "403")

	// Too large, by one byte and by far.
	for i, size := range []int{1, 1, 30 << 20, 30 << 20, 30 << 20} {
		file := fmt.Sprint("large", i)
		filesWrite(t, file, filesBytes(w.most+size))
		w.requests()
		w.refused([]string{"put", w.bucket, "large.png", file}, "too large", "413")
		if len(w.requests()) == 0 {
			t.Errorf("a file of %d bytes is refused, but not by the API, which alone knows its limit", w.most+size)
		}
		_ = os.Remove(file)
	}
	if _, ok := w.has("large.png"); ok {
		t.Error("a file that is too large is there")
	}

	commands := map[string][]string{"list": {"list", w.bucket, "a"}, "get": {"get", w.bucket, "closed/a", "new"}, "put": {"put", w.bucket, "a", "here"}, "delete": {"delete", w.bucket, "closed/a"}}
	elsewhere := 0
	trap := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		elsewhere++
		filesAnswer(rw, http.StatusOK, `{"files":[],"folders":[],"name":"a","size":4,"contentType":"image/png"}`)
	}))
	t.Cleanup(trap.Close)
	why := filesWord("because-")
	for command, args := range commands {
		verb := map[string]string{"put": "may not write", "delete": "may not delete"}[command]
		if verb == "" {
			verb = "may not read"
		}
		for _, c := range []struct {
			status int
			body   string
			words  []string
		}{
			{400, `{"error":"` + why + `"}`, []string{"400", why}},
			{401, `{"error":"invalid token: ` + w.token + `"}`, []string{"401", "invalid token"}},
			{403, `{"error":"` + why + w.token + `"}`, []string{"403", why, verb}},
			{404, "<html>" + w.token + "</html>", []string{"404", "does not exist"}},
			{413, "", []string{"413", "too large"}},
			{500, `{"error":"` + why + `"}`, []string{"500", why}},
			{503, "busy", []string{"503"}},
			{200, "<html>Welcome</html>", nil},
			{200, "", nil},
			{200, "null", nil},
			{200, `"` + why + `"`, nil},
			{201, "<html>Welcome</html>", nil},
			{201, "", nil},
			{204, "", nil},
		} {
			w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
				_, _ = io.Copy(io.Discard, r.Body)
				filesAnswer(rw, c.status, c.body)
				return true
			})
			w.refused(args, c.words...)
		}
		for _, status := range []int{http.StatusOK, http.StatusCreated} {
			w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
				_, _ = io.Copy(io.Discard, r.Body)
				filesAnswer(rw, status, "{}")
				return true
			})
			w.refused(args)
		}
		for _, status := range []int{301, 302, 303, 307, 308} {
			if command == "get" && status == 307 {
				continue // that is how the API says where the file is
			}
			w.instead(func(rw http.ResponseWriter, r *http.Request) bool {
				_, _ = io.Copy(io.Discard, r.Body)
				rw.Header().Set("Location", trap.URL+r.URL.Path)
				rw.WriteHeader(status)
				return true
			})
			if command == "get" {
				w.refused(args)
			} else {
				w.refused(args, fmt.Sprint(status))
			}
		}
	}
	if elsewhere > 0 {
		t.Errorf("%d requests went to where the API points to", elsewhere)
	}
	w.instead(nil)

	// Nobody there, or somebody with another token.
	for command, args := range commands {
		t.Setenv("FLYERBASE_TOKEN", w.token)
		var out bytes.Buffer
		err := storageCmd(append([]string{"-url", "http://127.0.0.1:1"}, args...), &out, nil, nil)
		if err == nil || out.Len() > 0 || !strings.Contains(err.Error(), "127.0.0.1:1") || strings.Contains(err.Error(), w.token) {
			t.Errorf("%s, with nobody at the address: %v, and it prints %q", command, err, out.String())
		}
		t.Setenv("FLYERBASE_TOKEN", "other"+why)
		if err := storageCmd(append([]string{"-url", w.url}, args...), &out, nil, nil); err == nil || out.Len() > 0 || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "other"+why) {
			t.Errorf("%s, with a token that nobody knows: %v, and it prints %q", command, err, out.String())
		}
	}
	// Without a token they ask as somebody who isn't signed in, and without an address at the usual one.
	usual, err := net.Listen("tcp", "localhost:8080")
	if err != nil {
		t.Logf("something else is at the usual address: %v", err)
	} else {
		front, _ := url.Parse(w.url)
		there := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			r.URL.Path = strings.TrimSuffix(front.Path, "/") + r.URL.Path
			w.front.ServeHTTP(rw, r)
		}), ReadHeaderTimeout: time.Minute}
		go func() { _ = there.Serve(usual) }()
		defer func() { _ = there.Close() }()
	}
	w.requests()
	for command, args := range commands {
		t.Setenv("FLYERBASE_TOKEN", "")
		t.Setenv("FLYERBASE_STORAGE_URL", w.url)
		for _, at := range []string{w.url, ""} {
			if at == "" && usual == nil {
				break
			}
			t.Setenv("FLYERBASE_STORAGE_URL", at)
			err := storageCmd(args, io.Discard, nil, nil)
			if closed := slices.Contains(args, "closed/a"); (err != nil) != closed || closed && !strings.Contains(err.Error(), "403") {
				t.Errorf("%s at %q without a token: %v", command, at, err)
			}
			asked := w.requests()
			if len(asked) == 0 {
				t.Errorf("%s at %q without a token asks nobody", command, at)
			}
			for _, r := range asked {
				if _, signed := r.Header["Authorization"]; signed {
					t.Errorf("%s without a token has the header Authorization: %q", command, r.Header.Get("Authorization"))
				}
			}
		}
	}
	if got := filesIn(t, dir); !maps.Equal(got, map[string]string{"here": "here"}) {
		t.Errorf("in the directory there are %q now", filesNames(got))
	}
}

func TestLookAfterFilesSendsNothing(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	filesWrite(t, "here", []byte("here"))
	if err := os.Mkdir("dir", 0o755); err != nil {
		t.Fatal(err)
	}
	a, b := filesWord("a"), filesWord("b")
	w.add(a, []byte("x"), "image/png")
	w.add(b, []byte("x"), "image/png")
	w.add(a+"/"+b, []byte("x"), "image/png")
	w.fine("list", w.bucket) // this one is fine
	w.fine("put", w.bucket, a, "here")
	all := w.store.all()
	w.requests()
	var bad [][]string
	for _, name := range []string{"", "/", "/" + a, a + "/", a + "//" + b, "..", ".", a + "/../" + b, "../" + w.bucket + "/" + b, "./" + a, a + "/.", a + "/.."} {
		bad = append(bad, []string{"get", w.bucket, name, "new"}, []string{"put", w.bucket, name, "here"}, []string{"delete", w.bucket, name})
	}
	for _, bucket := range []string{"", w.bucket + "/" + a, "/" + w.bucket, w.bucket + "/", "..", "."} {
		bad = append(bad, []string{"list", bucket}, []string{"get", bucket, b, "new"}, []string{"put", bucket, b, "here"}, []string{"delete", bucket, b})
	}
	bad = append(bad,
		[]string{"list"}, []string{"list", w.bucket, a, b},
		[]string{"get"}, []string{"get", w.bucket}, []string{"get", w.bucket, a, "new", "newer"},
		[]string{"put"}, []string{"put", w.bucket}, []string{"put", w.bucket, a}, []string{"put", w.bucket, a, "here", "here"},
		[]string{"delete"}, []string{"delete", w.bucket}, []string{"delete", w.bucket, a, b},
		[]string{"put", w.bucket, a, "here", "-type", ""}, []string{"put", w.bucket, a, "here", "-type", " "},
		[]string{"List", w.bucket}, []string{"DELETE", w.bucket, a}, []string{"remove", w.bucket, a}, []string{w.bucket, a}, nil)
	// A flag of another command: the error names it.
	flags := map[string][][]string{
		"overwrite":  {{"put", w.bucket, a, "here", "-overwrite"}, {"delete", w.bucket, a, "-overwrite"}, {"list", w.bucket, "-overwrite"}, {"import", w.bucket, "-overwrite"}},
		"type":       {{"get", w.bucket, a, "new", "-type", "image/png"}, {"delete", w.bucket, a, "-type", "image/png"}, {"list", w.bucket, "-type", "image/png"}, {"import", w.bucket, "-type", "image/png"}},
		"url":        {{"import", w.bucket, "-url", w.url}},
		"token-file": {{"import", w.bucket, "-token-file", "here"}},
	}
	for _, flag := range []string{"dry-run", "no-event", "project=x", "env=x", "nats=nats://127.0.0.1:1", "replicas=3", "s3-endpoint=http://127.0.0.1:1", "s3-bucket=x", "s3-region=x", "rules=http://127.0.0.1:1", "start-after=x", "json"} {
		name, _, _ := strings.Cut(flag, "=")
		flags[name] = [][]string{{"delete", "-" + flag, w.bucket, a}, {"-" + flag, "put", w.bucket, a, "here"}, {"get", w.bucket, a, "new", "-" + flag}, {"list", w.bucket, "-" + flag}}
	}
	t.Setenv("S3_ACCESS_KEY_ID", "")
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = null // for the usage, which nobody has to read here
	t.Cleanup(func() { os.Stderr = stderr; _ = null.Close() })
	words := make([][]string, len(bad))
	for name, some := range flags {
		for _, args := range some {
			bad, words = append(bad, args), append(words, []string{"-" + name})
		}
	}
	for i, args := range bad {
		if len(args) > 0 && args[0] == "import" {
			var out bytes.Buffer // as it is, without the flags that ask adds
			t.Setenv("FLYERBASE_TOKEN", w.token)
			if err := storageCmd(args, &out, nil, nil); err == nil || out.Len() > 0 || !strings.Contains(err.Error(), words[i][0]) {
				t.Errorf("flyerbase storage %q: error %v, want one that names %s", args, err, words[i][0])
			}
			continue
		}
		w.refused(args, words[i]...)
		if asked := w.requests(); len(asked) > 0 {
			t.Errorf("flyerbase storage %q asks for %s %s", args, asked[0].Method, asked[0].URL)
		}
	}
	missing := filesWord("missing")
	w.refused([]string{"put", w.bucket, a, missing}, missing)
	w.refused([]string{"put", w.bucket, a, os.DevNull}, os.DevNull)
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// With somebody at its other end, for a while, so that nobody waits for it forever.
	other, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = other.WriteString("x")
	hangUp := time.AfterFunc(3*time.Second, func() { _ = other.Close() })
	w.refused([]string{"put", w.bucket, a, pipe}, pipe)
	if hangUp.Stop() {
		_ = other.Close()
	}
	w.refused([]string{"put", w.bucket, a, "dir"}, "dir")
	w.refused([]string{"put", w.bucket, a, ""})
	// An address or a token that can't be one.
	for _, c := range [][]string{{"-url", "localhost:8080"}, {"-url", "ftp://localhost"}, {"-url", "http://"}, {"-token-file", missing}, {"-token-file", os.DevNull}, {"-token-file", ""}} {
		var out bytes.Buffer
		t.Setenv("FLYERBASE_STORAGE_URL", w.url)
		t.Setenv("FLYERBASE_TOKEN", w.token)
		if err := storageCmd(append(c, "delete", w.bucket, a), &out, nil, nil); err == nil || out.Len() > 0 {
			t.Errorf("delete with %q: error %v, and it prints %q", c, err, out.String())
		}
	}
	filesWrite(t, "two words", []byte(w.token+" "+missing))
	t.Setenv("FLYERBASE_TOKEN", w.token)
	if err := storageCmd([]string{"-token-file", "two words", "delete", w.bucket, a}, io.Discard, nil, nil); err == nil || strings.Contains(err.Error(), w.token) {
		t.Errorf("delete with a token of two words: %v", err)
	}
	for _, token := range []string{w.token + " " + missing, w.token + "\n" + missing, w.token + "\t" + missing} {
		t.Setenv("FLYERBASE_TOKEN", token)
		for _, args := range [][]string{{"delete", w.bucket, a}, {"list", w.bucket}, {"get", w.bucket, a, "new"}, {"put", w.bucket, a, "here"}} {
			var out bytes.Buffer
			if err := storageCmd(args, &out, nil, nil); err == nil || out.Len() > 0 || strings.Contains(err.Error(), w.token) {
				t.Errorf("%s with something else than a token in $FLYERBASE_TOKEN: error %v, and it prints %q", args[0], err, out.String())
			}
		}
	}
	if asked := w.requests(); len(asked) > 0 {
		t.Errorf("the API was asked for %s %s", asked[0].Method, asked[0].URL)
	}
	t.Setenv("FLYERBASE_TOKEN", " "+w.token+"\n") // as data takes it
	if err := storageCmd([]string{"list", w.bucket}, io.Discard, nil, nil); err != nil {
		t.Errorf("with a token that has a line's end behind it: %v", err)
	}
	now := w.store.all()
	if !maps.EqualFunc(all, now, func(a, b filesObject) bool { return a.typ == b.typ && bytes.Equal(a.data, b.data) }) {
		t.Errorf("there were %q in the store, and now there are %q", slices.Sorted(maps.Keys(all)), slices.Sorted(maps.Keys(now)))
	}
	if got := filesNames(filesIn(t, dir)); !slices.Equal(got, []string{"dir", "here", "two words"}) {
		t.Errorf("in the directory there are %q now", got)
	}
}

// The program itself, its help and its docs.
func TestLookAfterFilesProgram(t *testing.T) {
	w := newFilesWorld(t)
	dir := filesDir(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (stdout, stderr string, code int) {
		cmd := exec.CommandContext(t.Context(), self, append([]string{"storage"}, args...)...)
		cmd.Env = append(os.Environ(), lookAfterFilesEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_STORAGE_URL="+w.url, "FLYERBASE_TOKEN="+w.token)
		cmd.Dir = dir
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil && !errors.As(err, new(*exec.ExitError)) {
			t.Fatal(err)
		}
		return out.String(), errs.String(), cmd.ProcessState.ExitCode()
	}
	w.add("mine/a.txt", []byte("hello"), "text/plain")
	if out, errs, code := run("list", w.bucket, "mine"); code != 0 || errs != "" || out != "mine/a.txt\t5\ttext/plain\n" {
		t.Errorf("list exits with %d and prints %q and %q", code, out, errs)
	}
	if out, errs, code := run("get", w.bucket, "mine/b.txt"); code != 1 || out != "" || !strings.Contains(errs, "does not exist") {
		t.Errorf("get of a file that isn't there exits with %d and prints %q and %q", code, out, errs)
	}
	out, errs, _ := run("-h")
	docs, err := os.ReadFile(path.Join(filesRepo, "docs", "storage.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(docs), "From a terminal\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for where, text := range map[string]string{"flyerbase storage -h": out + errs, `docs/storage.md, under "From a terminal",`: section} {
		for _, name := range []string{"flyerbase storage list ", "flyerbase storage get ", "flyerbase storage put ", "flyerbase storage delete ", "-overwrite", "-type", "-url", "-token-file"} {
			if !strings.Contains(text, name) {
				t.Errorf("%s doesn't name %q", where, name)
			}
		}
	}
	if !strings.Contains(out+errs, "import") || !strings.Contains(out+errs, "-dry-run") {
		t.Error("flyerbase storage -h doesn't tell of import any more")
	}

	// Files that were copied into the store are registered as before, straight in the store.
	copied := newFilesBucket(w)
	for _, name := range []string{"a/1.png", "a/2.png", "a/3.png", "b/4.png"} {
		w.store.set(copied+"/"+name, filesObject{data: []byte("copied"), typ: "image/png"})
	}
	w.requests()
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"import", "-dry-run", copied, "a/"}, []string{"would_register a/1.png\n", "would_register a/2.png\n", "would_register a/3.png\n", "registered 0, known 0, failed 0, would register 3\n"}},
		{[]string{"-start-after", "a/1.png", "import", copied, "a/"}, []string{"registered     a/2.png\n", "registered     a/3.png\n", "registered 2, known 0, failed 0\n"}},
		{[]string{"import", copied, "-no-event", "-project", "demo", "-env", "dev"}, []string{"registered     a/1.png\n", "known          a/2.png\n", "known          a/3.png\n", "registered     b/4.png\n", "registered 2, known 2, failed 0\n"}},
	} {
		var out bytes.Buffer
		if err := storageCmd(c.args, &out, w.store, w.js); err != nil || out.String() != strings.Join(c.want, "") {
			t.Errorf("flyerbase storage %q: error %v, and it prints\n%s\nwant\n%s", c.args, err, out.String(), strings.Join(c.want, ""))
		}
	}
	var lines bytes.Buffer
	if err := storageCmd([]string{"import", "-json", copied, "b/"}, &lines, w.store, w.js); err != nil || lines.String() != `{"name":"b/4.png","outcome":"known"}`+"\n"+`{"registered":0,"known":1,"failed":0,"last":"b/4.png"}`+"\n" {
		t.Errorf("flyerbase storage import -json: error %v, and it prints\n%s", err, lines.String())
	}
	if asked := w.requests(); len(asked) > 0 {
		t.Errorf("import asks the Storage API for %s", asked[0].URL)
	}
}

// filesRepo is the repository, from where the tests start.
var filesRepo = func() string {
	dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	return dir
}()

// What a person sees.
func TestLookAfterFilesDemo(t *testing.T) {
	w := newFilesWorld(t)
	filesDir(t)
	w.bucket = "uploads"
	w.add("flyers/jazz.png", filesBytes(48213), "image/png")
	w.add("flyers/2026/may.pdf", filesBytes(90112), "application/pdf")
	filesWrite(t, "fair.txt", []byte("Book fair, day two\n"))
	t.Setenv("FLYERBASE_STORAGE_URL", w.url)
	t.Setenv("FLYERBASE_TOKEN", w.token)
	var wrong []string
	for _, c := range []struct {
		args  []string
		want  []string
		fails bool
	}{
		{[]string{"list", "uploads", "flyers"}, []string{"flyers/2026/\n", "flyers/jazz.png\t48213\timage/png\n"}, false},
		{[]string{"get", "uploads", "flyers/jazz.png"}, []string{"jazz.png", "48213"}, false},
		{[]string{"get", "uploads", "flyers/jazz.png"}, []string{"jazz.png", "-overwrite"}, true},
		{[]string{"put", "uploads", "flyers/fair.txt", "fair.txt"}, []string{"flyers/fair.txt\t19\ttext/plain"}, false},
		{[]string{"delete", "uploads", "flyers/fair.txt"}, []string{"flyers/fair.txt", "deleted"}, false},
		{[]string{"delete", "uploads", "flyers/fair.txt"}, []string{"does not exist"}, true},
	} {
		var out bytes.Buffer
		err := storageCmd(c.args, &out, nil, nil)
		printed := out.String()
		if err != nil {
			printed += fmt.Sprintf("flyerbase storage: %v\n", err)
		}
		fmt.Printf("$ flyerbase storage %s\n%s", strings.Join(c.args, " "), printed)
		right := (err != nil) == c.fails
		for _, want := range c.want {
			right = right && strings.Contains(printed, want)
		}
		if !right {
			wrong = append(wrong, fmt.Sprintf("%q wants %q", c.args, c.want))
		}
	}
	if _, there := w.has("flyers/fair.txt"); there {
		wrong = append(wrong, "flyers/fair.txt is still there")
	}
	if len(wrong) > 0 {
		t.Error(strings.Join(wrong, "; "))
	}
}
