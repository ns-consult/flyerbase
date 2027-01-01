package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/subject"
)

func goOnBrowserHeader(t *testing.T, h http.Header, key, value string) {
	t.Helper()
	for part := range strings.SplitSeq(strings.Join(h.Values(key), ","), ",") {
		if strings.EqualFold(strings.TrimSpace(part), value) {
			return
		}
	}
	t.Fatalf("browser cannot use %s: %s = %q", value, key, h.Values(key))
}

func TestGoOnLargeUploadReplicas(t *testing.T) {
	first := fbSDKUploadCmdStart(t, 2<<20, true)
	second := first.replica()
	name := "users/ann/recording " + fbSDKUploadCmdID() + ".bin"
	obj := "/v0/b/" + first.alias + "/o"
	target := obj + "?name=" + fbSDKUploadCmdEscape(name)
	const chunk = 256 << 10
	data := bytes.Repeat([]byte(fbSDKUploadCmdID()), chunk/5+23)
	const head = "X-Goog-Upload-"
	preflight := func(w *fbSDKUploadCmdEnvWorld, path string, headers ...string) {
		t.Helper()
		r := w.do(t, "OPTIONS", path, "", nil, map[string]string{"Origin": w.origin, "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": strings.ToLower(strings.Join(headers, ", "))})
		if r.code/100 != 2 || r.h.Get("Access-Control-Allow-Origin") != w.origin {
			t.Fatalf("preflight: %d %v", r.code, r.h)
		}
		goOnBrowserHeader(t, r.h, "Access-Control-Allow-Methods", "POST")
		for _, h := range headers {
			goOnBrowserHeader(t, r.h, "Access-Control-Allow-Headers", h)
		}
	}
	send := func(w *fbSDKUploadCmdEnvWorld, path string, b []byte, headers map[string]string, status string, expose ...string) fbSDKUploadCmdReply {
		t.Helper()
		headers["Origin"] = w.origin
		r := w.do(t, "POST", path, "Firebase "+w.ann, b, headers)
		if r.code != 200 || r.h.Get("Access-Control-Allow-Origin") != w.origin || r.h.Get(head+"Status") != status {
			t.Fatalf("%s: HTTP %d %v %.250s", headers[head+"Command"], r.code, r.h, r.data)
		}
		for _, key := range append(expose, "Status") {
			goOnBrowserHeader(t, r.h, "Access-Control-Expose-Headers", head+key)
		}
		return r
	}
	preflight(first, target, "Authorization", "Content-Type", head+"Protocol", head+"Command", head+"Header-Content-Length", head+"Header-Content-Type")
	start := send(first, target, []byte(`{"contentType":"application/octet-stream"}`), map[string]string{
		"Content-Type": "application/json", head + "Protocol": "resumable", head + "Command": "start", head + "Header-Content-Length": strconv.Itoa(len(data)), head + "Header-Content-Type": "application/octet-stream",
	}, "active", "URL")
	addr, err := url.Parse(start.h.Get(head + "URL"))
	if err != nil || addr.Scheme+"://"+addr.Host != first.base {
		t.Fatalf("invalid upload URL %q", start.h.Get(head+"URL"))
	}
	path := addr.RequestURI()
	preflight(second, path, "Authorization", head+"Command", head+"Offset")
	send(second, path, data[:chunk], map[string]string{head + "Command": "upload", head + "Offset": "0"}, "active")
	q := send(first, path, nil, map[string]string{head + "Command": "query"}, "active", "Size-Received")
	if q.h.Get(head+"Size-Received") != strconv.Itoa(chunk) {
		t.Fatalf("first replica forgot the second replica's progress: %v", q.h)
	}
	send(first, path, data[chunk:2*chunk], map[string]string{head + "Command": "upload", head + "Offset": strconv.Itoa(chunk)}, "active")
	// A process started after both chunks must also be able to finish.
	fresh := first.replica()
	// A short last piece through the S3 client must leave the valid prefix intact.
	short := fresh.do(t, "POST", path, "Firebase "+fresh.ann, data[2*chunk:len(data)-1], map[string]string{
		"Origin": fresh.origin, head + "Command": "upload, finalize", head + "Offset": strconv.Itoa(2 * chunk),
	})
	if short.code != 400 {
		t.Fatalf("short final piece: HTTP %d, want 400", short.code)
	}
	progress := send(second, path, nil, map[string]string{head + "Command": "query"}, "active", "Size-Received")
	if progress.h.Get(head+"Size-Received") != strconv.Itoa(2*chunk) {
		t.Fatal("a rejected piece changed progress")
	}
	var generation string
	for _, w := range []*fbSDKUploadCmdEnvWorld{fresh, second} {
		r := send(w, path, data[2*chunk:], map[string]string{head + "Command": "upload, finalize", head + "Offset": strconv.Itoa(2 * chunk)}, "final")
		var meta struct{ Name, Generation, Size string }
		if json.Unmarshal(r.data, &meta) != nil || meta.Name != name || meta.Size != strconv.Itoa(len(data)) || meta.Generation == "" {
			t.Fatalf("final metadata: %.300s", r.data)
		}
		if generation != "" && generation != meta.Generation {
			t.Fatal("another replica published a second generation")
		}
		generation = meta.Generation
	}
	q = send(first, path, nil, map[string]string{head + "Command": "query"}, "final", "Size-Received")
	if q.h.Get(head+"Size-Received") != strconv.Itoa(len(data)) {
		t.Fatalf("final progress: %v", q.h)
	}
	get := second.do(t, "GET", obj+"/"+fbSDKUploadCmdEscape(name)+"?alt=media", "Firebase "+second.ann, nil, nil)
	if get.code != 200 || !bytes.Equal(get.data, data) {
		t.Fatalf("download: HTTP %d, %d bytes", get.code, len(get.data))
	}
	stream, err := first.js.Stream(t.Context(), subject.EnvStream("demo", "dev", "STORAGE"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("got %d storage events after retry, want one", info.State.Msgs)
	}
}
