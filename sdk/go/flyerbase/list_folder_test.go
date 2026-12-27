package flyerbase_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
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

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// listFolderFile is a file as a listing shows it.
type listFolderFile struct {
	Name        string
	Size        int64
	ContentType string
}

// listFolderStore is the store as the Storage API meets it, with files that are only a size and a type.
type listFolderStore struct {
	mu    sync.Mutex
	files map[string]listFolderFile // by key
	keys  []string                  // sorted
}

var errListFolderReads = errors.New("a listing changes nothing in the store")

func (s *listFolderStore) Put(context.Context, string, io.Reader, int64, string) error {
	return errListFolderReads
}

func (s *listFolderStore) PutGeneration(context.Context, string, io.Reader, int64, string, string) error {
	return errListFolderReads
}

func (s *listFolderStore) Mark(context.Context, string, string, string) error {
	return errListFolderReads
}

func (s *listFolderStore) SignGet(context.Context, string, time.Duration) (string, error) {
	return "", errListFolderReads
}

func (s *listFolderStore) Stat(ctx context.Context, key string) (storage.Info, error) {
	size, kind, err := s.Head(ctx, key)
	return storage.Info{Size: size, ContentType: kind}, err
}

func (s *listFolderStore) Head(_ context.Context, key string) (int64, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[key]
	if !ok {
		return 0, "", storage.ErrNotFound
	}
	return f.Size, f.ContentType, nil
}

func (s *listFolderStore) ListPage(_ context.Context, prefix, after string, limit int) (keys []string, _ error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	from, _ := slices.BinarySearch(s.keys, max(prefix, after))
	for _, k := range s.keys[from:] {
		if len(keys) == min(limit, 1000) || !strings.HasPrefix(k, prefix) {
			break
		}
		if k > after {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// listFolderTokens takes a bearer token that is a base64url claims payload.
type listFolderTokens struct{}

func (listFolderTokens) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	return base64.RawURLEncoding.DecodeString(tok)
}

// listFolderTransport is that of a program's own http.Client. It marks the requests, and counts the answers
// that nobody has closed.
type listFolderTransport struct {
	mark string
	open atomic.Int64
}

func (p *listFolderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Program", p.mark)
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		p.open.Add(1)
		resp.Body = &listFolderBody{ReadCloser: resp.Body, closed: sync.OnceFunc(func() { p.open.Add(-1) })}
	}
	return resp, err
}

type listFolderBody struct {
	io.ReadCloser
	closed func()
}

func (b *listFolderBody) Close() error {
	b.closed()
	return b.ReadCloser.Close()
}

// listFolderEndless are more requests than any call here needs.
const listFolderEndless = 5000

// listFolderWorld is the Storage API with a bucket, where everybody may read what is below users/{their id}/.
type listFolderWorld struct {
	t       *testing.T
	store   *listFolderStore
	api     *storage.API
	url     string
	bucket  string
	program *listFolderTransport

	mu    sync.Mutex
	asked []*http.Request
	total int // since a folder was begun
	// instead answers the nth request, from 1, unless it returns false. Then the API does.
	instead func(n int, w http.ResponseWriter, r *http.Request) bool
}

func newListFolderWorld(t *testing.T) *listFolderWorld {
	t.Helper()
	rs, err := rules.LoadDir("../../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	w := &listFolderWorld{
		t: t, bucket: listFolderWord("bucket"), program: &listFolderTransport{mark: listFolderWord("program")},
		store: &listFolderStore{files: map[string]listFolderFile{}},
	}
	w.api = &storage.API{
		Blobs: w.store, Rules: rules.New(rs), Project: "demo", Env: "dev",
		Auth: caller.Authenticator{Verifier: listFolderTokens{}}, Source: "//flyerbase/test/storage",
	}
	prefix, api := "/"+listFolderWord("edge"), w.api.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-Program") != w.program.mark {
			t.Errorf("%s %s: want a GET through the client's own http.Client", r.Method, r.URL)
		}
		w.mu.Lock()
		w.asked = append(w.asked, r)
		w.total++
		n, total, instead := len(w.asked), w.total, w.instead
		w.mu.Unlock()
		if total == listFolderEndless {
			t.Error("the calls ask for pages without an end")
		}
		if total >= listFolderEndless {
			http.Error(rw, "enough", http.StatusTeapot)
			return
		}
		if instead == nil || !instead(n, rw, r) {
			http.StripPrefix(prefix, api).ServeHTTP(rw, r)
		}
	}))
	t.Cleanup(func() {
		if n := w.program.open.Load(); n != 0 {
			t.Errorf("%d answers of the API are still open, and each keeps a connection", n)
		}
		srv.Close()
	})
	w.url = srv.URL + prefix + "/"
	return w
}

// answers sets instead, and has the count of requests begin anew.
func (w *listFolderWorld) answers(instead func(n int, w http.ResponseWriter, r *http.Request) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked, w.total, w.instead = nil, 0, instead
}

// begin has the count that finds calls without an end begin anew.
func (w *listFolderWorld) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total = 0
}

// count is how many requests came since a folder was begun.
func (w *listFolderWorld) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total
}

// since returns what the API was asked since the last time.
func (w *listFolderWorld) since() []*http.Request {
	w.mu.Lock()
	defer w.mu.Unlock()
	asked := w.asked
	w.asked = nil
	return asked
}

