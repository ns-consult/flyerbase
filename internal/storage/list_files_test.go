package storage

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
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

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// listFilesStore is the store as the Storage API meets it: like S3 it lists at most 1000 keys at once. A
// test can have it fail, and lose files between one call and the next. A listing only reads it.
type listFilesStore struct {
	*memBlobs
	sorted []string         // all keys, or nil if there are others by now
	sizes  map[string]int64 // what a file's size is instead of its own, by its key
	listed func(keys []string)
	// calls is asked before each call: "list" with the key to go on after, and "stat" with the file's key.
	calls func(call, key string) error
}

// add puts a file into the store, and drop takes one out of it.
func (s *listFilesStore) add(key, body, contentType string) {
	_ = s.memBlobs.Put(context.Background(), key, strings.NewReader(body), int64(len(body)), contentType)
	s.changed()
}

func (s *listFilesStore) drop(key string) {
	_ = s.memBlobs.Delete(context.Background(), key)
	s.changed()
}

func (s *listFilesStore) changed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sorted = nil
}

var errListFilesReads = errors.New("a listing changes nothing in the store")

func (s *listFilesStore) Put(context.Context, string, io.Reader, int64, string) error {
	return errListFilesReads
}

func (s *listFilesStore) PutGeneration(context.Context, string, io.Reader, int64, string, string) error {
	return errListFilesReads
}

func (s *listFilesStore) Mark(context.Context, string, string, string) error {
	return errListFilesReads
}

func (s *listFilesStore) Delete(context.Context, string) error { return errListFilesReads }

func (s *listFilesStore) ListPage(_ context.Context, prefix, after string, limit int) ([]string, error) {
	if s.calls != nil {
		if err := s.calls("list", after); err != nil {
			return nil, err
		}
	}
	keys := s.page(prefix, after, min(max(limit, 1), 1000))
	if s.listed != nil {
		s.listed(keys)
	}
	return keys, nil
}

func (s *listFilesStore) page(prefix, after string, limit int) (keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sorted == nil {
		s.sorted = slices.Sorted(maps.Keys(s.objs))
	}
	from, _ := slices.BinarySearch(s.sorted, max(prefix, after))
	for _, k := range s.sorted[from:] {
		if len(keys) == limit || !strings.HasPrefix(k, prefix) {
			break
		}
		if k > after {
			keys = append(keys, k)
		}
	}
	return keys
}

func (s *listFilesStore) Stat(ctx context.Context, key string) (Info, error) {
	if s.calls != nil {
		if err := s.calls("stat", key); err != nil {
			return Info{}, err
		}
	}
	info, err := s.memBlobs.Stat(ctx, key)
	if size, ok := s.sizes[key]; ok && err == nil {
		info.Size = size
	}
	return info, err
}

func (s *listFilesStore) Head(ctx context.Context, key string) (int64, string, error) {
	info, err := s.Stat(ctx, key)
	return info.Size, info.ContentType, err
}

// listFilesWorld is the Storage API over such a store, with a bucket in it.
type listFilesWorld struct {
	fixture
	t      *testing.T
	store  *listFilesStore
	bucket string
	at     string // where the instance is that gets asked
}

func newListFilesWorld(t *testing.T) *listFilesWorld {
	t.Helper()
	w := &listFilesWorld{fixture: setup(t), t: t, bucket: listFilesWord()}
	w.store = &listFilesStore{memBlobs: w.blobs, sizes: map[string]int64{}}
	w.api.Blobs, w.at = w.store, w.srv.URL
	return w
}

// of is the same world with another bucket in it.
func (w *listFilesWorld) of(bucket string) *listFilesWorld {
	other := *w
	other.bucket = bucket
	return &other
}

// listFilesFile is a file as a page shows it.
type listFilesFile struct {
	Name        string
	Size        int64
	ContentType string
}

// put puts files into the bucket, each with its own name as its bytes, and returns them in order.
func (w *listFilesWorld) put(names ...string) []listFilesFile {
	files := []listFilesFile{}
	for _, n := range names {
		f := listFilesFile{Name: n, Size: int64(len(n)), ContentType: "image/png"}
		switch {
		case strings.HasSuffix(n, ".txt"):
			f.ContentType = "text/plain; charset=utf-8"
		case strings.HasSuffix(n, ".raw"): // copied into the store by somebody who didn't say
			f.ContentType = ""
		}
		w.store.add(key(w.bucket, n), n, f.ContentType)
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b listFilesFile) int { return strings.Compare(a.Name, b.Name) })
	return files
}

// remove deletes files from the bucket.
func (w *listFilesWorld) remove(names ...string) {
	for _, n := range names {
		w.store.drop(key(w.bucket, n))
	}
}

// listFilesPage is an answer. Its lists are sorted, as nobody promises an order.
type listFilesPage struct {
	status  int
	header  http.Header // without the time
	files   []listFilesFile
	folders []string
	token   string
	whole   string // all of it, sorted
}

// names are what the page has on it, each folder with a slash at its end.
func (p listFilesPage) names() []string {
	out := slices.Clone(p.folders)
	for i := range out {
		out[i] += "/"
	}
	for _, f := range p.files {
		out = append(out, f.Name)
	}
	return out
}

// get asks for one page as who.
func (w *listFilesWorld) get(who caller.Claims, q url.Values) listFilesPage {
	w.t.Helper()
	h := http.Header{}
	if who.Sub != "" {
		b, _ := json.Marshal(who)
		h.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	return w.ask(h, q)
}

// ask asks for one page with these headers. An answer has to have what it should, and nothing else.
func (w *listFilesWorld) ask(h http.Header, q url.Values) listFilesPage {
	w.t.Helper()
	resp, body := w.fetch(h, "/v1/buckets/"+url.PathEscape(w.bucket)+"/objects?"+q.Encode())
	p := listFilesPage{status: resp.StatusCode, header: resp.Header, whole: string(body)}
	p.header.Del("Date")
	if p.status != http.StatusOK {
		return p
	}
	if is := p.header.Get("Content-Type"); !strings.HasPrefix(is, "application/json") {
		w.t.Errorf("%v: the answer is %q, want application/json", q, is)
	}
	var (
		all   any
		l     map[string]json.RawMessage
		files []map[string]json.RawMessage
	)
	if err := errors.Join(json.Unmarshal(body, &all), json.Unmarshal(body, &l), json.Unmarshal(l["files"], &files), json.Unmarshal(l["folders"], &p.folders)); err != nil {
		w.t.Fatalf("%v: %v in %s", q, err, body)
	}
	if files == nil || p.folders == nil {
		w.t.Errorf("%v: a list is null in %s", q, body)
	}
	if t, there := l["nextPageToken"]; there && (json.Unmarshal(t, &p.token) != nil || p.token == "") {
		w.t.Errorf("%v: want a nextPageToken, or none at all, in %s", q, body)
	}
	if extra := listFilesOthers(l, "files", "folders", "nextPageToken"); len(extra) > 0 {
		w.t.Errorf("%v: nobody asked for %q in %s", q, extra, body)
	}
	p.files = []listFilesFile{}
	for _, of := range files {
		var f listFilesFile
		if err := errors.Join(json.Unmarshal(of["name"], &f.Name), json.Unmarshal(of["size"], &f.Size), json.Unmarshal(of["contentType"], &f.ContentType)); err != nil {
			w.t.Errorf("%v: want a name, a size and a contentType for each file: %v in %s", q, err, body)
		}
		if extra := listFilesOthers(of, "name", "size", "contentType"); len(extra) > 0 {
			w.t.Errorf("%v: nobody asked for %q of a file in %s", q, extra, body)
		}
		p.files = append(p.files, f)
	}
	slices.SortFunc(p.files, func(a, b listFilesFile) int { return strings.Compare(a.Name, b.Name) })
	slices.Sort(p.folders)
	p.whole = listFilesSorted(all)
	return p
}

// fetch gets what is at a path, with these headers.
func (w *listFilesWorld) fetch(h http.Header, path string) (*http.Response, []byte) {
	w.t.Helper()
	req, err := http.NewRequest(http.MethodGet, w.at+path, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	if h != nil {
		req.Header = h
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return resp, body
}

// listFilesOthers are the names in an object but for these.
func listFilesOthers(of map[string]json.RawMessage, known ...string) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(of)), func(k string) bool { return slices.Contains(known, k) })
}

