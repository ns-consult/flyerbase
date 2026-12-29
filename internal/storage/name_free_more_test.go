package storage

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// nameLate lets a test step in between the service and its store.
type nameLate struct {
	store http.Handler
	mu    sync.Mutex
	// before, if set, answers a request itself (true) or changes the store before
	// the request reaches it.
	before func(w http.ResponseWriter, r *http.Request) bool
}

func (l *nameLate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	before := l.before
	l.mu.Unlock()
	if before != nil && before(w, r) {
		return
	}
	l.store.ServeHTTP(w, r)
}

func (l *nameLate) set(before func(w http.ResponseWriter, r *http.Request) bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.before = before
}

// newNameLate is newNameFreeEnv with a nameLate before the store.
func newNameLate(t *testing.T, az Authorizer) (*nameFreeEnv, *nameLate) {
	t.Helper()
	e := newNameFreeEnv(t, az)
	l := &nameLate{store: e.s3}
	srv := httptest.NewServer(l)
	t.Cleanup(srv.Close)
	e.api.Blobs = NewS3(S3Config{Endpoint: srv.URL, Bucket: e.physical, AccessKey: "test", SecretKey: "test"})
	return e, l
}

func (e *nameFreeEnv) named(word string) string {
	return "users/" + e.user + "/" + nameFreeWord(word) + ".png"
}

func (e *nameFreeEnv) mustPut(name string, data []byte) string {
	e.t.Helper()
	code, out := e.doPut(e.user, name, "image/png", data)
	if code != http.StatusCreated {
		e.t.Fatalf("upload %s: %d %v", name, code, out)
	}
	gen, _ := out["generation"].(string)
	return gen
}

func nameTaken(out map[string]any) bool {
	msg, _ := out["error"].(string)
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "exist") || strings.Contains(msg, "already") || strings.Contains(msg, "taken")
}

// Somebody else's file comes after the service has looked and before its own
// file is stored. It stays, also if it has the same content, and whatever the
// size, and the caller hears that the name is taken.
func TestNameFreeSomebodyFasterInBetween(t *testing.T) {
	e, late := newNameLate(t, &nameFreeAllowAll{})
	e.api.MaxSize = 40 << 20
	src := e.named("src-")
	small := bytes.Repeat([]byte(nameFreeWord("words ")), 50)
	e.mustPut(src, small)
	big := bytes.Repeat([]byte(nameFreeWord("video ")), (17<<20+rand.IntN(1<<20))/11)
	type ask func(name string) (int, map[string]any)
	upload := func(data []byte) ask {
		return func(name string) (int, map[string]any) { return e.doPut(e.user, name, "image/png", data, "*") }
	}
	copied := func(move bool) ask {
		return func(name string) (int, map[string]any) { return e.doCopy(e.user, src, name, move, "*") }
	}
	for _, c := range []struct {
		label  string
		do     ask
		theirs []byte
	}{
		{"an upload", upload(small), []byte("theirs")},
		{"an upload of the same content", upload(small), small},
		{"a large upload", upload(big), []byte("theirs")},
		{"a large upload of the same content", upload(big), big},
		{"a copy", copied(false), []byte("theirs")},
		{"a copy of the same content", copied(false), small},
		{"a rename", copied(true), []byte("theirs")},
		{"a rename of the same content", copied(true), small},
	} {
		for _, gen := range []string{nameFreeWord("evt-"), ""} {
			name := e.named("late-")
			before := len(e.events())
			var once atomic.Bool
			late.set(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPut || once.Swap(true) {
					return false
				}
				e.s3.setRaw(e.physical, e.bucket, name, c.theirs, "image/png", gen)
				return false
			})
			code, out := c.do(name)
			late.set(nil)
			if code != http.StatusPreconditionFailed || !nameTaken(out) {
				t.Errorf("%s, a moment after somebody else (generation %q): got %d %v, want 412 that says that the name is taken", c.label, gen, code, out)
			}
			if o, _ := e.s3.getRaw(e.physical, e.bucket, name); !bytes.Equal(o.data, c.theirs) || o.gen != gen {
				t.Errorf("%s: the other's file has changed: %d bytes of generation %q, want %d of %q", c.label, len(o.data), o.gen, len(c.theirs), gen)
			}
			if o, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok || !bytes.Equal(o.data, small) {
				t.Errorf("%s: the old file is gone or has changed", c.label)
			}
			if n := len(e.events()) - before; n != 0 {
				t.Errorf("%s: %d events, want none", c.label, n)
			}
		}
	}
	// With nobody in between, a large file is stored.
	name := e.named("large-")
	if code, out := e.doPut(e.user, name, "image/png", big, "*"); code != http.StatusCreated {
		t.Fatalf("a large upload to a free name: got %d %v, want 201", code, out)
	}
	if o, _ := e.s3.getRaw(e.physical, e.bucket, name); !bytes.Equal(o.data, big) {
		t.Errorf("a large upload stored %d bytes, want %d", len(o.data), len(big))
	}
}