// put puts files into the bucket, each of another size and type, and returns them sorted.
func (w *listFolderWorld) put(names ...string) []listFolderFile {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	kinds := []string{"image/png", "text/plain; charset=utf-8", "", "application/x-" + listFolderWord("kind")}
	var files []listFolderFile
	for _, n := range names {
		f := listFolderFile{Name: n, Size: rand.Int64N(1 << (1 + rand.IntN(52))), ContentType: kinds[rand.IntN(len(kinds))]}
		w.store.files[w.bucket+"/"+n] = f
		files = append(files, f)
	}
	w.store.keys = slices.Sorted(maps.Keys(w.store.files))
	slices.SortFunc(files, func(a, b listFolderFile) int { return cmp.Compare(a.Name, b.Name) })
	return files
}

// as is the bucket for the person with this id, in a program of its own.
func (w *listFolderWorld) as(uid string) flyerbase.BucketRef {
	return w.client(w.url, flyerbase.StaticToken(listFolderToken(uid))).Bucket(w.bucket)
}

func (w *listFolderWorld) client(base string, token flyerbase.TokenSource, opts ...flyerbase.Option) *flyerbase.Client {
	return flyerbase.New(base, token, append(opts, flyerbase.WithHTTPClient(&http.Client{Transport: w.program}))...)
}

func listFolderToken(uid string) string {
	b, _ := json.Marshal(caller.Claims{Sub: uid})
	return base64.RawURLEncoding.EncodeToString(b)
}

// listFolderWord is another word in each run.
func listFolderWord(prefix string) string { return fmt.Sprintf("%s-%08x", prefix, rand.Uint32()) }

// listFolderSeen is what is on some pages, sorted, since nobody promises an order.
type listFolderSeen struct {
	files   []listFolderFile
	folders []string
}

func listFolderOn(pages ...*flyerbase.Listing) (s listFolderSeen) {
	for _, p := range pages {
		for _, f := range p.Files {
			s.files = append(s.files, listFolderFile{f.Name, f.Size, f.ContentType})
		}
		s.folders = append(s.folders, p.Folders...)
	}
	slices.SortFunc(s.files, func(a, b listFolderFile) int { return cmp.Compare(a.Name, b.Name) })
	slices.Sort(s.folders)
	return s
}

func listFolderCount(p *flyerbase.Listing) int { return len(p.Files) + len(p.Folders) }

// want compares what is on the pages with these files and folders.
func (w *listFolderWorld) want(what string, files []listFolderFile, folders []string, pages ...*flyerbase.Listing) {
	w.t.Helper()
	got, want := listFolderOn(pages...), listFolderSeen{files: files, folders: slices.Sorted(slices.Values(folders))}
	if len(got.files) != len(want.files) || len(got.files) > 0 && !reflect.DeepEqual(got.files, want.files) || !slices.Equal(got.folders, want.folders) {
		w.t.Errorf("%s has %d files and the folders %.900q, want %d and %.900q. The files are\n%.900s, want\n%.900s",
			what, len(got.files), got.folders, len(want.files), want.folders, fmt.Sprintf("%+v", got.files), fmt.Sprintf("%+v", want.files))
	}
}

// all lists a folder without pages.
func (w *listFolderWorld) all(b flyerbase.BucketRef, folder string) *flyerbase.Listing {
	w.t.Helper()
	w.begin()
	l, err := b.ListAll(w.t.Context(), folder)
	if err != nil || l == nil {
		w.t.Fatalf("all of %q: %v, %v", folder, l, err)
	}
	if l.NextPageToken != "" {
		w.t.Errorf("all of %q has the token %q, as if there were more", folder, l.NextPageToken)
	}
	return l
}

// pages lists a folder page by page, each as another program and of a size of its own.
func (w *listFolderWorld) pages(uid, folder string, size func() int) (pages []*flyerbase.Listing) {
	w.t.Helper()
	w.begin()
	token := ""
	for {
		n, before := size(), w.count()
		p, err := w.as(uid).List(w.t.Context(), folder, flyerbase.ListOptions{PageSize: n, PageToken: token})
		if err != nil || p == nil {
			w.t.Fatalf("page %d of %q: %v, %v", len(pages)+1, folder, p, err)
		}
		if got := w.count() - before; got != 1 {
			w.t.Fatalf("page %d of %q, with %d files and folders, takes %d requests, want one", len(pages)+1, folder, listFolderCount(p), got)
		}
		if got := listFolderCount(p); got > n {
			w.t.Fatalf("page %d of %q has %d files and folders, want at most %d", len(pages)+1, folder, got, n)
		}
		pages = append(pages, p)
		if token = p.NextPageToken; token == "" {
			return pages
		}
	}
}