// listFilesSorted is JSON with its lists sorted.
func listFilesSorted(v any) string {
	switch v := v.(type) {
	case []any:
		var out []string
		for _, x := range v {
			out = append(out, listFilesSorted(x))
		}
		slices.Sort(out)
		return "[" + strings.Join(out, ",") + "]"
	case map[string]any:
		var out []string
		for _, k := range slices.Sorted(maps.Keys(v)) {
			out = append(out, strconv.Quote(k)+":"+listFilesSorted(v[k]))
		}
		return "{" + strings.Join(out, ",") + "}"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// pages goes through all pages of a folder, and looks at how full they are. If size is 0, each page asks for
// another one. between is called after each page but the last, if there is one.
func (w *listFilesWorld) pages(who caller.Claims, folder string, size int, between func(listFilesPage)) []listFilesPage {
	w.t.Helper()
	q := url.Values{"folder": {folder}}
	var all []listFilesPage
	for {
		size := size
		if size == 0 {
			size = 1 + rand.IntN(5)
		}
		q.Set("pageSize", strconv.Itoa(size))
		p := w.get(who, q)
		if p.status != http.StatusOK {
			w.t.Fatalf("page %d of %q, %d each: %d %s", len(all)+1, folder, size, p.status, p.whole)
		}
		n := len(p.files) + len(p.folders)
		if n > size || n < size && p.token != "" || n == 0 && len(all) > 0 {
			w.t.Fatalf("page %d of %q, %d each, has %d: %.2000s", len(all)+1, folder, size, n, p.whole)
		}
		if all = append(all, p); p.token == "" {
			return all
		}
		if len(all) > 60 {
			w.t.Fatalf("%q, %d each: the pages don't end", folder, size)
		}
		if between != nil {
			between(p)
		}
		q.Set("pageToken", p.token)
	}
}

// listFilesNames are what these pages have on them, in order.
func listFilesNames(pages []listFilesPage) []string {
	var out []string
	for _, p := range pages {
		out = append(out, p.names()...)
	}
	slices.Sort(out)
	return out
}

// listFilesDecides stands in for the rules engine where a test needs rules of its own.
type listFilesDecides func(r rules.Request) (bool, error)

func (d listFilesDecides) Evaluate(_ context.Context, r rules.Request) (rules.Decision, error) {
	ok, err := d(r)
	return rules.Decision{Allow: ok, Revision: "test"}, err
}

// listFilesMay lets anybody read what may says, and do nothing else.
func listFilesMay(may func(path string) bool) listFilesDecides {
	return func(r rules.Request) (bool, error) {
		path, _ := r.Resource.Properties["path"].(string)
		return r.Action == "readObject" && r.Resource.Type == "StorageObject" && r.Resource.ID == path && may(path), nil
	}
}

func listFilesAll(string) bool { return true }

var listFilesWords atomic.Int64

// listFilesWord is another word each time.
func listFilesWord() string {
	b := make([]byte, 2+rand.IntN(8))
	for i := range b {
		b[i] = byte('a' + rand.IntN(26))
	}
	return string(b) + strconv.FormatInt(listFilesWords.Add(1), 10)
}

func listFilesUser(uid string) caller.Claims { return caller.Claims{Sub: uid} }

// TestListFilesFolder: a folder has the files directly in it, with their size and content type, and the names
// of the folders in it, however deep the files below them are.
func TestListFilesFolder(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	top, sub, deep, odd := listFilesWord(), listFilesWord(), listFilesWord(), listFilesWord()+" 100% off & more+ß"
	in := top + "/" + sub
	files := w.put(in+"/b.txt", in+"/"+listFilesWord()+".png", in+"/film.mp4", in+"/empty.png", in+"/scan.raw")
	for i := range files {
		switch files[i].Name {
		case in + "/film.mp4":
			files[i].Size = 3<<30 + rand.Int64N(9<<30)
		case in + "/empty.png":
			files[i].Size = 0
		}
		w.store.sizes[key(w.bucket, files[i].Name)] = files[i].Size
	}
	way := in + "/" + deep + "/live" + strings.Repeat("/on", 30)
	w.put(way+"/set.txt", in+"/"+odd+"/50+.png")
	w.put(top+"/"+sub+"2/c.png", top+"/"+sub+"-old/d.png")
	same, note := w.put(in), w.put("note.txt")
	folders := []string{in + "/" + deep, in + "/" + odd}
	slices.Sort(folders)
	beside := []string{in, in + "-old", in + "2"}
	slices.Sort(beside)
	// What was copied into the store can have keys that can't be a file's name here, so that nobody can
	// download it. Many tools make one for a folder, with a slash at its end.
	w.put(in+"/", in+"//x.png", in+"/./x.png", in+"/../x.png", in+"/\x01.png", in+"/\x7f.png", in+"/\xff.png", in+"/"+deep+"/", in+"/"+listFilesWord()+"/", in+"/"+listFilesWord()+"//x.png",
		in+"/"+listFilesWord()+"/\x01.png", in+"/"+listFilesWord()+"/\xff.png", in+"/"+listFilesWord()+"/a/../x.png", in+"/"+listFilesWord()+"/a/./x.png",
		in+"/"+strings.Repeat("l", 1100)+".png", in+"/"+listFilesWord()+"/"+strings.Repeat("l/", 600)+"x.png")
	// Another bucket's files show there, and not here.
	other := w.of(w.bucket + "2")
	theirs := other.put(in + "/z.png")
	for _, c := range []struct {
		name    string
		w       *listFilesWorld
		q       url.Values
		files   []listFilesFile
		folders []string
	}{
		{"a folder", w, url.Values{"folder": {in}}, files, folders},
		{"one with a slash at its end", w, url.Values{"folder": {in + "/"}}, files, folders},
		{"special characters", w, url.Values{"folder": {in + "/" + odd}}, w.put(in + "/" + odd + "/50+.png"), []string{}},
		{"only a folder in it", w, url.Values{"folder": {in + "/" + deep}}, []listFilesFile{}, []string{in + "/" + deep + "/live"}},
		{"a folder deep down", w, url.Values{"folder": {way}}, w.put(way + "/set.txt"), []string{}},
		{"a file with a folder's name", w, url.Values{"folder": {top}}, same, beside},
		{"the bucket itself", w, nil, note, []string{top}},
		{"the bucket itself, by an empty name", w, url.Values{"folder": {""}}, note, []string{top}},
		{"nothing there", w, url.Values{"folder": {top + "/" + listFilesWord()}}, []listFilesFile{}, []string{}},
		{"a file", w, url.Values{"folder": {"note.txt"}}, []listFilesFile{}, []string{}},
		{"the first letters of a folder", w, url.Values{"folder": {in[:len(in)-1]}}, []listFilesFile{}, []string{}},
		{"another bucket", other, url.Values{"folder": {in}}, theirs, []string{}},
		{"a bucket with nothing in it", w.of(strings.Repeat("b", 63)), nil, []listFilesFile{}, []string{}},
	} {
		p := c.w.get(listFilesUser("ana"), c.q)
		if p.status != http.StatusOK || !reflect.DeepEqual(p.files, c.files) || !slices.Equal(p.folders, c.folders) || p.token != "" {
			t.Errorf("%s: %d %s\nwant files %+v, folders %q", c.name, p.status, p.whole, c.files, c.folders)
		}
	}
}

// listFilesTricky are files in a folder and below it whose names sort before and after the slash of another
// folder, one of them with a folder's name. It returns their names, and what is directly in the folder.
func listFilesTricky(in string) (names, files, folders []string) {
	b, c, z := in+"/"+listFilesWord(), in+"/"+listFilesWord(), in+"/"+listFilesWord()
	files = []string{in + "/" + listFilesWord() + ".png", b, b + "-side.png", b + ".png", b + "0", b + "0.png", in + "/é" + listFilesWord() + ".png", z + ".png", in + "/" + listFilesWord() + ".txt"}
	folders = []string{b, c, z}
	// No character comes after U+10FFFF, but another file of that folder can.
	names = append(slices.Clone(files), b+"/1.png", b+"/\U0010FFFF.png", c+"/deep/er/1.png", c+"/deep/er/2.png", c+"/deep/er/3.png", z+"/1.png", z+"/2.png")
	slices.Sort(files)
	slices.Sort(folders)
	return names, files, folders
}

// listFilesEntries is what a folder has in it, as listFilesPage.names says it.
func listFilesEntries(files, folders []string) []string {
	out := slices.Clone(files)
	for _, f := range folders {
		out = append(out, f+"/")
	}
	slices.Sort(out)
	return out
}

// TestListFilesPages: going through all pages gives each file and each folder once, whatever the size of a
// page, and every page but the last is full.
func TestListFilesPages(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	in := listFilesWord()
	names, files, folders := listFilesTricky(in)
	w.put(names...)
	want := listFilesEntries(files, folders)
	for size := range len(want) + 2 { // 0 is another one for each page
		for _, folder := range []string{in, in + "/"} {
			if got := listFilesNames(w.pages(listFilesUser("ana"), folder, size, nil)); !slices.Equal(got, want) {
				t.Errorf("%q, %d each: %q\nwant %q", folder, size, got, want)
			}
		}
	}
	// The bucket itself has pages too.
	w.put("a.png", "b.png", "b/1.png")
	want = []string{"a.png", "b.png", "b/", in + "/"}
	slices.Sort(want)
	for size := range len(want) + 2 {
		if got := listFilesNames(w.pages(listFilesUser("ana"), "", size, nil)); !slices.Equal(got, want) {
			t.Errorf("the bucket, %d each: %q\nwant %q", size, got, want)
		}
	}

	// Without a size a page has 100 of them, and the most one can ask for is 1000.
	many, n := listFilesWord(), 12_000+rand.IntN(900)
	for i := range n {
		w.put(fmt.Sprintf("%s/%05d.png", many, i))
	}
	if p := w.get(listFilesUser("ana"), url.Values{"folder": {many}}); len(p.files) != 100 || p.token == "" {
		t.Errorf("without a size: %d files and the token %q, want 100 and one", len(p.files), p.token)
	}
	got := listFilesNames(w.pages(listFilesUser("ana"), many, 1000, nil))
	if others := len(slices.Compact(slices.Clone(got))); others != n || len(got) != n {
		t.Errorf("1000 each: %d files, %d of them different, want %d", len(got), others, n)
	}
}

// TestListFilesLaterPages: a later page is like the first one. It has each file's size and type, asks who it is
// that asks, and goes on after the page before, whatever has come between the two.
func TestListFilesLaterPages(t *testing.T) {
	w := newListFilesWorld(t) // with the rules by which users/{uid}/** is for its owner alone
	ana, disabled := listFilesWord(), "disabled"+listFilesWord()
	in := "users/" + ana
	files := w.put(in+"/a.png", in+"/b.txt", in+"/c.raw", in+"/d.png", in+"/e.txt")
	for size := 1; size <= len(files); size++ {
		// With and without a slash at its end it is the same folder.
		folder, other, got := in, in+"/", []listFilesFile{}
		q := url.Values{"pageSize": {strconv.Itoa(size)}}
		for {
			q.Set("folder", folder)
			p := w.get(listFilesUser(ana), q)
			if got = append(got, p.files...); p.token == "" || len(got) > len(files) {
				break
			}
			q.Set("pageToken", p.token)
			folder, other = other, folder
		}
		slices.SortFunc(got, func(a, b listFilesFile) int { return strings.Compare(a.Name, b.Name) })
		if !reflect.DeepEqual(got, files) {
			t.Errorf("%s each: %+v\nwant %+v", q.Get("pageSize"), got, files)
		}
	}

	// The token of a page is good for whoever may ask for the page.
	theirs := w.put("users/"+disabled+"/a.png", "users/"+disabled+"/b.png")
	first := func(uid string) string {
		p := w.get(listFilesUser(uid), url.Values{"folder": {"users/" + uid}, "pageSize": {"1"}})
		if p.token == "" {
			t.Fatalf("the first page of %s: %d %s, want a token", uid, p.status, p.whole)
		}
		return p.token
	}
	of := map[string]string{ana: first(ana), disabled: first(disabled)}
	app := caller.Authenticator{Verifier: listFilesTokens{}, AppCheck: listFilesTokens{}, RequireAppCheck: true}
	live := caller.Authenticator{Verifier: listFilesTokens{}, Live: listFilesTokens{}}
	for _, c := range []struct {
		name, uid string
		auth      caller.Authenticator
		h         http.Header
		want      int
	}{
		{"her token", ana, live, http.Header{"Authorization": {"Bearer token-of-" + ana}}, http.StatusOK},
		{"a token that nobody gave her", ana, live, http.Header{"Authorization": {"Bearer forged"}}, http.StatusUnauthorized},
		{"her token without the app's", ana, app, http.Header{"Authorization": {"Bearer token-of-" + ana}}, http.StatusUnauthorized},
		{"the token of a user who is disabled", disabled, live, http.Header{"Authorization": {"Bearer token-of-" + disabled}}, http.StatusUnauthorized},
		{"no token", ana, live, http.Header{}, http.StatusOK},
		{"another's token", ana, live, http.Header{"Authorization": {"Bearer token-of-" + listFilesWord()}}, http.StatusOK},
	} {
		w.api.Auth = c.auth
		p := w.ask(c.h, url.Values{"folder": {"users/" + c.uid}, "pageSize": {"1"}, "pageToken": {of[c.uid]}})
		if sees := len(p.files) > 0; p.status != c.want || sees != (c.name == "her token") {
			t.Errorf("the second page with %s: %d %s, want %d", c.name, p.status, p.whole, c.want)
		}
		for _, f := range slices.Concat(files, theirs) {
			if c.name != "her token" && strings.Contains(p.whole, f.Name) {
				t.Errorf("the second page with %s names %s: %s", c.name, f.Name, p.whole)
			}
		}
	}
}

// TestListFilesLargeFolders: a folder that shows isn't read to its end. A page that needed that would take
// minutes for a bucket like many are.
func TestListFilesLargeFolders(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	in := listFilesWord()
	want := []string{in + "/zz.png"}
	for i := range 3 {
		f := fmt.Sprintf("%s/%d", in, i)
		want = append(want, f+"0") // comes next after all that is in the folder
		w.put(f + "/")             // many tools make one of these first
		for j := range 50_000 {
			w.store.add(key(w.bucket, fmt.Sprintf("%s/%05d.png", f, j)), "x", "image/png")
		}
	}
	w.api.Rules = listFilesMay(func(path string) bool { return !strings.HasSuffix(path, "/00000.png") })
	w.put(want...)
	want = append(want, in+"/0/", in+"/1/", in+"/2/")
	slices.Sort(want)
	var lists atomic.Int64
	w.store.calls = func(call, _ string) error {
		if call == "list" {
			lists.Add(1)
		}
		return nil
	}
	for _, size := range []int{100, 1} {
		lists.Store(0)
		if got := listFilesNames(w.pages(listFilesUser("ana"), in, size, nil)); !slices.Equal(got, want) {
			t.Errorf("%d each: %q, want %q", size, got, want)
		}
		if n := lists.Load(); n > 50 {
			t.Errorf("%d each: the store was asked for %d lists of its keys, to find three folders and four files", size, n)
		}
	}
}

// TestListFilesChangesBetweenPages: what comes and goes between two pages changes nothing for the others: each
// of those comes once.
func TestListFilesChangesBetweenPages(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	for _, size := range []int{1, 2, 3, 5} {
		in := listFilesWord()
		names, files, folders := listFilesTricky(in)
		w.put(names...)
		first := true
		got := listFilesNames(w.pages(listFilesUser("ana"), in, size, func(p listFilesPage) {
			// All that was on this page goes, and as many others come, most of them before what is still to come.
			for _, f := range p.folders {
				w.remove(slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !strings.HasPrefix(n, f+"/") })...)
			}
			for _, f := range p.files {
				w.remove(f.Name)
			}
			for range size {
				w.put(in+"/!"+listFilesWord(), in+"/!"+listFilesWord()+"/1.png")
			}
			if first {
				w.put(in+"/~"+listFilesWord(), in+"/~"+listFilesWord()+"/1.png")
			}
			first = false
		}))
		got = slices.DeleteFunc(got, func(n string) bool { return strings.HasPrefix(n, in+"/!") || strings.HasPrefix(n, in+"/~") })
		if want := listFilesEntries(files, folders); !slices.Equal(got, want) {
			t.Errorf("%d each: %q\nwant %q", size, got, want)
		}
	}
}