// Two at the same moment make the same copy, or send the same content: one of
// them made the file, and there is one event.
func TestNameFreeSameContentAtOnce(t *testing.T) {
	e := newNameFreeEnv(t, nil)
	src, data := e.named("src-"), []byte("same "+nameFreeWord("content-"))
	e.mustPut(src, data)
	for _, c := range []struct {
		label string
		do    func(name string) (int, map[string]any)
	}{
		{"uploads", func(name string) (int, map[string]any) { return e.doPut(e.user, name, "image/png", data, "*") }},
		{"copies", func(name string) (int, map[string]any) { return e.doCopy(e.user, src, name, false, "*") }},
	} {
		name, before := e.named("same-"), len(e.events())
		const n = 12
		codes, ids := make([]int, n), make([]string, n)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				<-start
				var out map[string]any
				codes[i], out = c.do(name)
				ids[i], _ = out["eventId"].(string)
			})
		}
		close(start)
		wg.Wait()
		won := -1
		for i, code := range codes {
			switch {
			case code == http.StatusCreated && won < 0:
				won = i
			case code != http.StatusPreconditionFailed:
				t.Errorf("%s of one content at once: %v, want one 201 and the others 412", c.label, codes)
				return
			}
		}
		evs := e.events()[before:]
		if won < 0 || len(evs) != 1 || evs[0].ID != ids[won] {
			t.Errorf("%s of one content at once: %v with %d events, want one 201 and its event", c.label, codes, len(evs))
		}
	}
}

// After the store's answer got lost, the rest happens as if it had come: the
// events, the file's generation, and the old file's end after a rename.
func TestNameFreeLostAnswerFinishes(t *testing.T) {
	e := newNameFreeEnv(t, nil)
	data := []byte("content " + nameFreeWord("c"))
	for _, c := range []string{"upload", "copy", "rename"} {
		src, name := e.named("src-"), e.named("new-")
		srcGen := e.mustPut(src, data)
		before := len(e.events())
		var code int
		var out map[string]any
		want := []string{"finalized " + name}
		switch c {
		case "upload":
			atomic.StoreInt32(&e.s3.dropPutOnce, 1)
			code, out = e.doPut(e.user, name, "image/png", data, "*")
		case "copy":
			atomic.StoreInt32(&e.s3.dropCopyOnce, 1)
			code, out = e.doCopy(e.user, src, name, false, "*")
		case "rename":
			atomic.StoreInt32(&e.s3.dropCopyOnce, 1)
			code, out = e.doCopy(e.user, src, name, true, "*")
			want = append(want, "deleted "+src)
		}
		if code != http.StatusCreated {
			t.Fatalf("%s with a lost answer: got %d %v, want 201", c, code, out)
		}
		id, _ := out["eventId"].(string)
		var got []string
		for _, ev := range e.events()[before:] {
			var d event.ObjectData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			kind := ev.Type[strings.LastIndex(ev.Type, ".")+1:]
			got = append(got, kind+" "+d.Name)
			if kind == "finalized" && (ev.ID != id || d.Generation != id) || kind == "deleted" && d.Generation != srcGen {
				t.Errorf("%s with a lost answer: event %s of generation %s, the answer names %s, the old file had %s", c, ev.ID, d.Generation, id, srcGen)
			}
		}
		if strings.Join(got, ", ") != strings.Join(want, ", ") {
			t.Errorf("%s with a lost answer: events %q, want %q", c, got, want)
		}
		if o, ok := e.s3.getRaw(e.physical, e.bucket, name); !ok || !bytes.Equal(o.data, data) || o.gen != id || id == "" {
			t.Errorf("%s with a lost answer: the new file has generation %q, want %q", c, o.gen, id)
		}
		if code, out := e.doPut(e.user, name, "image/png", data, "*"); code != http.StatusPreconditionFailed {
			t.Errorf("an upload of the same after %s with a lost answer: got %d %v, want 412", c, code, out)
		}
		if _, there := e.s3.getRaw(e.physical, e.bucket, src); there == (c == "rename") {
			t.Errorf("%s with a lost answer: the old file is there: %v", c, there)
		}
	}
}

