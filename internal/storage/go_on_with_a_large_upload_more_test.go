package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// goOnPeople takes any token of the form "uid.something", as if each were one
// that the person got when the one before ran out.
type goOnPeople struct{}

func (goOnPeople) Verify(_ context.Context, token string) (json.RawMessage, error) {
	uid, _, ok := strings.Cut(token, ".")
	if !ok || uid == "" {
		return nil, errors.New("not a token")
	}
	return json.Marshal(map[string]string{"sub": uid, "kind": "user"})
}

func goOnRenew(e *fbSDKUploadEnv) { e.alice = "alice." + fbSDKUploadID() }

// goOnAllowAll lets everybody do everything, so that nothing is hidden by the rules.
func goOnAllowAll(t *testing.T, e *fbSDKUploadEnv) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{"schema.cedarschema": fbSDKUploadSchema, "all.cedar": "@id(\"all\")\npermit (principal, action, resource);\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.authz.engine = rules.New(rs)
}

// The SDK doubles its pieces while all goes well, and a file may be cut in any
// other way. Each request may come with a newer token of the same person.
func TestGoOnLargeUploadAnyPieces(t *testing.T) {
	odd := int(fbSDKUploadRandBytes(1)[0]) + 1
	for i, pieces := range [][]int{
		{goOnChunk, 2 * goOnChunk, 4 * goOnChunk, 991 + odd}, // the SDK's
		{goOnChunk, 2 * goOnChunk},
		{odd, 300_000, 7, 200_000 + odd},
		{goOnChunk + odd, goOnChunk - odd},
		{100 + odd},
		{40, 60 + odd},
		{goOnChunk},
		{goOnChunk / 2, goOnChunk / 2},
	} {
		e := newFBSDKUploadEnv(t, 4<<20, true)
		e.api.Auth.Verifier = goOnPeople{}
		goOnRenew(e)
		total := 0
		for _, n := range pieces {
			total += n
		}
		name := fmt.Sprintf("open/%d-%s.bin", i, fbSDKUploadID())
		data := fbSDKUploadRandBytes(total)
		path := goOnAddress(t, goOnStart(e, e.alias, name, total, "text/csv"))
		at := 0
		for _, n := range pieces[:len(pieces)-1] {
			goOnRenew(e)
			goOnPiece(t, e, path, at, data[at:at+n])
			at += n
			goOnRenew(e)
			goOnProgress(t, e, path, at, "active")
			if r := goOnSend(e, path, "Firebase bob."+fbSDKUploadID(), "query", -1, nil); r.Code != 403 {
				t.Fatalf("another person's query: HTTP %d", r.Code)
			}
		}
		goOnHidden(t, e, e.alias, name)
		goOnRenew(e)
		gen := goOnFinish(t, e, path, e.alias, name, "text/csv", data, at)
		goOnRenew(e)
		goOnProgress(t, e, path, total, "final")
		if again := goOnFinish(t, e, path, e.alias, name, "text/csv", data, at); again != gen {
			t.Error("sending the last piece again made another generation")
		}
		goOnEvents(t, e, 1)
	}
}

// Whom the rules let in without signing in can send a large file too, and
// nobody else can go on with it.
func TestGoOnLargeUploadGuest(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	name, data := "public/"+fbSDKUploadID(), fbSDKUploadRandBytes(goOnChunk+55)
	h := map[string]string{
		"Content-Type": "application/json; charset=utf-8", goOnHeader + "Protocol": "resumable", goOnHeader + "Command": "start",
		goOnHeader + "Header-Content-Length": strconv.Itoa(len(data)), goOnHeader + "Header-Content-Type": "text/plain",
	}
	path := goOnAddress(t, e.do("POST", "/v0/b/"+e.alias+"/o?name="+fbSDKUploadEscape(name), "", strings.NewReader(`{"contentType":"text/plain"}`), h))
	if r := goOnSend(e, path, "", "upload", 0, data[:goOnChunk]); r.Code != 200 {
		t.Fatalf("a guest's piece: HTTP %d %s", r.Code, r.Body)
	}
	if r := goOnSend(e, path, "Firebase "+e.bob, "upload, finalize", goOnChunk, data[goOnChunk:]); r.Code != 403 {
		t.Fatalf("somebody else's last piece: HTTP %d", r.Code)
	}
	r := goOnSend(e, path, "", "upload, finalize", goOnChunk, data[goOnChunk:])
	if r.Code != 200 || r.Header().Get(goOnHeader+"Status") != "final" {
		t.Fatalf("a guest's last piece: HTTP %d %v %s", r.Code, r.Header(), r.Body)
	}
	got := e.do("GET", "/v0/b/"+e.alias+"/o/"+fbSDKUploadEscape(name)+"?alt=media", "", nil, nil)
	if got.Code != 200 || !bytes.Equal(got.Body.Bytes(), data) {
		t.Fatalf("the guest's file: HTTP %d, %d bytes", got.Code, got.Body.Len())
	}
	goOnEvents(t, e, 1)
}

