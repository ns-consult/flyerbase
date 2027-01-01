package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ns-consult/flyerbase/internal/event"
)

const goOnChunk = 256 << 10
const goOnHeader = "X-Goog-Upload-"

func goOnStart(e *fbSDKUploadEnv, alias, name string, size int, kind string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"name": name, "contentType": kind})
	return e.do("POST", "/v0/b/"+alias+"/o?name="+fbSDKUploadEscape(name), "Firebase "+e.alice, bytes.NewReader(body), map[string]string{
		"Content-Type": "application/json; charset=utf-8", goOnHeader + "Protocol": "resumable", goOnHeader + "Command": "start",
		goOnHeader + "Header-Content-Length": strconv.Itoa(size), goOnHeader + "Header-Content-Type": kind,
	})
}

func goOnAddress(t *testing.T, r *httptest.ResponseRecorder) string {
	t.Helper()
	addr := r.Header().Get(goOnHeader + "URL")
	u, err := url.Parse(addr)
	if r.Code != 200 || r.Header().Get(goOnHeader+"Status") != "active" || err != nil || u.Scheme != "http" || u.Host != "files.example" || u.Path == "" {
		t.Fatalf("start: HTTP %d, status %q, upload URL %q, body %s", r.Code, r.Header().Get(goOnHeader+"Status"), addr, r.Body)
	}
	return u.RequestURI()
}

func goOnSend(e *fbSDKUploadEnv, path, who, command string, at int, b []byte) *httptest.ResponseRecorder {
	h := map[string]string{goOnHeader + "Command": command}
	if at >= 0 {
		h[goOnHeader+"Offset"] = strconv.Itoa(at)
	}
	return e.do("POST", path, who, bytes.NewReader(b), h)
}

func goOnProgress(t *testing.T, e *fbSDKUploadEnv, path string, n int, status string) {
	t.Helper()
	r := goOnSend(e, path, "Firebase "+e.alice, "query", -1, nil)
	if r.Code != 200 || r.Header().Get(goOnHeader+"Size-Received") != strconv.Itoa(n) || r.Header().Get(goOnHeader+"Status") != status {
		t.Fatalf("query: HTTP %d, headers %v, want %s at %d", r.Code, r.Header(), status, n)
	}
}

func goOnPiece(t *testing.T, e *fbSDKUploadEnv, path string, at int, b []byte) {
	t.Helper()
	r := goOnSend(e, path, "Firebase "+e.alice, "upload", at, b)
	if r.Code != 200 || r.Header().Get(goOnHeader+"Status") != "active" {
		t.Fatalf("piece at %d: %d %v %s", at, r.Code, r.Header(), r.Body)
	}
}

func goOnEvents(t *testing.T, e *fbSDKUploadEnv, n int) {
	t.Helper()
	if got := e.js.len(); got != n {
		t.Fatalf("got %d events, want %d", got, n)
	}
}

func goOnHidden(t *testing.T, e *fbSDKUploadEnv, alias, name string) {
	t.Helper()
	base := "/v0/b/" + alias + "/o"
	for _, tail := range []string{"", "?alt=media"} {
		if r := e.do("GET", base+"/"+fbSDKUploadEscape(name)+tail, "Firebase "+e.alice, nil, nil); r.Code != 404 {
			t.Fatalf("unfinished %q exposed at %q: HTTP %d", name, tail, r.Code)
		}
	}
	prefix := name[:strings.LastIndex(name, "/")+1]
	r := e.do("GET", base+"?delimiter=%2F&prefix="+fbSDKUploadEscape(prefix), "Firebase "+e.alice, nil, nil)
	var listing struct{ Items, Prefixes []json.RawMessage }
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &listing) != nil || len(listing.Items)+len(listing.Prefixes) != 0 {
		t.Fatalf("listing before completion: HTTP %d %s", r.Code, r.Body)
	}
}