// TestListFilesEachPageAnew: each page goes by what is there, and by what the rules allow, when it is asked for.
func TestListFilesEachPageAnew(t *testing.T) {
	w := newListFilesWorld(t)
	secret := map[string]bool{}
	w.api.Rules = listFilesMay(func(path string) bool { return !secret[path] })
	for size := 1; size <= 3; size++ {
		in := listFilesWord()
		var files, folders []string
		for range 6 {
			files, folders = append(files, in+"/"+listFilesWord()+".png"), append(folders, in+"/"+listFilesWord())
			w.put(files[len(files)-1], folders[len(folders)-1]+"/1.png")
		}
		w.pages(listFilesUser("ana"), in, size, nil) // nobody has to remember how it was then
		var want []string
		all := w.pages(listFilesUser("ana"), in, size, func(p listFilesPage) {
			if want != nil {
				return
			}
			// Of what is still to come after the first page, a file and a folder go, and one of each is
			// kept from the caller from now on.
			came := p.names()
			files = slices.DeleteFunc(files, func(n string) bool { return slices.Contains(came, n) })
			folders = slices.DeleteFunc(folders, func(n string) bool { return slices.Contains(came, n+"/") })
			w.remove(files[0], folders[0]+"/1.png")
			secret[files[1]], secret[folders[1]+"/1.png"] = true, true
			want = listFilesEntries(files[2:], folders[2:])
		})
		if got := listFilesNames(all[1:]); !slices.Equal(got, want) {
			t.Errorf("%d each, after the first page: %q\nwant %q", size, got, want)
		}
	}

	// What comes between two of them is there, too, whichever of them is the first.
	in := listFilesWord()
	w.put(in+"/a.png", in+"/c.png")
	all := w.pages(listFilesUser("ana"), in, 1, func(p listFilesPage) {
		if len(p.files) == 1 && p.files[0].Name != in+"/b.png" {
			w.put(in + "/b.png")
		}
	})
	if got, want := listFilesNames(all), []string{in + "/a.png", in + "/b.png", in + "/c.png"}; !slices.Equal(got, want) {
		t.Errorf("with one more between two pages: %q, want %q", got, want)
	}

	// And what nobody could see yet shows once they may: a file, and one in a folder that had none.
	in = listFilesWord()
	early, late := in+"/a.png", in+"/sub/a.png"
	w.put(early, late)
	secret[early], secret[late] = true, true
	see := func() []string { return listFilesNames(w.pages(listFilesUser("ana"), in, 1, nil)) }
	if got := see(); len(got) > 0 {
		t.Errorf("what is kept from the caller: %q", got)
	}
	w.put(in + "/sub/b.png")
	if got, want := see(), []string{in + "/sub/"}; !slices.Equal(got, want) {
		t.Errorf("with another file in the folder: %q, want %q", got, want)
	}
	w.remove(in + "/sub/b.png")
	if got := see(); len(got) > 0 {
		t.Errorf("and without it again: %q", got)
	}
	secret[early], secret[late] = false, false
	if got, want := see(), []string{early, in + "/sub/"}; !slices.Equal(got, want) {
		t.Errorf("once the rules allow it: %q, want %q", got, want)
	}
}