// A connection that breaks in the middle of a piece loses at most that piece.
// The SDK asks how much is there, and goes on from it.
func TestGoOnLargeUploadCutConnection(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	name, data := "open/"+fbSDKUploadID(), fbSDKUploadRandBytes(3*goOnChunk+101)
	path := goOnAddress(t, goOnStart(e, e.alias, name, len(data), "text/plain"))
	goOnPiece(t, e, path, 0, data[:goOnChunk])
	at := goOnChunk
	for _, cut := range []struct {
		command string
		n, end  int
	}{{"upload", 1000, 2 * goOnChunk}, {"upload", 0, 2 * goOnChunk}, {"upload, finalize", 70_000, len(data)}} {
		sent := data[at : at+cut.n]
		e.do("POST", path, "Firebase "+e.alice, io.MultiReader(bytes.NewReader(sent), iotest.ErrReader(io.ErrUnexpectedEOF)),
			map[string]string{goOnHeader + "Command": cut.command, goOnHeader + "Offset": strconv.Itoa(at)})
		r := goOnSend(e, path, "Firebase "+e.alice, "query", -1, nil)
		n, err := strconv.Atoi(r.Header().Get(goOnHeader + "Size-Received"))
		if r.Code != 200 || r.Header().Get(goOnHeader+"Status") != "active" || err != nil || n < at || n > at+cut.n {
			t.Fatalf("after %d bytes of a piece at %d: HTTP %d %v", cut.n, at, r.Code, r.Header())
		}
		at = n
		goOnEvents(t, e, 0)
		goOnHidden(t, e, e.alias, name)
	}
	goOnPiece(t, e, path, at, data[at:3*goOnChunk])
	goOnFinish(t, e, path, e.alias, name, "text/plain", data, 3*goOnChunk)
	goOnEvents(t, e, 1)
}

// Rules that let everybody do everything show no more than the finished files:
// what the service keeps of an upload isn't a file of the bucket.
func TestGoOnLargeUploadOutOfSight(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	goOnAllowAll(t, e)
	name, data := "film-"+fbSDKUploadID()+".mp4", fbSDKUploadRandBytes(goOnChunk+88)
	look := func(step string, there bool) {
		t.Helper()
		for _, path := range []string{"/v0/b/" + e.alias + "/o?delimiter=%2F&prefix=", "/v0/b/" + e.alias + "/o?delimiter=%2F", "/v1/buckets/" + e.bucket + "/objects?folder="} {
			r := e.do("GET", path, "Firebase "+e.alice, nil, nil)
			var list struct{ Items, Files, Prefixes, Folders []json.RawMessage }
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &list) != nil {
				t.Fatalf("%s: %s: HTTP %d %s", step, path, r.Code, r.Body)
			}
			want := 0
			if there {
				want = 1
			}
			if len(list.Items)+len(list.Files) != want || len(list.Prefixes)+len(list.Folders) != 0 {
				t.Errorf("%s: %s lists %s", step, path, r.Body)
			}
		}
		// Ask for each thing that the store holds as if it were a file.
		e.store.mu.Lock()
		var keys []string
		for k := range e.store.objs {
			if rest, ok := strings.CutPrefix(k, e.bucket+"/"); ok && rest != name {
				keys = append(keys, rest)
			}
		}
		e.store.mu.Unlock()
		for _, k := range keys {
			for _, path := range []string{"/v0/b/" + e.alias + "/o/" + fbSDKUploadEscape(k), "/v0/b/" + e.alias + "/o/" + fbSDKUploadEscape(k) + "?alt=media", "/v1/buckets/" + e.bucket + "/objects/" + k} {
				if r := e.do("GET", path, "Firebase "+e.bob, nil, nil); r.Code < 400 {
					t.Errorf("%s: anybody can open what the service keeps of the upload: %s: HTTP %d", step, path, r.Code)
				}
			}
		}
	}
	look("before", false)
	path := goOnAddress(t, goOnStart(e, e.alias, name, len(data), "video/mp4"))
	look("started", false)
	goOnPiece(t, e, path, 0, data[:goOnChunk])
	look("half", false)
	goOnFinish(t, e, path, e.alias, name, "video/mp4", data, goOnChunk)
	look("finished", true)
	// The pieces aren't kept beside the finished file.
	e.store.mu.Lock()
	kept := 0
	for _, o := range e.store.objs {
		kept += len(o.data)
	}
	e.store.mu.Unlock()
	if kept >= len(data)+goOnChunk {
		t.Errorf("%d bytes are kept for a file of %d", kept, len(data))
	}
	second := goOnAddress(t, goOnStart(e, e.alias, "other", len(data), "video/mp4"))
	goOnPiece(t, e, second, 0, data[:goOnChunk])
	goOnCancel(t, e, second)
	look("canceled", true)
}