func goOnFinish(t *testing.T, e *fbSDKUploadEnv, path, alias, name, kind string, data []byte, at int) string {
	t.Helper()
	r := goOnSend(e, path, "Bearer "+e.alice, "upload, finalize", at, data[at:])
	if r.Header().Get(goOnHeader+"Status") != "final" {
		t.Fatalf("finalize: HTTP %d %v %s", r.Code, r.Header(), r.Body)
	}
	meta := e.parseJSON(t, r, 200)
	gen, _ := meta["generation"].(string)
	token, _ := meta["downloadTokens"].(string)
	if gen == "" || meta["name"] != name || meta["bucket"] != alias || meta["contentType"] != kind || meta["size"] != strconv.Itoa(len(data)) {
		t.Fatalf("wrong metadata for %s: %v", name, meta)
	}
	read := e.do("GET", "/v0/b/"+alias+"/o/"+fbSDKUploadEscape(name), "Firebase "+e.alice, nil, nil)
	stored := e.parseJSON(t, read, 200)
	for _, k := range []string{"generation", "size", "name", "bucket", "contentType", "downloadTokens", "md5Hash"} {
		if meta[k] != stored[k] {
			t.Errorf("final %s differs from stored metadata", k)
		}
	}
	e.checkDownloadToken(t, alias, name, token, kind, data)
	return gen
}

func TestGoOnLargeUploadDemo(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	name := "open/album-" + fbSDKUploadID() + "/live + #雪.mp4"
	data := fbSDKUploadRandBytes(2*goOnChunk + 177)
	start := goOnStart(e, e.alias, name, len(data), "video/mp4")
	fmt.Printf("Start a 524465 byte video: HTTP %d\n", start.Code)
	path := goOnAddress(t, start)
	goOnProgress(t, e, path, 0, "active")
	goOnHidden(t, e, e.alias, name)
	for i := range 2 {
		goOnPiece(t, e, path, i*goOnChunk, data[i*goOnChunk:(i+1)*goOnChunk])
		goOnProgress(t, e, path, (i+1)*goOnChunk, "active")
		goOnHidden(t, e, e.alias, name)
		goOnEvents(t, e, 0)
		fmt.Printf("Paused at %d bytes. No file is visible yet.\n", (i+1)*goOnChunk)
	}
	gen := goOnFinish(t, e, path, e.alias, name, "video/mp4", data, 2*goOnChunk)
	goOnEvents(t, e, 1)
	e.checkFinalizedEvent(t, e.js.last(), e.bucket, name, int64(len(data)), "video/mp4", fbSDKUploadMD5(data), gen, event.AuthUser, "alice")
	goOnProgress(t, e, path, len(data), "final")
	for _, cmd := range []string{"query", "upload, finalize"} {
		at, b := -1, []byte(nil)
		if cmd != "query" {
			at, b = 2*goOnChunk, data[2*goOnChunk:]
		}
		if r := goOnSend(e, path, "Firebase "+e.bob, cmd, at, b); r.Code != 403 {
			t.Fatalf("final %s for another user: %d", cmd, r.Code)
		}
	}
	if got := goOnFinish(t, e, path, e.alias, name, "video/mp4", data, 2*goOnChunk); got != gen {
		t.Fatal("retry replaced the file")
	}
	goOnEvents(t, e, 1)
	fmt.Printf("Final response retried. Downloaded %d matching bytes, one event.\n", len(data))
}

func TestGoOnLargeUploadOffsets(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	data := fbSDKUploadRandBytes(goOnChunk + int(fbSDKUploadRandBytes(1)[0]) + 27)
	name := "large/" + fbSDKUploadID() + ".bin"
	path := goOnAddress(t, goOnStart(e, e.alias2, name, len(data), "application/octet-stream"))
	goOnPiece(t, e, path, 0, data[:goOnChunk])
	for _, bad := range []struct {
		command      string
		offset, size int
	}{
		{"upload", 0, goOnChunk}, {"upload", goOnChunk - 1, 1}, {"upload", goOnChunk + 1, 1},
		{"upload, finalize", goOnChunk - 1, len(data) - goOnChunk + 1}, {"upload, finalize", goOnChunk, len(data) - goOnChunk - 1},
		{"upload, finalize", goOnChunk, len(data) - goOnChunk + 1},
	} {
		r := goOnSend(e, path, "Firebase "+e.alice, bad.command, bad.offset, fbSDKUploadRandBytes(bad.size))
		if r.Code != 400 {
			t.Fatalf("%+v: HTTP %d", bad, r.Code)
		}
		goOnProgress(t, e, path, goOnChunk, "active")
		goOnEvents(t, e, 0)
		goOnHidden(t, e, e.alias2, name)
	}
	gen := goOnFinish(t, e, path, e.alias2, name, "application/octet-stream", data, goOnChunk)
	goOnEvents(t, e, 1)
	e.checkFinalizedEvent(t, e.js.last(), e.bucket2, name, int64(len(data)), "application/octet-stream", fbSDKUploadMD5(data), gen, event.AuthUser, "alice")
}