// listFilesInstance has the tests' own program be another instance of the Storage API, whose store has the
// same files. It names the bucket and them, one on each line.
const listFilesInstance = "LIST_FILES_INSTANCE"

func init() {
	bucket, names, ok := strings.Cut(os.Getenv(listFilesInstance), "\n")
	if !ok {
		return
	}
	store := &listFilesStore{memBlobs: &memBlobs{}}
	for n := range strings.SplitSeq(names, "\n") {
		store.add(key(bucket, n), n, "image/png")
	}
	api := &API{Blobs: store, Rules: listFilesMay(listFilesAll), Project: "demo", Env: "dev", Auth: caller.Authenticator{TrustPayloadHeader: true}}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Printf("http://%s\n", l.Addr())
	go func() { // until the test is over
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	fmt.Println((&http.Server{Handler: api.Handler(), ReadHeaderTimeout: time.Minute}).Serve(l))
	os.Exit(1)
}

// TestListFilesOtherInstance: the Storage API runs as several instances at once, and each request can get to
// another one of them.
func TestListFilesOtherInstance(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	in := listFilesWord()
	names, files, folders := listFilesTricky(in)
	w.put(names...)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), listFilesInstance+"="+w.bucket+"\n"+strings.Join(names, "\n"))
	cmd.Stderr = os.Stderr
	stdin, err1 := cmd.StdinPipe()
	stdout, err2 := cmd.StdoutPipe()
	if err := errors.Join(err1, err2, cmd.Start()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	there := strings.TrimSpace(line)
	if err != nil || !strings.HasPrefix(there, "http://") {
		t.Fatalf("the other instance says %q (%v)", line, err)
	}
	want, here := listFilesEntries(files, folders), w.at
	for _, size := range []int{1, 2, 3, 5} {
		w.at = here
		got := listFilesNames(w.pages(listFilesUser("ana"), in, size, func(listFilesPage) {
			if w.at == here {
				w.at = there
			} else {
				w.at = here
			}
		}))
		if !slices.Equal(got, want) {
			t.Errorf("%d each: %q\nwant %q", size, got, want)
		}
	}
}