// listFolderOdd are names that mean something else in an address, unless they are escaped.
var listFolderOdd = []string{"jazz night", "a&pageSize=1", "50%", "c++", "#1", "what?", "é", "日本", "a=b;c", "x%2Fy", `q"uote\`, "+", "~"}

// All of a folder comes back at once, however many pages it has, with its files and the folders in it.
func TestListFolderAll(t *testing.T) {
	w := newListFolderWorld(t)
	uid := listFolderWord("ana")
	home := "users/" + uid
	var names, folders []string
	for i := range 2100 + rand.IntN(50) { // the API gives 1000 at most on a page
		if i%20 == 0 {
			folder := fmt.Sprintf("%s/f%04d", home, i)
			folders = append(folders, folder)
			names = append(names, folder+"/x/deep.txt")
			continue
		}
		names = append(names, fmt.Sprintf("%s/%s%04d", home, strings.Repeat("n", rand.IntN(4)), i))
	}
	for _, odd := range listFolderOdd {
		folders = append(folders, home+"/"+odd+".d")
		names = append(names, home+"/"+odd, home+"/"+odd+".d/"+odd+"/inside")
	}
	files := slices.DeleteFunc(w.put(names...), func(f listFolderFile) bool {
		return strings.Contains(strings.TrimPrefix(f.Name, home+"/"), "/")
	})
	ana := w.as(uid)
	w.want("the folder", files, folders, w.all(ana, home))
	w.want("the folder with a slash", files, folders, w.all(ana, home+"/"))
	w.want("the bucket", nil, []string{"users"}, w.all(ana, ""))
	for _, odd := range listFolderOdd {
		folder := home + "/" + odd + ".d"
		w.want(folder, nil, []string{folder + "/" + odd}, w.all(ana, folder))
		inside := folder + "/" + odd
		got := w.all(ana, inside)
		if len(got.Files) != 1 || got.Files[0].Name != inside+"/inside" || len(got.Folders) != 0 {
			t.Errorf("%q has %+v, want the file in it", inside, got)
		}
	}

	// Many at a time, on one client.
	var wg sync.WaitGroup
	for i := range 6 {
		folder := folders[i]
		wg.Go(func() {
			for range 10 {
				if l, err := ana.ListAll(t.Context(), folder); err != nil || len(l.Files) != 0 || !slices.Equal(l.Folders, []string{folder + "/x"}) {
					t.Errorf("all of %q, at the same time as others: %+v, %v", folder, l, err)
				}
			}
		})
	}
	wg.Wait()
}

// A program asks for a page at a time, and another one goes on from there.
func TestListFolderPages(t *testing.T) {
	w := newListFolderWorld(t)
	uid := listFolderWord("ana")
	home := "users/" + uid
	var names, folders []string
	for i := range 130 + rand.IntN(40) {
		if i%7 == 0 {
			folders = append(folders, fmt.Sprintf("%s/%03d d", home, i))
			names = append(names, folders[len(folders)-1]+"/in/it")
			continue
		}
		names = append(names, fmt.Sprintf("%s/%03d é", home, i))
	}
	files := slices.DeleteFunc(w.put(names...), func(f listFolderFile) bool { return strings.HasSuffix(f.Name, "/in/it") })
	for _, size := range []int{1, 2 + rand.IntN(20), len(names) - 1, len(names), len(names) + 1, 1000} {
		pages := w.pages(uid, home, func() int { return size })
		w.want(fmt.Sprintf("the folder, %d a page,", size), files, folders, pages...)
		if want := (len(names) + size - 1) / size; len(pages) != want {
			t.Errorf("%d files and folders, %d a page, are on %d pages, want %d", len(names), size, len(pages), want)
		}
		for i, p := range pages[:len(pages)-1] {
			if listFolderCount(p) != size {
				t.Errorf("page %d has %d files and folders, want the %d that were asked for", i+1, listFolderCount(p), size)
			}
		}
	}
	w.want("the bucket, in pages,", nil, []string{"users"}, w.pages(uid, "", func() int { return 1 + rand.IntN(30) })...)
	w.want("the folder, in pages of any size,", files, folders, w.pages(uid, home+"/", func() int { return 1 + rand.IntN(30) })...)

	// Without a size it is the API's own, also when going on.
	first, err := w.as(uid).List(t.Context(), home, flyerbase.ListOptions{})
	if err != nil || listFolderCount(first) != storage.DefaultPageSize || first.NextPageToken == "" {
		t.Fatalf("a page without a size: %+v, %v, want the API's %d", first, err, storage.DefaultPageSize)
	}
	second, err := w.as(uid).List(t.Context(), home, flyerbase.ListOptions{PageToken: first.NextPageToken})
	if err != nil || second.NextPageToken != "" {
		t.Fatalf("the page after it: %+v, %v", second, err)
	}
	w.want("both pages", files, folders, first, second)
	// The same token gives the same page again: it is the program that keeps where it is.
	again, err := w.as(uid).List(t.Context(), home, flyerbase.ListOptions{PageToken: first.NextPageToken})
	if err != nil || !reflect.DeepEqual(listFolderOn(again), listFolderOn(second)) {
		t.Errorf("the page after it, once more: %+v, %v", again, err)
	}
}

// Everybody sees what they may read, and a page that is short, or empty, isn't the end.
func TestListFolderReads(t *testing.T) {
	w := newListFolderWorld(t)
	ana, al := listFolderWord("ana"), listFolderWord("al")
	var als []string
	for i := range 40 {
		als = append(als, fmt.Sprintf("users/%s/%02d/x", al, i))
	}
	w.put(als...)
	w.put("users/readme", "shared/x", "top")
	files := w.put("users/"+ana+"/a", "users/"+ana+"/b", "users/"+ana+"/c/d", "users/"+ana+"/z")
	files = slices.Delete(files, 2, 3)
	for what, limit := range map[string]time.Duration{"": 0, ", by an API that hardly looks at any file for a page": 1} {
		w.api.ListTime = limit
		w.want("the bucket"+what, nil, []string{"users"}, w.all(w.as(ana), ""))
		w.want("users"+what, nil, []string{"users/" + ana}, w.all(w.as(ana), "users"))
		w.want("Ana's folder"+what, files, []string{"users/" + ana + "/c"}, w.all(w.as(ana), "users/"+ana))
		w.want("Al's folder, to Ana,"+what, nil, nil, w.all(w.as(ana), "users/"+al))
	}
	w.api.ListTime = 1
	pages := w.pages(ana, "users/"+al, func() int { return 10 })
	if len(pages) < 3 {
		t.Fatalf("there are %d pages, want many empty ones", len(pages))
	}
	w.want("Al's folder, to Ana, in pages,", nil, nil, pages...)
	if pages = w.pages(ana, "", func() int { return 10 }); len(pages) < 3 {
		t.Fatalf("there are %d pages, want many empty ones", len(pages))
	}
	w.want("the bucket in pages", nil, []string{"users"}, pages...)
	w.want("Ana's folder in pages", files, []string{"users/" + ana + "/c"}, w.pages(ana, "users/"+ana, func() int { return 10 })...)

	// Short and empty pages from an API that says so, many in a row, up to the last one, which is empty too.
	w.answers(func(n int, rw http.ResponseWriter, r *http.Request) bool {
		at, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Query().Get("pageToken"), "~+/=&"))
		if at != n-1 {
			t.Errorf("request %d has the token %q, want that of the page before", n, r.URL.Query().Get("pageToken"))
		}
		page := map[string]any{"files": []any{}, "folders": []string{}, "nextPageToken": fmt.Sprintf("~+/=&%d", n)}
		switch n {
		case 3:
			page["files"] = []any{map[string]any{"name": "f/a", "size": 7, "contentType": "a/b"}}
		case 5:
			page["folders"] = []string{"f/d"}
		case 40:
			delete(page, "nextPageToken")
		}
		_ = json.NewEncoder(rw).Encode(page)
		return true
	})
	w.want("the folder", []listFolderFile{{"f/a", 7, "a/b"}}, []string{"f/d"}, w.all(w.as(ana), "f"))
	if n := len(w.since()); n != 40 {
		t.Errorf("all of the folder takes %d requests, want one for each of its 40 pages", n)
	}
	w.want("the folder in pages", []listFolderFile{{"f/a", 7, "a/b"}}, []string{"f/d"}, w.pages(ana, "f", func() int { return 10 })...)
}

// However many pages there are, ListAll reads each of them once, and List only its own.
func TestListFolderManyPages(t *testing.T) {
	w := newListFolderWorld(t)
	last := 1100 + rand.IntN(400)
	var files []listFolderFile
	var folders []string
	for i := range last {
		switch i % 4 {
		case 1:
			files = append(files, listFolderFile{fmt.Sprintf("f/%05d", i), int64(i), "a/b"})
		case 2:
			folders = append(folders, fmt.Sprintf("f/%05d", i))
		}
	}
	w.answers(func(_ int, rw http.ResponseWriter, r *http.Request) bool {
		at := 0
		if token := r.URL.Query().Get("pageToken"); token != "" {
			var err error
			if at, err = strconv.Atoi(strings.TrimPrefix(token, "t")); err != nil || at < 1 || at >= last {
				t.Errorf("it asks for a page with the token %q, which nobody gave", token)
				at = last - 1
			}
		}
		page := map[string]any{"files": []any{}, "folders": []string{}}
		switch at % 4 {
		case 1:
			page["files"] = []any{map[string]any{"name": fmt.Sprintf("f/%05d", at), "size": at, "contentType": "a/b"}}
		case 2:
			page["folders"] = []string{fmt.Sprintf("f/%05d", at)}
		}
		if at < last-1 {
			page["nextPageToken"] = fmt.Sprintf("t%d", at+1)
		}
		_ = json.NewEncoder(rw).Encode(page)
		return true
	})
	w.want(fmt.Sprintf("the folder with %d pages", last), files, folders, w.all(w.as("ana"), "f"))
	if n := w.count(); n != last {
		t.Errorf("all of the folder takes %d requests, want one for each of its %d pages", n, last)
	}
	for _, size := range []int{0, 1, 2, 10, 1000} {
		for at := range 4 { // empty, with a file, with a folder, empty
			w.begin()
			opts := flyerbase.ListOptions{PageSize: size}
			if at > 0 {
				opts.PageToken = fmt.Sprintf("t%d", at)
			}
			p, err := w.as("ana").List(t.Context(), "f", opts)
			if err != nil || p == nil || p.NextPageToken != fmt.Sprintf("t%d", at+1) || listFolderCount(p) != []int{0, 1, 1, 0}[at] {
				t.Errorf("page %d, of %d at most: %+v, %v, want what the API has on it", at+1, size, p, err)
			}
			if n := w.count(); n != 1 {
				t.Errorf("page %d, of %d at most, takes %d requests, want one", at+1, size, n)
			}
		}
	}
}

// A folder with nothing in it, and one that isn't there, are empty lists and no error.
func TestListFolderEmpty(t *testing.T) {
	w := newListFolderWorld(t)
	uid := listFolderWord("ana")
	home := "users/" + uid
	w.put(home+"/files/x", home+"/file")
	for _, folder := range []string{home + "/nowhere", home + "/nowhere/", home + "/file", home + "/fil", "nobody/s", home + "/files/x"} {
		if l := w.all(w.as(uid), folder); listFolderCount(l) != 0 {
			t.Errorf("all of %q is %+v, want nothing", folder, l)
		}
		if l := w.pages(uid, folder, func() int { return 3 }); len(l) != 1 || listFolderCount(l[0]) != 0 {
			t.Errorf("%q has %d pages, want an empty one: %+v", folder, len(l), l[0])
		}
	}
	w.bucket = listFolderWord("other")
	if l := w.all(w.as(uid), ""); listFolderCount(l) != 0 {
		t.Errorf("a bucket without a file has %+v", l)
	}
}

// wantError is an error of the API as the SDK's other calls have it, with nothing of the folder.
func (w *listFolderWorld) wantError(what string, l *flyerbase.Listing, err error, status int, says string) {
	w.t.Helper()
	var e *flyerbase.Error
	if l != nil || !errors.As(err, &e) || e.Status != status || !strings.Contains(e.Message, says) {
		w.t.Errorf("%s: %+v, %v, want nothing but an *Error with the status %d that says %q", what, l, err, status, says)
	}
}

// What the API refuses is an *Error, as from the SDK's other calls.
func TestListFolderRefused(t *testing.T) {
	w := newListFolderWorld(t)
	uid := listFolderWord("ana")
	home := "users/" + uid
	w.put(home+"/a", home+"/b", home+"/c", home+"/d/e")
	ctx := t.Context()
	first, err := w.as(uid).List(ctx, home, flyerbase.ListOptions{PageSize: 1})
	if err != nil || first.NextPageToken == "" {
		t.Fatalf("the first page: %+v, %v", first, err)
	}
	for what, ask := range map[string]struct {
		folder string
		opts   flyerbase.ListOptions
		says   string
	}{
		"a token that nobody gave":  {home, flyerbase.ListOptions{PageToken: listFolderWord("x")}, "pageToken"},
		"a token of another folder": {home + "/d", flyerbase.ListOptions{PageToken: first.NextPageToken}, "pageToken"},
		"a folder that can't be":    {home + "/../x", flyerbase.ListOptions{}, "folder"},
	} {
		l, err := w.as(uid).List(ctx, ask.folder, ask.opts)
		w.wantError(what, l, err, http.StatusBadRequest, ask.says)
	}
	for _, size := range []int{-1, -100, storage.MaxPageSize + 1} {
		if l, err := w.as(uid).List(ctx, home, flyerbase.ListOptions{PageSize: size}); err == nil || l != nil {
			t.Errorf("a page of %d: %+v, %v, want an error", size, l, err)
		}
	}
	for _, folder := range []string{home + "/../x", "..", "./" + home, "/", "//", "/" + home, "/" + home + "/", home + "/\x01"} {
		l, err := w.as(uid).ListAll(ctx, folder)
		w.wantError(fmt.Sprintf("all of %q, which can't be a folder,", folder), l, err, http.StatusBadRequest, "folder")
		l, err = w.as(uid).List(ctx, folder, flyerbase.ListOptions{})
		w.wantError(fmt.Sprintf("a page of %q, which can't be a folder,", folder), l, err, http.StatusBadRequest, "folder")
	}

	stranger := w.client(w.url, flyerbase.StaticToken("*")).Bucket(w.bucket)
	l, err := stranger.List(ctx, home, flyerbase.ListOptions{})
	w.wantError("a page with a bad token", l, err, http.StatusUnauthorized, "")
	if !errors.Is(err, flyerbase.ErrUnauthenticated) {
		t.Errorf("a page with a bad token: %v, want ErrUnauthenticated", err)
	}
	if l, err = stranger.ListAll(ctx, home); l != nil || !errors.Is(err, flyerbase.ErrUnauthenticated) {
		t.Errorf("all of it with a bad token: %+v, %v, want ErrUnauthenticated", l, err)
	}
}

// If a page can't be read, whichever it is, that is an error, and never a list that looks complete.
func TestListFolderPageFails(t *testing.T) {
	w := newListFolderWorld(t)
	uid := listFolderWord("ana")
	says := listFolderWord("because")
	answer := func(status int, body string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Type", "application/json")
			rw.WriteHeader(status)
			_, _ = io.WriteString(rw, body)
		}
	}
	page := `{"files":[{"name":"f/a","size":1,"contentType":"a/b"}],"folders":["f/d"],"nextPageToken":"more"}`
	bad := map[string]struct {
		answer http.HandlerFunc
		status int // of the *Error, or 0 for another kind
	}{
		"half an answer": {func(rw http.ResponseWriter, _ *http.Request) {
			rw.Header().Set("Content-Length", strconv.Itoa(len(page)))
			_, _ = io.WriteString(rw, page[:len(page)/2])
		}, 0},
		"half a page":           {answer(http.StatusOK, page[:len(page)-24]), 0},
		"no answer":             {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 0},
		"an empty answer":       {answer(http.StatusOK, ""), 0},
		"no content":            {answer(http.StatusNoContent, ""), 0},
		"a page of a website":   {answer(http.StatusOK, "<html>Sign in</html>"), 0},
		"an answer without any": {answer(http.StatusOK, "{}"), 0},
		"one without files":     {answer(http.StatusOK, `{"folders":[]}`), 0},
		"one without folders":   {answer(http.StatusOK, `{"files":[]}`), 0},
		"another kind of files": {answer(http.StatusOK, `{"files":{},"folders":[]}`), 0},
		"a website's error":     {answer(http.StatusBadGateway, "<html>"), http.StatusBadGateway},
	}
	for _, status := range []int{300, 400, 401, 403, 404, 409, 429, 500, 503} {
		bad[strconv.Itoa(status)] = struct {
			answer http.HandlerFunc
			status int
		}{answer(status, `{"error":"`+says+`"}`), status}
	}
	for what, b := range bad {
		for good := range 3 {
			w.answers(func(n int, rw http.ResponseWriter, r *http.Request) bool {
				if n <= good {
					answer(http.StatusOK, page)(rw, r)
				} else {
					b.answer(rw, r)
				}
				return true
			})
			l, err := w.as(uid).ListAll(t.Context(), "f")
			what := fmt.Sprintf("all of a folder with %s after %d pages", what, good)
			listFolderFails(w, what, says, l, err, b.status)
		}
		w.answers(func(_ int, rw http.ResponseWriter, r *http.Request) bool { b.answer(rw, r); return true })
		l, err := w.as(uid).List(t.Context(), "f", flyerbase.ListOptions{PageToken: "more"})
		listFolderFails(w, "a page that is "+what, says, l, err, b.status)
	}
	for status, is := range map[int]error{401: flyerbase.ErrUnauthenticated, 403: flyerbase.ErrPermissionDenied, 404: flyerbase.ErrNotFound} {
		w.answers(func(_ int, rw http.ResponseWriter, r *http.Request) bool { answer(status, "{}")(rw, r); return true })
		if _, err := w.as(uid).List(t.Context(), "f", flyerbase.ListOptions{}); !errors.Is(err, is) {
			t.Errorf("a page with %d: %v, want %v", status, err, is)
		}
		if _, err := w.as(uid).ListAll(t.Context(), "f"); !errors.Is(err, is) {
			t.Errorf("all of a folder with %d: %v, want %v", status, err, is)
		}
	}

	// The API has a bad moment, and is well again. Whoever asks once more has to go on where it was.
	home := "users/" + uid
	files := w.put(home+"/a", home+"/b", home+"/c", home+"/d", home+"/e", home+"/f")
	w.api.ListTime = 1
	for _, b := range []string{"no answer", "503", "500", "429", "an empty answer"} {
		for at := range 5 {
			w.answers(func(n int, rw http.ResponseWriter, r *http.Request) bool {
				if n == at+1 {
					bad[b].answer(rw, r)
				}
				return n == at+1
			})
			l, err := w.as(uid).ListAll(t.Context(), home)
			if err == nil && l != nil {
				w.want(fmt.Sprintf("the folder, with %s once instead of page %d,", b, at+1), files, nil, l)
			} else if err == nil || l != nil {
				t.Errorf("the folder, with %s once instead of page %d: %+v, %v, want all of it or an error", b, at+1, l, err)
			}
		}
	}

	// The program stops in the middle, or has no token any more.
	ctx, cancel := context.WithCancel(t.Context())
	w.answers(func(n int, rw http.ResponseWriter, r *http.Request) bool {
		if n == 3 {
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return true
		}
		answer(http.StatusOK, page)(rw, r)
		return true
	})
	if l, err := w.as(uid).ListAll(ctx, "f"); l != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("all of a folder, stopped in the middle: %+v, %v, want %v", l, err, context.Canceled)
	}
	if l, err := w.as(uid).List(ctx, "f", flyerbase.ListOptions{}); l != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("a page after that: %+v, %v, want %v", l, err, context.Canceled)
	}
	w.answers(func(_ int, rw http.ResponseWriter, r *http.Request) bool {
		answer(http.StatusOK, page)(rw, r)
		return true
	})
	gone, left := errors.New(says), 2
	short := w.client(w.url, func(context.Context) (string, error) {
		if left--; left < 0 {
			return "", gone
		}
		return listFolderToken(uid), nil
	}).Bucket(w.bucket)
	if l, err := short.ListAll(t.Context(), "f"); l != nil || !errors.Is(err, gone) {
		t.Errorf("all of a folder without a token for its third page: %+v, %v, want %v", l, err, gone)
	}
}

// listFolderFails looks at what came of a page that can't be read. Without a status, it is an error of any kind.
func listFolderFails(w *listFolderWorld, what, says string, l *flyerbase.Listing, err error, status int) {
	w.t.Helper()
	switch {
	case status == 0 && (l != nil || err == nil):
		w.t.Errorf("%s: %+v, %v, want nothing but an error", what, l, err)
	case status == http.StatusBadGateway:
		w.wantError(what, l, err, status, http.StatusText(status))
	case status != 0:
		w.wantError(what, l, err, status, says)
	}
}

// The calls go where the SDK's other calls to the Storage API go, with the token as it is by then.
func TestListFolderRequests(t *testing.T) {
	w := newListFolderWorld(t)
	page := func(token string) func(int, http.ResponseWriter, *http.Request) bool {
		return func(n int, rw http.ResponseWriter, _ *http.Request) bool {
			if n > 2 {
				token = ""
			}
			_, _ = fmt.Fprintf(rw, `{"files":[],"folders":[],"nextPageToken":%q}`, token)
			return true
		}
	}
	var tokens atomic.Int64
	token := func(context.Context) (string, error) { return fmt.Sprintf("t%d", tokens.Add(1)), nil }
	bucket, folder := "b "+listFolderWord("ü")+"/?#%2F", " "+listFolderWord("f")+"/&x=1 +%20 "
	for what, c := range map[string]*flyerbase.Client{
		"at the client's URL":  w.client(w.url, token),
		"at the Storage API's": w.client("http://127.0.0.1:1", token, flyerbase.WithStorageURL(w.url)),
	} {
		base, _ := url.Parse(w.url)
		look := func(asked []*http.Request, first int64) {
			t.Helper()
			for i, r := range asked {
				if got, want := r.URL.EscapedPath(), base.Path+"v1/buckets/"+url.PathEscape(bucket)+"/objects"; got != want {
					t.Errorf("%s, it asks for %s, want %s", what, got, want)
				}
				if got, want := r.Header.Get("Authorization"), fmt.Sprintf("Bearer t%d", first+int64(i)); got != want {
					t.Errorf("%s, request %d has the token %q, want one of its own, %q", what, i+1, got, want)
				}
				if got := r.URL.Query()["folder"]; len(got) != 1 || got[0] != folder {
					t.Errorf("%s, it asks for the folder %q, want %q", what, got, folder)
				}
			}
		}
		w.answers(page("~a+b/c=&%20"))
		next := tokens.Load() + 1
		if _, err := c.Bucket(bucket).ListAll(t.Context(), folder); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		asked := w.since()
		look(asked, next)
		if len(asked) != 3 || asked[1].URL.Query().Get("pageToken") != "~a+b/c=&%20" || asked[0].URL.Query().Get("pageToken") != "" {
			t.Errorf("%s, all of a folder with 3 pages is %d requests, or their tokens are others", what, len(asked))
		}
		next = tokens.Load() + 1
		if _, err := c.Bucket(bucket).List(t.Context(), folder, flyerbase.ListOptions{PageSize: 17, PageToken: "~a+b/c=&%20"}); err != nil {
			t.Errorf("%s: %v", what, err)
		}
		asked = w.since()
		look(asked, next)
		if len(asked) != 1 || asked[0].URL.Query().Get("pageToken") != "~a+b/c=&%20" || asked[0].URL.Query().Get("pageSize") != "17" {
			t.Errorf("%s, a page is %d requests, or asks for another page or size", what, len(asked))
		}
		// A file's own calls go on as they did.
		if _, _, err := c.Bucket(bucket).Object("a b/c#1").URL(t.Context()); err != nil {
			t.Errorf("%s, a file's URL: %v", what, err)
		}
		if asked = w.since(); len(asked) != 1 || asked[0].URL.EscapedPath() != base.Path+"v1/buckets/"+url.PathEscape(bucket)+"/objects/a%20b/c%231" {
			t.Errorf("%s, a file's URL is %d requests, or asks for something else", what, len(asked))
		}
	}
}

// What a program leaves out isn't sent, and what it says goes to the API as it is.
func TestListFolderSends(t *testing.T) {
	w := newListFolderWorld(t)
	type key struct{}
	mark := listFolderWord("ctx")
	ctx := context.WithValue(t.Context(), key{}, mark)
	const pages = 3
	w.answers(func(n int, rw http.ResponseWriter, _ *http.Request) bool {
		next := ""
		if n < pages {
			next = "more"
		}
		_, _ = fmt.Fprintf(rw, `{"files":[],"folders":[],"nextPageToken":%q}`, next)
		return true
	})
	var askedFor atomic.Int64
	for what, c := range map[string]struct {
		token flyerbase.TokenSource
		auth  []string
	}{
		"no TokenSource": {nil, nil},
		"an empty token": {flyerbase.StaticToken(""), nil},
		"a TokenSource that looks at its context": {func(ctx context.Context) (string, error) {
			askedFor.Add(1)
			if ctx.Value(key{}) != mark {
				t.Error("the TokenSource gets another context than the caller's")
			}
			return "abc", nil
		}, []string{"Bearer abc"}},
	} {
		b := w.client(w.url, c.token).Bucket(w.bucket)
		look := func(call string, want int) []*http.Request {
			t.Helper()
			asked := w.since()
			if len(asked) != want {
				t.Errorf("%s with %s takes %d requests, want %d", call, what, len(asked), want)
			}
			for _, r := range asked {
				if got := r.Header.Values("Authorization"); !slices.Equal(got, c.auth) {
					t.Errorf("%s with %s has the Authorization %q, want %q", call, what, got, c.auth)
				}
			}
			return asked
		}
		if l, err := b.ListAll(ctx, "f"); err != nil || l == nil {
			t.Errorf("ListAll with %s: %+v, %v", what, l, err)
		}
		look("ListAll", pages)
		for _, token := range []string{"", "more"} {
			if l, err := b.List(ctx, "f", flyerbase.ListOptions{PageToken: token}); err != nil || l == nil {
				t.Errorf("List with %s: %+v, %v", what, l, err)
			}
			for _, r := range look("List", 1) {
				if q := r.URL.Query(); q.Has("pageSize") || q.Get("pageToken") != token {
					t.Errorf("List without a size asks for %q, want no pageSize and the token %q", r.URL.RawQuery, token)
				}
			}
		}
	}
	if got := askedFor.Load(); got != pages+2 {
		t.Errorf("the TokenSource is asked %d times, want once for each of %d requests", got, pages+2)
	}

	b := w.as("ana")
	for _, folder := range []string{"", "f", "f/", "f//", "/", "/f", " f ", "\tf\n", "./f", "f/../g", "f/./g", "f//g", "F/É/e\u0301", "f\\g", "f%2F", "f+g", "~", "."} {
		if _, err := b.ListAll(ctx, folder); err != nil {
			t.Errorf("all of %q: %v", folder, err)
		}
		asked := w.since()
		if _, err := b.List(ctx, folder, flyerbase.ListOptions{PageSize: 1}); err != nil {
			t.Errorf("a page of %q: %v", folder, err)
		}
		if asked = append(asked, w.since()...); len(asked) != pages+1 {
			t.Errorf("all of %q and a page of it are %d requests, want %d", folder, len(asked), pages+1)
		}
		for _, r := range asked {
			if got := r.URL.Query()["folder"]; len(got) > 1 || r.URL.Query().Get("folder") != folder {
				t.Errorf("for %q, it asks for the folder %q", folder, got)
			}
		}
	}
}

// The SDK's page has an example of both calls, in Go, that fits the SDK.
func TestListFolderDocs(t *testing.T) {
	page, err := os.ReadFile("../../../docs/sdk-go.md")
	if err != nil {
		t.Fatal(err)
	}
	fset := gotoken.NewFileSet()
	packages := importer.ForCompiler(fset, "gc", listFolderExports(t))
	called := map[string]bool{}
	for i, block := range strings.Split(string(page), "```") {
		code, ok := strings.CutPrefix(block, "go\n")
		if !ok || i%2 == 0 || !strings.Contains(code, ".List(") && !strings.Contains(code, ".ListAll(") {
			continue
		}
		if !strings.Contains("\n"+code, "\npackage ") {
			head := "package p\nimport (\n"
			for _, p := range listFolderImports {
				head += strconv.Quote(p) + "\n"
			}
			code = head + ")\nfunc _(ctx context.Context, db *flyerbase.Client, uid string) error {\n{\n" + code + "\n}\nreturn nil\n}"
		}
		f, err := parser.ParseFile(fset, fmt.Sprintf("example%d.go", i), code, 0)
		if err != nil {
			t.Fatalf("an example isn't Go: %v\n%s", err, block)
		}
		info := &types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}}
		conf := types.Config{Importer: packages, Error: func(err error) {
			// An example may leave a variable unused, use one that the text explains, and return what fits its function.
			var e types.Error
			if errors.As(err, &e) && (e.Soft || listFolderLoose.MatchString(e.Msg)) {
				return
			}
			t.Errorf("an example doesn't fit the SDK: %v\n%s", err, block)
		}}
		_, _ = conf.Check("p", fset, []*ast.File{f}, info)
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && info.Selections[sel] != nil {
					called[info.Selections[sel].Obj().(interface{ FullName() string }).FullName()] = true
				}
			}
			return true
		})
	}
	const bucket = "(github.com/ns-consult/flyerbase/sdk/go/flyerbase.BucketRef)."
	if !called[bucket+"List"] || !called[bucket+"ListAll"] {
		t.Errorf("the Go examples in docs/sdk-go.md call %v, want List and ListAll of a bucket", slices.Sorted(maps.Keys(called)))
	}
}

