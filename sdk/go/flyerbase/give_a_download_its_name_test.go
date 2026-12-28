package flyerbase_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

func giveADownloadItsNameSDKWord() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return string(b)
}

func giveADownloadItsNameSDKEncode(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func giveADownloadItsNameSDKHMAC(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(msg)
	return m.Sum(nil)
}

func giveADownloadItsNameSDKVerifySigV4(r *http.Request, accessKey, secretKey, region string) bool {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return false
	}
	sig, amzDate, cred, signedHdrs := q.Get("X-Amz-Signature"), q.Get("X-Amz-Date"), q.Get("X-Amz-Credential"), q.Get("X-Amz-SignedHeaders")
	credParts := strings.Split(cred, "/")
	if sig == "" || len(amzDate) < 8 || signedHdrs == "" || len(credParts) != 5 || credParts[0] != accessKey || credParts[2] != region || credParts[3] != "s3" || credParts[4] != "aws4_request" {
		return false
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		ek := giveADownloadItsNameSDKEncode(k)
		for _, v := range vals {
			pairs = append(pairs, kv{ek, giveADownloadItsNameSDKEncode(v)})
		}
	}
	slices.SortFunc(pairs, func(a, b kv) int {
		if a.k != b.k {
			return strings.Compare(a.k, b.k)
		}
		return strings.Compare(a.v, b.v)
	})
	var cq strings.Builder
	for i, p := range pairs {
		if i > 0 {
			cq.WriteByte('&')
		}
		cq.WriteString(p.k)
		cq.WriteByte('=')
		cq.WriteString(p.v)
	}
	var ch strings.Builder
	for name := range strings.SplitSeq(signedHdrs, ";") {
		val := strings.Join(r.Header.Values(name), ",")
		if name == "host" {
			val = r.Host
		}
		ch.WriteString(name + ":" + strings.TrimSpace(val) + "\n")
	}
	canon := strings.Join([]string{r.Method, r.URL.EscapedPath(), cq.String(), ch.String(), signedHdrs, "UNSIGNED-PAYLOAD"}, "\n")
	canonHash := sha256.Sum256([]byte(canon))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, strings.Join(credParts[1:], "/"), hex.EncodeToString(canonHash[:])}, "\n")
	kDate := giveADownloadItsNameSDKHMAC([]byte("AWS4"+secretKey), []byte(credParts[1]))
	kRegion := giveADownloadItsNameSDKHMAC(kDate, []byte(region))
	kService := giveADownloadItsNameSDKHMAC(kRegion, []byte("s3"))
	kSigning := giveADownloadItsNameSDKHMAC(kService, []byte("aws4_request"))
	want := hex.EncodeToString(giveADownloadItsNameSDKHMAC(kSigning, []byte(toSign)))
	return hmac.Equal([]byte(sig), []byte(want))
}