// TestListFilesAsUser: with the rules of internal/rules/testdata/ruleset, by which users/{uid}/** is for its
// owner alone, you see your own files, and not that there are others.
func TestListFilesAsUser(t *testing.T) {
	w := newListFilesWorld(t)
	ana, ben, cy, dee := listFilesWord(), listFilesWord(), listFilesWord(), listFilesWord()
	anas := w.put("users/" + ana + "/a.png")
	bens := w.put("users/"+ben+"/b.png", "users/"+ben+"/c.txt")
	w.put("users/"+ana+"/flyers/jazz.png", "users/"+ben+"/flyers/rock.png", "users/readme.txt", "internal/plan.txt")
	none := []listFilesFile{}
	for _, c := range []struct {
		who, folder string
		files       []listFilesFile
		folders     []string
	}{
		{ana, "users/" + ana, anas, []string{"users/" + ana + "/flyers"}},
		{ana, "users/" + ben, none, []string{}},
		{ana, "users/" + ben + "/flyers", none, []string{}},
		{ana, "users", none, []string{"users/" + ana}},
		{ana, "", none, []string{"users"}},
		{ben, "users", none, []string{"users/" + ben}},
		{ben, "users/" + ben, bens, []string{"users/" + ben + "/flyers"}},
		{cy, "users", none, []string{}},
		{cy, "", none, []string{}},
		{"", "users/" + ana, none, []string{}},
		{"", "", none, []string{}},
	} {
		p := w.get(listFilesUser(c.who), url.Values{"folder": {c.folder}})
		if p.status != http.StatusOK || !reflect.DeepEqual(p.files, c.files) || !slices.Equal(p.folders, c.folders) || p.token != "" {
			t.Errorf("%q in %q: %d %s", c.who, c.folder, p.status, p.whole)
		}
	}
	// A folder that isn't there and one that only others may see look the same.
	theirs := w.get(listFilesUser(ana), url.Values{"folder": {"users/" + ben}})
	nobodys := w.get(listFilesUser(ana), url.Values{"folder": {"users/" + dee}})
	if theirs.status != nobodys.status || strings.ReplaceAll(theirs.whole, ben, dee) != nobodys.whole {
		t.Errorf("another's folder: %d %s, one that isn't there: %d %s", theirs.status, theirs.whole, nobodys.status, nobodys.whole)
	}
}

// listFilesTokens takes a token that names who has it, such as token-of-ana. It knows of one app's token, and
// of users who are disabled since they got theirs.
type listFilesTokens struct{}

func (listFilesTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	uid, ok := strings.CutPrefix(token, "token-of-")
	if !ok {
		return nil, errors.New("not a token of ours")
	}
	return json.Marshal(caller.Claims{Sub: uid})
}

func (listFilesTokens) VerifyApp(_ context.Context, token string) (string, error) {
	if token != "the-app" {
		return "", errors.New("not a token of our app")
	}
	return token, nil
}

func (listFilesTokens) Lookup(uid string) (caller.LiveUser, bool) {
	return caller.LiveUser{Disabled: strings.HasPrefix(uid, "disabled")}, true
}

// TestListFilesWhoAsks: who asks is found out as for a download, and what that refuses, this does too.
func TestListFilesWhoAsks(t *testing.T) {
	w := newListFilesWorld(t) // with the rules by which users/{uid}/** is for its owner alone
	ana, ben, disabled := listFilesWord(), listFilesWord(), "disabled"+listFilesWord()
	trusts := caller.Authenticator{TrustPayloadHeader: true}
	tokens := caller.Authenticator{Verifier: listFilesTokens{}}
	both := caller.Authenticator{Verifier: listFilesTokens{}, TrustPayloadHeader: true}
	live := caller.Authenticator{Verifier: listFilesTokens{}, Live: listFilesTokens{}}
	app := caller.Authenticator{Verifier: listFilesTokens{}, AppCheck: listFilesTokens{}, RequireAppCheck: true}
	says := func(uid string) []string {
		b, _ := json.Marshal(caller.Claims{Sub: uid})
		return []string{base64.RawURLEncoding.EncodeToString(b)}
	}
	headers := func(token, says []string, app ...string) http.Header {
		h := http.Header{}
		for name, v := range map[string][]string{"Authorization": token, caller.PayloadHeader: says, authn.AppCheckHeader: app} {
			if len(v) > 0 {
				h.Set(name, v[0])
			}
		}
		return h
	}
	token := func(uid string) []string { return []string{"Bearer token-of-" + uid} }
	for _, c := range []struct {
		name string
		auth caller.Authenticator
		h    http.Header
		of   string // whose file it is
		want int    // of a download. A folder looks empty where that is forbidden.
	}{
		{"her token", tokens, headers(token(ana), nil), ana, http.StatusOK},
		{"another's token", tokens, headers(token(ben), nil), ana, http.StatusForbidden},
		{"another's token, and says that she is it", both, headers(token(ben), says(ana)), ana, http.StatusForbidden},
		{"her token, and says that another is it", both, headers(token(ana), says(ben)), ana, http.StatusOK},
		{"no token, and says that she is it", tokens, headers(nil, says(ana)), ana, http.StatusForbidden},
		{"no token, and says that she is it, to one that could be told", both, headers(nil, says(ana)), ana, http.StatusForbidden},
		{"a token that nobody gave her", tokens, headers([]string{"Bearer forged"}, nil), ana, http.StatusUnauthorized},
		{"a token that nobody gave her, and says that she is it", both, headers([]string{"Bearer forged"}, says(ana)), ana, http.StatusUnauthorized},
		{"what the edge says", trusts, headers(nil, says(ana)), ana, http.StatusOK},
		{"what nobody can read", trusts, headers(nil, []string{"!"}), ana, http.StatusBadRequest},
		{"the token of a user who is disabled", live, headers(token(disabled), nil), disabled, http.StatusUnauthorized},
		{"her token without the app's", app, headers(token(ana), nil), ana, http.StatusUnauthorized},
		{"her token and another app's", app, headers(token(ana), nil, "another-app"), ana, http.StatusUnauthorized},
		{"her token and the app's", app, headers(token(ana), nil, "the-app"), ana, http.StatusOK},
	} {
		w.api.Auth = c.auth
		in := "users/" + c.of
		files := w.put(in + "/a.png")
		if resp, body := w.fetch(c.h, "/v1/buckets/"+w.bucket+"/objects/"+in+"/a.png?alt=url"); resp.StatusCode != c.want {
			t.Fatalf("%s: a download gives %d %s, want %d", c.name, resp.StatusCode, body, c.want)
		}
		p, want := w.ask(c.h, url.Values{"folder": {in}}), c.want
		switch c.want {
		case http.StatusForbidden:
			files, want = []listFilesFile{}, http.StatusOK
		case http.StatusOK:
		default:
			files = nil
		}
		if p.status != want || !reflect.DeepEqual(p.files, files) || len(p.folders) > 0 {
			t.Errorf("%s: %d %s, want %d and the files %+v, since a download gives %d", c.name, p.status, p.whole, want, files, c.want)
		}
	}
}