// If the store can't say whether the name is free, nothing is written, for a
// store that doesn't know the header, and the rules still come first.
func TestNameFreeCantLook(t *testing.T) {
	az := &nameFreeAllowAll{}
	e, late := newNameLate(t, az)
	e.s3.ignoreIfNone = true
	src, name := e.named("src-"), e.named("there-")
	e.mustPut(src, []byte("mine"))
	e.mustPut(name, []byte("theirs"))
	late.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead || !strings.HasSuffix(r.URL.Path, "/"+name) {
			return false
		}
		w.WriteHeader(http.StatusInternalServerError)
		return true
	})
	asks := map[string]func() (int, map[string]any){
		"an upload": func() (int, map[string]any) { return e.doPut(e.user, name, "image/png", []byte("mine"), "*") },
		"a copy":    func() (int, map[string]any) { return e.doCopy(e.user, src, name, false, "*") },
		"a rename":  func() (int, map[string]any) { return e.doCopy(e.user, src, name, true, "*") },
	}
	before := len(e.events())
	for _, denied := range []bool{false, true} {
		want := http.StatusInternalServerError
		if denied {
			want = http.StatusForbidden
		}
		az.mu.Lock()
		az.deny = map[string]bool{"writeObject": denied}
		az.mu.Unlock()
		for label, do := range asks {
			if code, out := do(); code != want {
				t.Errorf("%s while the store can't look (denied by the rules: %v): got %d %v, want %d", label, denied, code, out, want)
			}
			if o, _ := e.s3.getRaw(e.physical, e.bucket, name); string(o.data) != "theirs" {
				t.Errorf("%s while the store can't look replaced the file", label)
			}
			if _, ok := e.s3.getRaw(e.physical, e.bucket, src); !ok {
				t.Fatalf("%s while the store can't look removed the old file", label)
			}
		}
	}
	if n := len(e.events()) - before; n != 0 {
		t.Errorf("%d events though nothing was written", n)
	}
}

// A name is taken only as long as a file has exactly this name in this bucket.
func TestNameFreeAgain(t *testing.T) {
	e := newNameFreeEnv(t, nil)
	name, other := e.named("twice-"), e.named("other-")
	put := func(label, name string, want int) {
		t.Helper()
		if code, out := e.doPut(e.user, name, "image/png", []byte(label), "*"); code != want {
			t.Errorf("%s: got %d %v, want %d", label, code, out, want)
		}
	}
	put("the first upload", name, http.StatusCreated)
	put("the second upload", name, http.StatusPreconditionFailed)
	for _, near := range []string{name + ".png", strings.TrimSuffix(name, "g"), strings.ToUpper(name[len(name)-9:]), name + "/inside.png"} {
		if !strings.HasPrefix(near, "users/") {
			near = "users/" + e.user + "/" + near
		}
		put("a name like it, "+near, near, http.StatusCreated)
	}
	bucket := e.bucket
	e.bucket = nameFreeWord("second-")
	put("the same name in another bucket", name, http.StatusCreated)
	e.bucket = bucket

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, e.objURL(name), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(caller.PayloadHeader, claims(e.user))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	put("an upload after the file was deleted", name, http.StatusCreated)
	if code, out := e.doCopy(e.user, name, other, true, "*"); code != http.StatusCreated {
		t.Fatalf("rename: %d %v", code, out)
	}
	put("an upload after the file was renamed", name, http.StatusCreated)
	put("an upload to the name that the file has now", other, http.StatusPreconditionFailed)
}

// The header means something for uploads, copies and renames only.
func TestNameFreeOtherRequestsStay(t *testing.T) {
	e := newNameFreeEnv(t, nil)
	seen := map[string][]int{}
	for _, header := range []string{"", "*", `"abc"`} {
		name := e.named("copied-")
		e.s3.setRaw(e.physical, e.bucket, name, []byte("copied into the store"), "image/png", "")
		for _, method := range []string{http.MethodPost, http.MethodPost, http.MethodGet, http.MethodDelete} {
			req, err := http.NewRequestWithContext(t.Context(), method, e.objURL(name), nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(caller.PayloadHeader, claims(e.user))
			if header != "" {
				req.Header.Set("If-None-Match", header)
			}
			resp, err := (&http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			seen[header] = append(seen[header], resp.StatusCode)
		}
	}
	for header, got := range seen {
		for i, want := range []int{http.StatusCreated, http.StatusOK, http.StatusTemporaryRedirect, http.StatusOK} {
			if got[i] != want {
				t.Errorf("If-None-Match %q on registering, registering again, reading and deleting: %v, want 201, 200, 307 and 200", header, got)
				break
			}
		}
	}
	// It does for a store of another kind, which can only be asked before.
	mem := &memBlobs{}
	e.api.Blobs = mem
	name := e.named("memory-")
	for i, want := range []int{http.StatusCreated, http.StatusPreconditionFailed} {
		if code, out := e.doPut(e.user, name, "image/png", []byte{byte('a' + i)}, "*"); code != want {
			t.Errorf("upload %d to a store in memory: got %d %v, want %d", i+1, code, out, want)
		}
	}
	if _, _, err := mem.Head(t.Context(), e.bucket+"/"+name); errors.Is(err, ErrNotFound) {
		t.Errorf("the store in memory doesn't have the file")
	}
}