func TestGoOnLargeUploadRules(t *testing.T) {
	const maxSize = goOnChunk + 491
	e := newFBSDKUploadEnv(t, maxSize, true)
	for _, tc := range []struct {
		folder, kind string
		n, want      int
	}{
		{"open", "image/png", maxSize + 1, 413}, {"small", "image/png", maxSize, 403}, {"images", "text/plain", maxSize, 403}, {"users/bob", "image/png", maxSize, 403},
	} {
		r := goOnStart(e, e.alias, tc.folder+"/"+fbSDKUploadID(), tc.n, tc.kind)
		if r.Code != tc.want || r.Header().Get(goOnHeader+"URL") != "" {
			t.Fatalf("%+v: HTTP %d %v", tc, r.Code, r.Header())
		}
	}
	// Reaching the limit is legal. Check the whole file again at the end.
	accepted := "images/" + fbSDKUploadID()
	full := fbSDKUploadRandBytes(maxSize)
	permitted := goOnAddress(t, goOnStart(e, e.alias, accepted, maxSize, "image/png"))
	goOnPiece(t, e, permitted, 0, full[:goOnChunk])
	goOnFinish(t, e, permitted, e.alias, accepted, "image/png", full, goOnChunk)
	goOnEvents(t, e, 1)
	e = newFBSDKUploadEnv(t, maxSize, true)
	name := "evidence/" + fbSDKUploadID() + ".png"
	path := goOnAddress(t, goOnStart(e, e.alias, name, maxSize, "image/png"))
	req := e.authz.last()
	if req.Action != "writeObject" || req.Resource.ID != name || req.Resource.Properties["size"] != int64(maxSize) || req.Resource.Properties["contentType"] != "image/png" {
		t.Fatalf("wrong proposed file at start: %+v", req)
	}
	goOnPiece(t, e, path, 0, fbSDKUploadRandBytes(goOnChunk))
	goOnEvents(t, e, 0)
	// This folder permits creates only. A one-shot upload wins the race.
	old := fbSDKUploadRandBytes(87)
	one := e.upload(e.alias, name, "Firebase "+e.alice, "{}", "image/png", old)
	prev := e.parseJSON(t, one, 200)
	r := goOnSend(e, path, "Firebase "+e.alice, "upload, finalize", goOnChunk, fbSDKUploadRandBytes(491))
	if r.Code != 403 {
		t.Fatalf("finalize after losing permission: %d", r.Code)
	}
	goOnEvents(t, e, 1)
	e.checkDownloadToken(t, e.alias, name, fmt.Sprint(prev["downloadTokens"]), "image/png", old)
}

func TestGoOnLargeUploadReplace(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	name := "open/pic-" + fbSDKUploadID()
	old := fbSDKUploadRandBytes(77)
	prev := e.parseJSON(t, e.upload(e.alias, name, "Firebase "+e.alice, "{}", "image/png", old), 200)
	data := fbSDKUploadRandBytes(goOnChunk + 359)
	path := goOnAddress(t, goOnStart(e, e.alias, name, len(data), "image/jpeg"))
	goOnPiece(t, e, path, 0, data[:goOnChunk])
	goOnEvents(t, e, 1)
	e.checkDownloadToken(t, e.alias, name, fmt.Sprint(prev["downloadTokens"]), "image/png", old)
	other := goOnAddress(t, goOnStart(e, e.alias, name, len(data), "image/jpeg"))
	if path == other {
		t.Fatal("two uploads have the same address")
	}
	goOnProgress(t, e, other, 0, "active")
	goOnProgress(t, e, path, goOnChunk, "active")
	goOnCancel(t, e, other)
	e.checkDownloadToken(t, e.alias, name, fmt.Sprint(prev["downloadTokens"]), "image/png", old)
	gen := goOnFinish(t, e, path, e.alias, name, "image/jpeg", data, goOnChunk)
	if gen == prev["generation"] {
		t.Fatal("replacement kept the old generation")
	}
	goOnEvents(t, e, 2)
}