// TestListFilesHides: files that the caller may not read change nothing in the answers: the same entries are on
// the same pages, each page has the same token, and nothing else in them differs either.
func TestListFilesHides(t *testing.T) {
	w := newListFilesWorld(t)
	secret := map[string]bool{}
	w.api.Rules = listFilesMay(func(path string) bool { return !secret[path] })
	in := listFilesWord()
	names, files, folders := listFilesTricky(in)
	w.put(names...)
	var want [16][]listFilesPage
	for size := 1; size < len(want); size++ {
		want[size] = w.pages(listFilesUser("ana"), in, size, nil)
	}
	// Some directly before and after each file, some in the folders, some in folders of their own, and some
	// with the name of what the caller may see.
	var words []string
	hide := func(format string, a ...any) {
		word := listFilesWord()
		name := fmt.Sprintf(format, append(a, word)...)
		words = append(words, word)
		secret[name] = true
		w.put(name)
	}
	for _, n := range names {
		hide("%s!%s", n)
		hide("%s~%s", n)
		hide("%s~/%s.png", n)
	}
	for _, f := range files {
		if !slices.Contains(folders, f) {
			hide("%s/%s.png", f)
		}
	}
	for _, f := range folders {
		hide("%s/!%s.png", f)
		hide("%s/%s/1.png", f)
		if !slices.Contains(files, f) {
			secret[f] = true
			w.put(f)
		}
	}
	for range 5 {
		hide("%s/%s.png", in)
		hide("%s/%s/deep/1.png", in)
	}
	hide("%s/!%s.png", in)
	hide("%s/ÿ%s.png", in)
	for size := 1; size < len(want); size++ {
		got := w.pages(listFilesUser("ana"), in, size, nil)
		for i, p := range got {
			for _, as := range listFilesDecoded(p.token) {
				for _, word := range words {
					if strings.Contains(as, word) {
						t.Errorf("%d each: page %d's token %q says that there is %q", size, i+1, p.token, word)
					}
				}
			}
			if i < len(want[size]) && !reflect.DeepEqual(p, want[size][i]) {
				t.Errorf("%d each, page %d:\nwith files that are kept from the caller %+v\nwithout                                 %+v", size, i+1, p, want[size][i])
			}
		}
		if len(got) != len(want[size]) {
			t.Errorf("%d each: %d pages with files that are kept from the caller, %d without", size, len(got), len(want[size]))
		}
	}
}

// listFilesDecoded is a page token as text, read in each of the usual ways.
func listFilesDecoded(token string) []string {
	out := []string{token}
	if u, err := url.QueryUnescape(token); err == nil {
		out = append(out, u)
	}
	for _, e := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := e.DecodeString(token); err == nil {
			out = append(out, string(b))
		}
	}
	if b, err := hex.DecodeString(token); err == nil {
		out = append(out, string(b))
	}
	return out
}

// TestListFilesPastManyHidden: however many files there are that the caller may not read, the ones after them
// show, in the folder and in those below it, and where nothing comes after them there is no other page.
func TestListFilesPastManyHidden(t *testing.T) {
	w := newListFilesWorld(t)
	in, sub, last := listFilesWord(), listFilesWord(), "zz"+listFilesWord()+".png"
	w.api.Rules = listFilesMay(func(path string) bool { return strings.HasSuffix(path, last) })
	want := w.put(in + "/" + last)
	w.put(in + "/" + sub + "/" + last)
	for i := range 100_000 + rand.IntN(9_000) {
		w.put(fmt.Sprintf("%s/%06d.png", in, i), fmt.Sprintf("%s/%s/%06d.png", in, sub, i))
	}
	p := w.get(listFilesUser("ana"), url.Values{"folder": {in}})
	if p.status != http.StatusOK || !reflect.DeepEqual(p.files, want) || !slices.Equal(p.folders, []string{in + "/" + sub}) || p.token != "" {
		t.Errorf("%d %s, want %s and %s/", p.status, p.whole, last, sub)
	}

	// On later pages too: more of them than the store lists at once, before, between and after the others.
	among := listFilesWord()
	w.api.Rules = listFilesMay(func(path string) bool { return !strings.Contains(path, "-hidden-") })
	var shows []string
	for i := range 4 {
		shows = append(shows, fmt.Sprintf("%s/%d-~.png", among, i))
		w.put(shows[i])
		for j := range 1100 + rand.IntN(200) {
			w.put(fmt.Sprintf("%s/%d-hidden-%04d.png", among, i, j))
		}
	}
	w.put(fmt.Sprintf("%s/9-hidden-1.png", among))
	for size := 1; size <= 5; size++ {
		if got := listFilesNames(w.pages(listFilesUser("ana"), among, size, nil)); !slices.Equal(got, shows) {
			t.Errorf("%d each: %q, want %q", size, got, shows)
		}
	}

	// A page as large as the store's own lists, after which there is nothing that the caller may read.
	full := listFilesWord()
	for i := range 1000 {
		w.put(fmt.Sprintf("%s/%04d.png", full, i))
	}
	w.put(full+"/9999-hidden-1.png", full+"/9999-hidden-2/1.png")
	if p := w.get(listFilesUser("ana"), url.Values{"folder": {full}, "pageSize": {"1000"}}); p.status != http.StatusOK || len(p.files) != 1000 || p.token != "" {
		t.Errorf("%d with %d files and the token %q, want all 1000 and no token, since the caller may read no others", p.status, len(p.files), p.token)
	}
}