var (
	// listFolderImports are the packages that an example can use without naming them.
	listFolderImports = []string{
		"context", "errors", "fmt", "io", "log", "net/http", "os", "slices", "strings", "time", "github.com/ns-consult/flyerbase/sdk/go/flyerbase",
	}
	listFolderLoose = regexp.MustCompile(`^(undefined: \w+$|too many return values|not enough return values)`)
)

// listFolderExports finds what Go keeps of the packages that an example can use.
func listFolderExports(t *testing.T) importer.Lookup {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}"}, listFolderImports...)...)
	var says strings.Builder
	cmd.Stderr = &says
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, says.String())
	}
	files := map[string]string{}
	for line := range strings.Lines(string(out)) {
		path, file, _ := strings.Cut(strings.TrimSpace(line), "=")
		files[path] = file
	}
	return func(path string) (io.ReadCloser, error) {
		if files[path] == "" {
			return nil, fmt.Errorf("the example uses %q, which this test doesn't look for", path)
		}
		return os.Open(files[path])
	}
}

// TestListFolderDemo shows what a program sees.
func TestListFolderDemo(t *testing.T) {
	w := newListFolderWorld(t)
	w.bucket = "uploads"
	w.put("users/ana/cv.pdf", "users/ana/flyers/jazz.png", "users/ana/flyers/2027/blues.png", "users/ana/photo.png", "users/ben/secret.txt")
	w.store.files["uploads/users/ana/cv.pdf"] = listFolderFile{"", 90112, "application/pdf"}
	w.store.files["uploads/users/ana/photo.png"] = listFolderFile{"", 20480, "image/png"}
	show := func(l *flyerbase.Listing, err error) (lines []string) {
		if err != nil {
			t.Fatal(err)
		}
		seen := listFolderOn(l)
		for _, f := range seen.files {
			lines = append(lines, fmt.Sprintf("  %s, %d bytes, %s", f.Name, f.Size, f.ContentType))
		}
		for _, f := range seen.folders {
			lines = append(lines, "  "+f+", a folder")
		}
		if l.NextPageToken != "" {
			lines = append(lines, "  and there is more")
		}
		fmt.Println(strings.Join(lines, "\n"))
		return lines
	}
	ana := w.as("ana")
	fmt.Println(`Ana's program: db.Bucket("uploads").ListAll(ctx, "users/ana")`)
	all := show(ana.ListAll(t.Context(), "users/ana"))
	if want := []string{"  users/ana/cv.pdf, 90112 bytes, application/pdf", "  users/ana/photo.png, 20480 bytes, image/png", "  users/ana/flyers, a folder"}; !slices.Equal(all, want) {
		t.Errorf("want\n%s", strings.Join(want, "\n"))
	}
	fmt.Println(`One at a time: db.Bucket("uploads").List(ctx, "users/ana", flyerbase.ListOptions{PageSize: 1})`)
	if got := show(ana.List(t.Context(), "users/ana", flyerbase.ListOptions{PageSize: 1})); len(got) != 2 {
		t.Error("want one file, and that there is more")
	}
	fmt.Println(`All that she may read of the folder above: db.Bucket("uploads").ListAll(ctx, "users")`)
	if got := show(ana.ListAll(t.Context(), "users")); !slices.Equal(got, []string{"  users/ana, a folder"}) {
		t.Error("want her own folder and not Ben's")
	}
}