func giveADownloadItsNameSDKServer(t *testing.T, objs map[string][]byte) (string, func(bool)) {
	t.Helper()
	const ak, sk, reg, bucket = "sdk-ak", "sdk-sk", "us-east-1", "fb-sdk-bucket"
	var mu sync.Mutex
	failHead := false
	s3srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, ok := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		fh := failHead
		body, exists := objs[key]
		mu.Unlock()
		if r.Method == http.MethodHead {
			if fh {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodGet {
			if !giveADownloadItsNameSDKVerifySigV4(r, ak, sk, reg) {
				http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
				return
			}
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if disp := r.URL.Query().Get("response-content-disposition"); disp != "" {
				w.Header().Set("Content-Disposition", disp)
			}
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	t.Cleanup(s3srv.Close)

	blobs := storage.NewS3(storage.S3Config{Endpoint: s3srv.URL, Region: reg, Bucket: bucket, AccessKey: ak, SecretKey: sk})
	rs, err := rules.LoadDir("../../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	rsrv := httptest.NewServer(rules.Handler(rules.New(rs)))
	t.Cleanup(rsrv.Close)

	api := &storage.API{
		Blobs: blobs, Rules: &rules.Client{BaseURL: rsrv.URL},
		Auth: caller.Authenticator{Verifier: bareTokens{}}, Project: "demo", Env: "dev", Source: "//test/sdk",
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return srv.URL, func(v bool) {
		mu.Lock()
		failHead = v
		mu.Unlock()
	}
}

func giveADownloadItsNameSDKCheckDisp(t *testing.T, disp, want string) {
	t.Helper()
	if disp == "" {
		t.Fatalf("missing Content-Disposition, want %q", want)
	}
	for i := range len(disp) {
		if disp[i] < 0x20 || disp[i] > 0x7e {
			t.Errorf("Content-Disposition %q has non-ASCII/control byte 0x%02x", disp, disp[i])
			break
		}
	}
	mt, params, err := mime.ParseMediaType(disp)
	if err != nil || mt != "attachment" || params["filename"] != want {
		t.Errorf("Content-Disposition %q -> mt=%q filename=%q err=%v, want attachment %q", disp, mt, params["filename"], err, want)
	}
}

// TestGiveADownloadItsNameSDK verifies obj.URL(ctx, flyerbase.SaveAs(...))
// end-to-end against the Storage API and that obj.URL(ctx) stays as before.
func TestGiveADownloadItsNameSDK(t *testing.T) {
	body := []byte("pdf-bytes-" + giveADownloadItsNameSDKWord())
	apiURL, _ := giveADownloadItsNameSDKServer(t, map[string][]byte{
		"uploads/users/alice/8f3a.pdf": body,
	})
	ctx := t.Context()
	alice := flyerbase.New("http://data.invalid", token("alice"), flyerbase.WithStorageURL(apiURL))
	obj := alice.Bucket("uploads").Object("users/alice/8f3a.pdf")

	// URL(ctx) without SaveAs stays unchanged.
	plainURL, exp, err := obj.URL(ctx)
	if err != nil || plainURL == "" || time.Until(exp) < 5*time.Minute {
		t.Fatalf("plain URL: %q %v %v", plainURL, exp, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, plainURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) || resp.Header.Get("Content-Disposition") != "" {
		t.Fatalf("plain download: %d disp=%q len=%d", resp.StatusCode, resp.Header.Get("Content-Disposition"), len(got))
	}

	// Download(ctx) still works.
	rc, err := obj.Download(ctx)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	dlBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(dlBytes, body) {
		t.Fatalf("Download bytes mismatch")
	}

	// URL(ctx, flyerbase.SaveAs(...)) with plain and odd names.
	sfx := giveADownloadItsNameSDKWord()
	for _, wantName := range []string{
		"Invoice May " + sfx + ".pdf",
		`say "hi" ` + sfx + `.pdf`,
		"Rechnung März " + sfx + ".pdf",
		"請求書-" + sfx + ".pdf",
		"a+b&c%20-" + sfx + ".pdf",
	} {
		u, exp, err := obj.URL(ctx, flyerbase.SaveAs(wantName))
		if err != nil || u == "" || time.Until(exp) < 5*time.Minute {
			t.Fatalf("SaveAs(%q): %q %v %v", wantName, u, exp, err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
			t.Fatalf("fetch SaveAs(%q): %d %q", wantName, resp.StatusCode, got)
		}
		giveADownloadItsNameSDKCheckDisp(t, resp.Header.Get("Content-Disposition"), wantName)
	}
}

// TestGiveADownloadItsNameSDKErrors checks that invalid names, denials,
// missing objects, and server errors return errors from obj.URL(..., SaveAs).
func TestGiveADownloadItsNameSDKErrors(t *testing.T) {
	apiURL, setFail := giveADownloadItsNameSDKServer(t, map[string][]byte{
		"uploads/users/alice/doc.pdf": []byte("ok"),
	})
	ctx := t.Context()
	alice := flyerbase.New("http://data.invalid", token("alice"), flyerbase.WithStorageURL(apiURL))
	bob := flyerbase.New("http://data.invalid", token("bob"), flyerbase.WithStorageURL(apiURL))

	for _, bad := range []string{"a/b.pdf", `a\b.pdf`, ".", "..", "a\nb.pdf", strings.Repeat("x", 256)} {
		if _, _, err := alice.Bucket("uploads").Object("users/alice/doc.pdf").URL(ctx, flyerbase.SaveAs(bad)); err == nil {
			t.Errorf("SaveAs(%q): expected error, got nil", bad)
		}
	}
	if _, _, err := bob.Bucket("uploads").Object("users/alice/doc.pdf").URL(ctx, flyerbase.SaveAs("Bill.pdf")); !errors.Is(err, flyerbase.ErrPermissionDenied) {
		t.Errorf("bob SaveAs: got %v, want ErrPermissionDenied", err)
	}
	if _, _, err := alice.Bucket("uploads").Object("users/alice/missing.pdf").URL(ctx, flyerbase.SaveAs("Bill.pdf")); !errors.Is(err, flyerbase.ErrNotFound) {
		t.Errorf("missing SaveAs: got %v, want ErrNotFound", err)
	}
	setFail(true)
	defer setFail(false)
	var apiErr *flyerbase.Error
	if _, _, err := alice.Bucket("uploads").Object("users/alice/doc.pdf").URL(ctx, flyerbase.SaveAs("Bill.pdf")); !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Errorf("server error SaveAs: got %v, want 500 *flyerbase.Error", err)
	}
}

// TestGiveADownloadItsNameSDKRequest checks the exact HTTP query sent by
// obj.URL with and without SaveAs.
func TestGiveADownloadItsNameSDKRequest(t *testing.T) {
	var mu sync.Mutex
	var gotQueries []string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQueries = append(gotQueries, r.URL.RawQuery)
		gotAuth = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"url":       "https://files.example.test/signed",
			"expiresAt": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	ctx := t.Context()
	c := flyerbase.New("http://data.invalid", flyerbase.StaticToken("tok-123"), flyerbase.WithStorageURL(srv.URL))
	obj := c.Bucket("uploads").Object("users/alice/8f3a.pdf")

	if _, _, err := obj.URL(ctx); err != nil {
		t.Fatal(err)
	}
	wantName := "Invoice May & June+1 " + giveADownloadItsNameSDKWord() + ".pdf"
	if _, _, err := obj.URL(ctx, flyerbase.SaveAs(wantName)); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer tok-123" {
		t.Errorf("Authorization %q, want Bearer tok-123", gotAuth)
	}
	if len(gotQueries) != 2 {
		t.Fatalf("got %d requests, want 2", len(gotQueries))
	}
	q0, err := url.ParseQuery(gotQueries[0])
	if err != nil || q0.Get("alt") != "url" || q0.Has("download") {
		t.Errorf("plain URL query %q: want alt=url without download", gotQueries[0])
	}
	q1, err := url.ParseQuery(gotQueries[1])
	if err != nil || q1.Get("alt") != "url" || q1.Get("download") != wantName {
		t.Errorf("SaveAs query %q: want alt=url and download=%q", gotQueries[1], wantName)
	}
}