// TestListFilesAsksAsForADownload: about each file the rules get the questions that a download of it asks them,
// with context.listing true for a listing and false for a download, for a person and for an agent that acts for
// one, and a no to either of them keeps the file out.
func TestListFilesAsksAsForADownload(t *testing.T) {
	w := newListFilesWorld(t)
	in, uid, agent := "users/"+listFilesWord(), listFilesWord(), listFilesWord()
	names := []string{in + "/a.png", in + "/" + listFilesWord() + ".txt", in + "/pics/" + listFilesWord() + ".png", in + "/scan.raw", in + "/scans/" + listFilesWord() + ".raw"}
	files := w.put(names...)
	var mu sync.Mutex
	var asked map[string][]string // by the file's name
	var wantListing bool
	no := map[string]string{} // whom the rules keep a file from, by its name
	w.api.Rules = listFilesDecides(func(r rules.Request) (bool, error) {
		mu.Lock()
		want := wantListing
		mu.Unlock()
		gotListing, ok := r.Context["listing"].(bool)
		if !ok || gotListing != want {
			t.Errorf("about %s: context.listing = %#v, want %v", r.Resource.ID, r.Context["listing"], want)
		}
		if len(r.Context) > 0 {
			r.Context = maps.Clone(r.Context)
			delete(r.Context, "listing")
			if len(r.Context) == 0 {
				r.Context = nil
			}
		}
		b, err := json.Marshal(r)
		mu.Lock()
		defer mu.Unlock()
		if q := string(b); !slices.Contains(asked[r.Resource.ID], q) {
			asked[r.Resource.ID] = append(asked[r.Resource.ID], q)
		}
		return no[r.Resource.ID] != r.Subject.ID, err
	})
	for _, who := range []caller.Claims{
		{Sub: uid, Roles: []string{"editor"}},
		{Sub: agent, Kind: "agent", AgentRev: "7", ActOnBehalf: uid, OboRoles: []string{"editor"}, Hops: 1, Scope: "storage"},
	} {
		asked = map[string][]string{}
		wantListing = false
		b, _ := json.Marshal(who)
		for _, n := range names {
			h := http.Header{caller.PayloadHeader: {base64.RawURLEncoding.EncodeToString(b)}}
			if resp, body := w.fetch(h, "/v1/buckets/"+w.bucket+"/objects/"+n+"?alt=url"); resp.StatusCode != http.StatusOK {
				t.Fatalf("a download of %s: %d %s", n, resp.StatusCode, body)
			}
		}
		downloads := asked
		wantListing = true
		for _, size := range []int{100, 1} {
			asked = map[string][]string{}
			if got := listFilesNames(w.pages(who, in, size, nil)); len(got) != 5 {
				t.Fatalf("%d each: %q, want three files and two folders", size, got)
			}
			for _, n := range names {
				if got, want := slices.Sorted(slices.Values(asked[n])), slices.Sorted(slices.Values(downloads[n])); !slices.Equal(got, want) {
					t.Errorf("%d each: about %s the rules were asked\n%s\nand for a download of it\n%s", size, n, strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			}
		}
	}
	// The agent sees what both may read: the first file is kept from the person, and the folder's from the agent.
	no[names[0]], no[names[2]], no[names[3]], no[names[4]] = uid, agent, uid, agent
	want := slices.DeleteFunc(slices.Clone(files), func(f listFilesFile) bool { return f.Name != names[1] })
	p := w.get(caller.Claims{Sub: agent, Kind: "agent", ActOnBehalf: uid}, url.Values{"folder": {in}})
	if p.status != http.StatusOK || !reflect.DeepEqual(p.files, want) || len(p.folders) != 0 {
		t.Errorf("an agent for a person: %d %s, want %+v alone", p.status, p.whole, want)
	}
}

// TestListFilesManyCallers: each of many who ask at the same time gets an answer of their own.
func TestListFilesManyCallers(t *testing.T) {
	w := newListFilesWorld(t)
	const callers = 12
	var want [callers][]listFilesFile
	for i := range want {
		want[i] = w.put(fmt.Sprintf("users/u%d/a.png", i), fmt.Sprintf("users/u%d/%s.txt", i, listFilesWord()))
	}
	var wg sync.WaitGroup
	for i := range want {
		wg.Go(func() {
			for range 10 {
				who, in := listFilesUser(fmt.Sprintf("u%d", i)), fmt.Sprintf("users/u%d", i)
				p, top := w.get(who, url.Values{"folder": {in}}), w.get(who, url.Values{"folder": {"users"}})
				if !reflect.DeepEqual(p.files, want[i]) || !slices.Equal(top.names(), []string{in + "/"}) {
					t.Errorf("%s: %d %s and %d %s, want %+v", in, p.status, p.whole, top.status, top.whole, want[i])
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestListFilesDeletedMeanwhile: a file that is deleted while its folder is being read is left out, and the
// others show.
func TestListFilesDeletedMeanwhile(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	for _, size := range []int{100, 1, 2, 3, 4} {
		in, sub := listFilesWord(), listFilesWord()
		stay := w.put(in+"/b.png", in+"/"+listFilesWord()+".png", in+"/x.png")
		w.put(in + "/" + sub + "/2.png")
		going := map[string]bool{}
		for _, n := range []string{"a.png", "c.png", sub + "/1.png", sub + "-gone/1.png", "wa.png", "x0.png", "y/1.png", "~.png"} {
			going[key(w.bucket, in+"/"+n)] = true
			w.put(in + "/" + n)
		}
		w.store.listed = func(keys []string) {
			for _, k := range keys {
				if going[k] {
					w.store.drop(k)
				}
			}
		}
		want := []string{in + "/" + sub + "/"}
		for _, f := range stay {
			want = append(want, f.Name)
		}
		slices.Sort(want)
		if got := listFilesNames(w.pages(listFilesUser("ana"), in, size, nil)); !slices.Equal(got, want) {
			t.Errorf("%d each: %q\nwant %q", size, got, want)
		}
	}
}

// TestListFilesRefuses: what can't be asked for is refused.
func TestListFilesRefuses(t *testing.T) {
	w := newListFilesWorld(t)
	w.api.Rules = listFilesMay(listFilesAll)
	ana, in, sub := listFilesUser("ana"), listFilesWord(), listFilesWord()
	w.put(in+"/a.png", in+"/b.png", in+"/"+sub+"/1.png", in+"/"+sub+"/2.png", "x/c.png")
	tokens := func(b, folder string) (all []string) {
		for size := 1; size <= 2; size++ {
			for _, p := range w.of(b).pages(ana, folder, size, nil) {
				if p.token != "" {
					all = append(all, p.token)
				}
			}
		}
		return all
	}
	for _, q := range []url.Values{
		{"folder": {"/"}}, {"folder": {"//"}}, {"folder": {"/" + in}}, {"folder": {in + "//"}}, {"folder": {in + "//g"}}, {"folder": {in + "/../x"}}, {"folder": {"."}}, {"folder": {in + "/.."}},
		{"folder": {in + "\x00"}}, {"folder": {in + "/\n"}}, {"folder": {strings.Repeat("f", 1100)}}, {"folder": {in + "\xff"}},
		{"pageSize": {"0"}}, {"pageSize": {"-1"}}, {"pageSize": {"1001"}}, {"pageSize": {"ten"}}, {"pageSize": {"1.5"}}, {"pageSize": {"99999999999999999999"}},
	} {
		if q.Get("folder") == "" {
			q.Set("folder", in)
		}
		if p := w.get(ana, q); p.status != http.StatusBadRequest {
			t.Errorf("%v: %d %s, want 400", q, p.status, p.whole)
		}
	}

	// A bucket that a download is refused for can't be listed either, and any other can. A folder isn't a
	// bucket, whose files the rules would be asked about by half of their names.
	for _, b := range []string{w.bucket + "/" + in, w.bucket + "/..", "up loads", "*", "Uploads", "up_loads", "-uploads", "uploads-", "ü", "a.b", "up\x00", strings.Repeat("b", 64), strings.Repeat("b", 63), "b", "9-b"} {
		resp, body := w.fetch(nil, "/v1/buckets/"+url.PathEscape(b)+"/objects/a.png?alt=url")
		want := http.StatusOK
		if resp.StatusCode == http.StatusBadRequest {
			want = http.StatusBadRequest
		} else if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("a download from the bucket %q: %d %s", b, resp.StatusCode, body)
		}
		for _, folder := range []string{"", in} {
			if p := w.of(b).get(ana, url.Values{"folder": {folder}}); p.status != want {
				t.Errorf("the bucket %q: %d %s, want %d", b, p.status, p.whole, want)
			}
		}
	}

	// A token that this folder of this bucket never gave out isn't one that starts it over.
	other := w.of(w.bucket + "-2")
	other.put(in+"/a.png", in+"/b.png", in+"/"+sub+"/1.png", in+"/"+sub+"/2.png")
	bad := map[string][]string{
		"nobody's token": {"no token of ours!", "1", "100", "a.png", "%00", "AAAA", "null", "{}", "undefined"},
	}
	for _, e := range []*base64.Encoding{base64.RawURLEncoding, base64.StdEncoding} {
		bad["nobody's token"] = append(bad["nobody's token"], e.EncodeToString([]byte("garbage!")), e.EncodeToString([]byte("{}")), e.EncodeToString([]byte(`"a.png"`)))
	}
	bad["the bucket's own token"], bad["a token of the folder in it"], bad["another bucket's token"] = tokens(w.bucket, ""), tokens(w.bucket, in+"/"+sub), tokens(other.bucket, in)
	for _, own := range tokens(w.bucket, in) {
		if p := w.get(ana, url.Values{"folder": {in}, "pageToken": {own}}); p.status != http.StatusOK {
			t.Errorf("the folder's own token %q: %d %s", own, p.status, p.whole)
		}
		bad["the first letters of the folder's own token"] = append(bad["the first letters of the folder's own token"], own[:min(4, len(own))])
	}
	for name, tokens := range bad {
		if len(tokens) == 0 {
			t.Errorf("%s: there is none to try", name)
		}
		for _, token := range tokens {
			if p := w.get(ana, url.Values{"folder": {in}, "pageToken": {token}}); p.status != http.StatusBadRequest {
				t.Errorf("%s, %q: %d %s, want 400", name, token, p.status, p.whole)
			}
		}
	}
}

// TestListFilesFails: when the store or the rules engine fails, at whichever call, the listing fails too. It
// doesn't look like an empty folder, or like one with fewer files.
func TestListFilesFails(t *testing.T) {
	w := newListFilesWorld(t)
	in, sub := listFilesWord(), listFilesWord()
	w.put(in+"/a.png", in+"/b.png", in+"/"+sub+"/1.png", in+"/"+sub+"/deep/2.png", in+"/~.png")
	many := listFilesWord()
	for i := range 1100 {
		w.put(fmt.Sprintf("%s/%04d-hidden.png", many, i), fmt.Sprintf("%s/%s/%04d-hidden.png", many, sub, i))
	}
	w.put(many+"/~.png", many+"/"+sub+"/~.png")

	// Each call that a listing makes fails in another try, however often it is made again.
	var mu sync.Mutex
	var calls []string
	var fails string
	begin := func(failing string) {
		mu.Lock()
		defer mu.Unlock()
		calls, fails = nil, failing
	}
	call := func(what, of string) error {
		mu.Lock()
		defer mu.Unlock()
		c := what + " " + of
		calls = append(calls, c)
		if c == fails {
			return errors.New("away: " + of)
		}
		return nil
	}
	w.store.calls = call
	w.api.Rules = listFilesDecides(func(r rules.Request) (bool, error) {
		return !strings.HasSuffix(r.Resource.ID, "-hidden.png"), call("rules", r.Resource.ID)
	})
	for _, c := range []struct {
		folder, size string
		page         int
	}{{in, "100", 1}, {in, "1", 1}, {in, "2", 1}, {in, "3", 1}, {in, "1", 2}, {in, "1", 3}, {in, "2", 2}, {many, "100", 1}, {many, "1", 1}} {
		q := url.Values{"folder": {c.folder}, "pageSize": {c.size}}
		begin("")
		for range c.page - 1 {
			q.Set("pageToken", w.get(listFilesUser("ana"), q).token)
		}
		begin("")
		if p := w.get(listFilesUser("ana"), q); p.status != http.StatusOK || len(p.files)+len(p.folders) == 0 {
			t.Fatalf("%v: %d %s", q, p.status, p.whole)
		}
		mu.Lock()
		each := slices.Compact(slices.Sorted(slices.Values(calls)))
		mu.Unlock()
		if c.folder == many { // the lists, and some of the others
			each = slices.DeleteFunc(each, func(c string) bool {
				return !strings.HasPrefix(c, "list ") && !strings.HasSuffix(c, "~.png") && rand.IntN(400) > 0
			})
		}
		for _, failing := range each {
			begin(failing)
			p := w.get(listFilesUser("ana"), q)
			if p.status != http.StatusInternalServerError {
				t.Errorf("%v, and %q fails: %d %s, want 500", q, failing, p.status, p.whole)
			}
			if strings.Contains(p.whole, ".png") || strings.Contains(p.whole, sub) || strings.Contains(p.whole, "away") {
				t.Errorf("%v, and %q fails: the caller hears %s", q, failing, p.whole)
			}
		}
		begin("")
		if p := w.get(listFilesUser("ana"), q); p.status != http.StatusOK {
			t.Errorf("%v, once all is well again: %d %s", q, p.status, p.whole)
		}
	}

	// A question that the rules can't take isn't a failure: a download of that file is forbidden.
	w.api.Rules = listFilesDecides(func(r rules.Request) (bool, error) {
		if r.Resource.ID == in+"/b.png" {
			return false, fmt.Errorf("%w: what a name", rules.ErrBadInput)
		}
		return true, nil
	})
	if p := w.get(listFilesUser("ana"), url.Values{"folder": {in}}); p.status != http.StatusOK || !slices.Equal(p.names(), []string{in + "/" + sub + "/", in + "/a.png", in + "/~.png"}) {
		t.Errorf("the rules can't take a question about b.png: %d %s, want the others", p.status, p.whole)
	}
}

// TestListFilesDocs: the Storage API's page says how to call it, and what comes back.
func TestListFilesDocs(t *testing.T) {
	b, err := os.ReadFile("../../docs/storage.md")
	if err != nil {
		t.Fatal(err)
	}
	page := regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(string(b), "")
	for _, want := range []string{`GET /v1/buckets/\{bucket\}/objects\?folder=`, "pageSize", "pageToken", "nextPageToken", "[\"`]files[\"`]", "[\"`]folders[\"`]", `\b100\b`, `\b1,?000\b`} {
		if !regexp.MustCompile(want).MatchString(page) {
			t.Errorf("docs/storage.md doesn't say anything like %s", want)
		}
	}
}

// TestListFilesDemo shows what a person sees of a folder that others work in, too.
func TestListFilesDemo(t *testing.T) {
	w := newListFilesWorld(t).of("uploads")
	w.api.Rules = listFilesMay(func(path string) bool { return !strings.Contains(path, "draft") })
	want := w.put("party/invitation.png", "party/menu.png")
	w.put("party/draft-guests.txt", "party/photos/dancing.png", "party/drafts/old-menu.png")
	t.Run("alice", func(t *testing.T) { // on her own, without what the store's stand-in says at its end
		fmt.Println("In the bucket: invitation.png, menu.png, draft-guests.txt, photos/dancing.png and drafts/old-menu.png.")
		fmt.Println("The rules keep everything with \"draft\" in its name from Alice.")
		fmt.Println()
		fmt.Println("Alice asks for GET /v1/buckets/uploads/objects?folder=party")
		p := w.get(listFilesUser("alice"), url.Values{"folder": {"party"}})
		if p.status != http.StatusOK {
			fmt.Printf("  %d %s\n", p.status, strings.TrimSpace(p.whole))
		}
		for _, f := range p.files {
			fmt.Printf("  %s, %d bytes, %s\n", f.Name, f.Size, f.ContentType)
		}
		for _, f := range p.folders {
			fmt.Printf("  %s/\n", f)
		}
		if !reflect.DeepEqual(p.files, want) || !slices.Equal(p.folders, []string{"party/photos"}) {
			t.Error("that isn't what Alice may see")
		}
	})
}