func goOnCancel(t *testing.T, e *fbSDKUploadEnv, path string) {
	t.Helper()
	if r := goOnSend(e, path, "Firebase "+e.alice, "cancel", -1, nil); r.Code/100 != 2 {
		t.Fatalf("cancel: HTTP %d", r.Code)
	}
}

func goOnGone(t *testing.T, e *fbSDKUploadEnv, path string) {
	t.Helper()
	for _, cmd := range []string{"query", "upload, finalize"} {
		at, body := -1, []byte(nil)
		if cmd != "query" {
			at, body = goOnChunk, []byte("end")
		}
		r := goOnSend(e, path, "Firebase "+e.alice, cmd, at, body)
		status := r.Header().Get(goOnHeader + "Status")
		if cmd == "query" && (status == "cancelled" || status == "canceled") && r.Code/100 == 2 { //nolint:misspell // Accept both spellings on the wire.
			continue
		}
		if r.Code/100 != 4 {
			t.Fatalf("%s succeeded on a closed upload: %d %v", cmd, r.Code, r.Header())
		}
	}
	// The backing store may retain a tombstone, but not the uploaded piece.
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	var retained int
	for _, obj := range e.store.objs {
		retained += len(obj.data)
	}
	if retained >= goOnChunk {
		t.Errorf("%d bytes still stored after cancellation or expiration", retained)
	}
}

func TestGoOnLargeUploadOwnerAndCancel(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	name := "open/" + fbSDKUploadID()
	path := goOnAddress(t, goOnStart(e, e.alias, name, goOnChunk+3, "text/plain"))
	goOnPiece(t, e, path, 0, fbSDKUploadRandBytes(goOnChunk))
	for _, who := range []string{"Firebase " + e.bob, ""} {
		for _, cmd := range []string{"query", "cancel", "upload", "upload, finalize"} {
			at, body := -1, []byte(nil)
			if strings.HasPrefix(cmd, "upload") {
				at, body = goOnChunk, []byte("end")
			}
			if r := goOnSend(e, path, who, cmd, at, body); r.Code != 403 {
				t.Fatalf("different caller %s: HTTP %d", cmd, r.Code)
			}
			goOnProgress(t, e, path, goOnChunk, "active")
		}
	}
	goOnCancel(t, e, path)
	goOnGone(t, e, path)
	goOnHidden(t, e, e.alias, name)
	goOnEvents(t, e, 0)
}

// Avoid expiring the test user's one-hour JWT when advancing the clock.
type goOnReader struct{}

func (goOnReader) Verify(context.Context, string) (json.RawMessage, error) {
	return json.RawMessage(`{"sub":"alice","kind":"user"}`), nil
}

func TestGoOnLargeUploadExpiry(t *testing.T) {
	e := newFBSDKUploadEnv(t, 2<<20, true)
	e.api.Auth.Verifier = goOnReader{}
	synctest.Test(t, func(t *testing.T) {
		name := "open/" + fbSDKUploadID()
		path := goOnAddress(t, goOnStart(e, e.alias, name, goOnChunk+3, "text/plain"))
		goOnPiece(t, e, path, 0, fbSDKUploadRandBytes(goOnChunk))
		// A separate upload is still usable shortly before the cutoff.
		probe := goOnAddress(t, goOnStart(e, e.alias, "open/"+fbSDKUploadID(), goOnChunk+3, "text/plain"))
		goOnPiece(t, e, probe, 0, fbSDKUploadRandBytes(goOnChunk))
		time.Sleep(23 * time.Hour)
		goOnProgress(t, e, probe, goOnChunk, "active")
		goOnCancel(t, e, probe)
		time.Sleep(61 * time.Minute)
		goOnGone(t, e, path)
		goOnHidden(t, e, e.alias, name)
		goOnEvents(t, e, 0)
	})
}