// Nobody has to come back to an abandoned upload for it to be deleted: the next
// upload that starts in the bucket does that. Younger ones stay.
func TestGoOnLargeUploadAbandoned(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	e.api.Auth.Verifier = goOnPeople{}
	goOnRenew(e)
	held := func() (n int) {
		e.store.mu.Lock()
		defer e.store.mu.Unlock()
		for _, o := range e.store.objs {
			n += len(o.data)
		}
		return n
	}
	synctest.Test(t, func(t *testing.T) {
		young := fbSDKUploadRandBytes(goOnChunk + 9)
		for range 3 {
			old := goOnAddress(t, goOnStart(e, e.alias, "open/"+fbSDKUploadID(), 2*goOnChunk, "text/plain"))
			goOnPiece(t, e, old, 0, fbSDKUploadRandBytes(goOnChunk+1))
		}
		time.Sleep(3 * time.Hour)
		name := "open/" + fbSDKUploadID()
		path := goOnAddress(t, goOnStart(e, e.alias, name, len(young), "text/plain"))
		goOnPiece(t, e, path, 0, young[:goOnChunk])
		time.Sleep(22 * time.Hour)
		next := goOnAddress(t, goOnStart(e, e.alias, "open/"+fbSDKUploadID(), 50, "text/plain"))
		time.Sleep(time.Minute)
		if n := held(); n >= 2*goOnChunk {
			t.Errorf("%d bytes are kept: the abandoned uploads are still there", n)
		}
		goOnProgress(t, e, next, 0, "active")
		goOnProgress(t, e, path, goOnChunk, "active")
		goOnFinish(t, e, path, e.alias, name, "text/plain", young, goOnChunk)
		goOnEvents(t, e, 1)
	})
}

// Behind an edge that ends TLS, the address that the page gets has to be the
// page's kind too: a browser doesn't send to http from a page of https.
func TestGoOnLargeUploadBehindTheEdge(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	data := fbSDKUploadRandBytes(goOnChunk + 5)
	name := "open/" + fbSDKUploadID()
	r := e.do("POST", "/v0/b/"+e.alias+"/o?name="+fbSDKUploadEscape(name), "Firebase "+e.alice, strings.NewReader("{}"), map[string]string{
		"Content-Type": "application/json", "X-Forwarded-Proto": "https", goOnHeader + "Protocol": "resumable", goOnHeader + "Command": "start",
		goOnHeader + "Header-Content-Length": strconv.Itoa(len(data)), goOnHeader + "Header-Content-Type": "text/plain",
	})
	path, ok := strings.CutPrefix(r.Header().Get(goOnHeader+"URL"), "https://files.example")
	if r.Code != 200 || !ok || !strings.HasPrefix(path, "/") {
		t.Fatalf("start behind the edge: HTTP %d, upload URL %q", r.Code, r.Header().Get(goOnHeader+"URL"))
	}
	goOnPiece(t, e, path, 0, data[:goOnChunk])
	goOnFinish(t, e, path, e.alias, name, "text/plain", data, goOnChunk)
}
