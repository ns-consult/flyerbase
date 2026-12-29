package hosting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fbInitRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func fbInitConfigJSON(t *testing.T, cfg map[string]string, wrapFirebase bool, rewrites []map[string]string) []byte {
	t.Helper()
	h := map[string]any{}
	if cfg != nil {
		h["firebaseConfig"] = cfg
	}
	if len(rewrites) > 0 {
		h["rewrites"] = rewrites
	}
	if wrapFirebase {
		h["public"] = "public"
		raw, err := json.Marshal(map[string]any{"hosting": h})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fbInitDeployWithConfig(t *testing.T, e Env, siteName string, files map[string]string, rawCfg []byte) string {
	t.Helper()
	dir := site(t, files)
	m, local, err := Scan(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawCfg) > 0 {
		c, err := ParseConfig(rawCfg)
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		m.Config = c
	}
	id, _, err := e.Upload(t.Context(), siteName, m, local)
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	return id
}

func fbInitWaitRelease(t *testing.T, srvURL, host, wantRel string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		res, _ := get(t, srvURL+"/", host, "")
		if res.Header.Get("X-Flyerbase-Release") == wantRel {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("server did not switch to release %s within 15s", wantRel)
}

func fbInitCheckNoStaleCache(t *testing.T, label, cc string) {
	t.Helper()
	low := strings.ToLower(cc)
	ok := strings.Contains(low, "no-cache") ||
		strings.Contains(low, "no-store") ||
		(strings.Contains(low, "max-age=0") && strings.Contains(low, "must-revalidate"))
	if !ok {
		t.Errorf("%s: Cache-Control %q allows caching without revalidating", label, cc)
	}
}

func fbInitCheckJSONResp(t *testing.T, label string, res *http.Response, body string, want map[string]string) {
	t.Helper()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, want 200 (body: %q)", label, res.StatusCode, body)
	}
	ct := strings.ToLower(res.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "application/json") {
		t.Errorf("%s: Content-Type = %q, want application/json", label, ct)
	}
	fbInitCheckNoStaleCache(t, label, res.Header.Get("Cache-Control"))
	var got map[string]string
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("%s: body is not JSON object: %v (%q)", label, err, body)
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s: got %v, want %v", label, got, want)
	}
}

func fbInitCheckJSResp(t *testing.T, label string, res *http.Response, body string, want map[string]string) {
	t.Helper()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, want 200 (body: %q)", label, res.StatusCode, body)
	}
	ct := strings.ToLower(res.Header.Get("Content-Type"))
	if !strings.HasPrefix(ct, "text/javascript") && !strings.HasPrefix(ct, "application/javascript") {
		t.Errorf("%s: Content-Type = %q, want javascript content type", label, ct)
	}
	fbInitCheckNoStaleCache(t, label, res.Header.Get("Cache-Control"))
	const call = "firebase.initializeApp("
	_, after, ok := strings.Cut(body, call)
	if !ok {
		t.Fatalf("%s: script does not call %s: %q", label, call, body)
	}
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(after)))
	var got map[string]string
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("%s: could not decode JSON argument to firebase.initializeApp: %v (%q)", label, err, body)
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s: initializeApp arg = %v, want %v", label, got, want)
	}
}

// TestFirebaseInitAddressesAndHeaders checks /__/firebase/init.json and
// /__/firebase/init.js with both standalone site configs and firebase.json
// (single-site and multi-site), including content types, cache-control,
// HEAD/POST handling, and SPA catch-all rewrites.
func TestFirebaseInitAddressesAndHeaders(t *testing.T) {
	cfg1 := map[string]string{
		"projectId":  fbInitRand("proj-"),
		"apiKey":     fbInitRand("key-"),
		"authDomain": fbInitRand("auth-") + ".example.test",
		"note":       `quote " and </script> safe`,
	}
	cfg2 := map[string]string{
		"projectId": fbInitRand("proj2-"),
		"apiKey":    fbInitRand("key2-"),
	}

	// Verify multi-site firebase.json parsing via ForSite.
	multiRaw, err := json.Marshal(map[string]any{
		"hosting": []map[string]any{
			{"site": "app-one", "public": "dist", "firebaseConfig": cfg1},
			{"site": "app-two", "public": "dist", "firebaseConfig": cfg2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	siteTwoRaw, err := ForSite(multiRaw, "app-two")
	if err != nil {
		t.Fatalf("ForSite(app-two): %v", err)
	}
	if _, err := ParseConfig(siteTwoRaw); err != nil {
		t.Fatalf("ParseConfig(app-two): %v", err)
	}

	e, _ := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	files := map[string]string{"index.html": "<h1>app</h1>"}
	rewrites := []map[string]string{{"source": "**", "destination": "/index.html"}}
	r1 := fbInitDeployWithConfig(t, e, "www", files, fbInitConfigJSON(t, cfg1, true, rewrites))
	r2 := fbInitDeployWithConfig(t, e, "docs", files, fbInitConfigJSON(t, cfg2, false, nil))
	if _, err := e.Release(ctx, "www", Live, r1, origin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(ctx, "docs", Live, r2, origin); err != nil {
		t.Fatal(err)
	}

	s := &Server{
		Env: e,
		Hosts: map[string]Target{
			"www.example.test":  {Site: "www", Channel: Live},
			"docs.example.test": {Site: "docs", Channel: Live},
		},
	}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()

	// Both sites serve their own init.json and init.js.
	for _, tc := range []struct {
		host string
		cfg  map[string]string
	}{
		{"www.example.test", cfg1},
		{"docs.example.test", cfg2},
	} {
		resJSON, bodyJSON := get(t, srv.URL+"/__/firebase/init.json", tc.host, "")
		fbInitCheckJSONResp(t, tc.host+" init.json", resJSON, bodyJSON, tc.cfg)

		resJS, bodyJS := get(t, srv.URL+"/__/firebase/init.js", tc.host, "")
		fbInitCheckJSResp(t, tc.host+" init.js", resJS, bodyJS, tc.cfg)
	}

	// HEAD returns 200 with empty body; POST returns 405.
	for _, p := range []string{"/__/firebase/init.json", "/__/firebase/init.js"} {
		reqH, _ := http.NewRequestWithContext(ctx, http.MethodHead, srv.URL+p, nil)
		reqH.Host = "www.example.test"
		resH, err := http.DefaultClient.Do(reqH)
		if err != nil {
			t.Fatal(err)
		}
		bH, _ := io.ReadAll(resH.Body)
		_ = resH.Body.Close()
		if resH.StatusCode != http.StatusOK || len(bH) != 0 {
			t.Errorf("HEAD %s: status=%d len=%d, want 200 len=0", p, resH.StatusCode, len(bH))
		}

		reqP, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+p, nil)
		reqP.Host = "www.example.test"
		resP, err := http.DefaultClient.Do(reqP)
		if err != nil {
			t.Fatal(err)
		}
		_ = resP.Body.Close()
		if resP.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status=%d, want 405", p, resP.StatusCode)
		}
	}

	// SPA rewrite still works for normal routes, while other /__/ paths stay 404.
	if res, body := get(t, srv.URL+"/dashboard/settings", "www.example.test", ""); res.StatusCode != http.StatusOK || body != "<h1>app</h1>" {
		t.Errorf("SPA rewrite /dashboard/settings: %d %q", res.StatusCode, body)
	}
	for _, other := range []string{"/__/firebase/other.js", "/__/auth/handler", "/__/firebase/init.js/extra", "/__/anything"} {
		if res, _ := get(t, srv.URL+other, "www.example.test", ""); res.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: got %d, want 404", other, res.StatusCode)
		}
	}
}

// TestFirebaseInitRollbackAndDryRun checks that firebaseConfig belongs to each
// release, rolls back with the channel, and is reported by Compare (-dry-run).
func TestFirebaseInitRollbackAndDryRun(t *testing.T) {
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg1 := map[string]string{"projectId": fbInitRand("p1-"), "apiKey": fbInitRand("k1-")}
	cfg2 := map[string]string{"projectId": fbInitRand("p2-"), "apiKey": fbInitRand("k2-")}
	files := map[string]string{"index.html": "<h1>same</h1>"}

	r1 := fbInitDeployWithConfig(t, e, "www", files, fbInitConfigJSON(t, cfg1, true, nil))
	if _, err := e.Release(ctx, "www", Live, r1, origin); err != nil {
		t.Fatal(err)
	}

	// Compare (-dry-run): identical config reports no changes; changed config reports firebaseConfig.
	sameDir := site(t, files)
	mSame, _, err := Scan(sameDir)
	if err != nil {
		t.Fatal(err)
	}
	mSame.Config, err = ParseConfig(fbInitConfigJSON(t, cfg1, true, nil))
	if err != nil {
		t.Fatal(err)
	}
	chSame, err := e.Compare(ctx, "www", Live, mSame)
	if err != nil {
		t.Fatalf("Compare(same): %v", err)
	}
	if !chSame.None() {
		t.Errorf("Compare(same): expected no changes, got %+v", chSame)
	}

	mDiff, _, err := Scan(sameDir)
	if err != nil {
		t.Fatal(err)
	}
	mDiff.Config, err = ParseConfig(fbInitConfigJSON(t, cfg2, true, nil))
	if err != nil {
		t.Fatal(err)
	}
	chDiff, err := e.Compare(ctx, "www", Live, mDiff)
	if err != nil {
		t.Fatalf("Compare(diff): %v", err)
	}
	if chDiff.None() || !slices.Contains(chDiff.Rules, "firebaseConfig") {
		t.Errorf("Compare(diff): Rules=%v, want firebaseConfig", chDiff.Rules)
	}

	// Start server and verify v1 -> v2 -> rollback to v1 -> remove -> rollback to v2.
	s := &Server{Env: e, Hosts: map[string]Target{"app.test": {Site: "www", Channel: Live}}}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()

	res, body := get(t, srv.URL+"/__/firebase/init.json", "app.test", "")
	fbInitCheckJSONResp(t, "r1 init.json", res, body, cfg1)

	r2 := fbInitDeployWithConfig(t, e, "www", files, fbInitConfigJSON(t, cfg2, true, nil))
	if _, err := e.Release(ctx, "www", Live, r2, origin); err != nil {
		t.Fatal(err)
	}
	fbInitWaitRelease(t, srv.URL, "app.test", r2)
	res, body = get(t, srv.URL+"/__/firebase/init.json", "app.test", "")
	fbInitCheckJSONResp(t, "r2 init.json", res, body, cfg2)
	res, body = get(t, srv.URL+"/__/firebase/init.js", "app.test", "")
	fbInitCheckJSResp(t, "r2 init.js", res, body, cfg2)

	// Rollback to r1 restores cfg1.
	if _, err := e.Rollback(ctx, "www", Live, "", origin); err != nil {
		t.Fatal(err)
	}
	fbInitWaitRelease(t, srv.URL, "app.test", r1)
	res, body = get(t, srv.URL+"/__/firebase/init.json", "app.test", "")
	fbInitCheckJSONResp(t, "rollback r1 init.json", res, body, cfg1)
	res, body = get(t, srv.URL+"/__/firebase/init.js", "app.test", "")
	fbInitCheckJSResp(t, "rollback r1 init.js", res, body, cfg1)

	// Removing firebaseConfig shows in Compare and makes both addresses 404.
	mNone, _, err := Scan(sameDir)
	if err != nil {
		t.Fatal(err)
	}
	chNone, err := e.Compare(ctx, "www", Live, mNone)
	if err != nil {
		t.Fatalf("Compare(removed): %v", err)
	}
	if chNone.None() || !slices.Contains(chNone.Rules, "firebaseConfig") {
		t.Errorf("Compare(removed): Rules=%v, want firebaseConfig", chNone.Rules)
	}
	r3 := fbInitDeployWithConfig(t, e, "www", files, nil)
	if _, err := e.Release(ctx, "www", Live, r3, origin); err != nil {
		t.Fatal(err)
	}
	fbInitWaitRelease(t, srv.URL, "app.test", r3)
	for _, p := range []string{"/__/firebase/init.json", "/__/firebase/init.js"} {
		if res, _ := get(t, srv.URL+p, "app.test", ""); res.StatusCode != http.StatusNotFound {
			t.Errorf("r3 (no firebaseConfig) %s: got %d, want 404", p, res.StatusCode)
		}
	}
}

// TestFirebaseInitLocalServe checks that hosting serve (NewLocal) serves
// /__/firebase/init.json and /__/firebase/init.js the same way as a deployed
// site, picks up edits, respects site files, and returns 404 for other /__/.
func TestFirebaseInitLocalServe(t *testing.T) {
	dir := site(t, map[string]string{"index.html": "<h1>local</h1>"})
	cfgPath := filepath.Join(t.TempDir(), "firebase.json")
	cfg1 := map[string]string{"projectId": fbInitRand("loc1-"), "apiKey": fbInitRand("lk1-")}
	cfg2 := map[string]string{"projectId": fbInitRand("loc2-"), "apiKey": fbInitRand("lk2-")}

	if err := os.WriteFile(cfgPath, fbInitConfigJSON(t, cfg1, true, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := NewLocal(dir, cfgPath)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv := httptest.NewServer(local)
	defer srv.Close()

	res, body := get(t, srv.URL+"/__/firebase/init.json", "", "")
	fbInitCheckJSONResp(t, "local v1 init.json", res, body, cfg1)
	res, body = get(t, srv.URL+"/__/firebase/init.js", "", "")
	fbInitCheckJSResp(t, "local v1 init.js", res, body, cfg1)

	if res, _ := get(t, srv.URL+"/__/firebase/other.js", "", ""); res.StatusCode != http.StatusNotFound {
		t.Errorf("local /__/firebase/other.js: got %d, want 404", res.StatusCode)
	}

	// Updating firebase.json on disk is reflected on the next request.
	if err := os.WriteFile(cfgPath, fbInitConfigJSON(t, cfg2, true, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	res, body = get(t, srv.URL+"/__/firebase/init.json", "", "")
	fbInitCheckJSONResp(t, "local v2 init.json", res, body, cfg2)
	res, body = get(t, srv.URL+"/__/firebase/init.js", "", "")
	fbInitCheckJSResp(t, "local v2 init.js", res, body, cfg2)

	// Site's own file at /__/firebase/init.json wins over generated JSON, while init.js stays generated.
	customJSON := `{"custom":"from-file"}`
	overridePath := filepath.Join(dir, "__", "firebase", "init.json")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, []byte(customJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	res, body = get(t, srv.URL+"/__/firebase/init.json", "", "")
	if res.StatusCode != http.StatusOK || body != customJSON {
		t.Errorf("local site override init.json: got %d %q, want 200 %q", res.StatusCode, body, customJSON)
	}
	res, body = get(t, srv.URL+"/__/firebase/init.js", "", "")
	fbInitCheckJSResp(t, "local init.js with init.json override", res, body, cfg2)
}

// TestFirebaseInitValidationAndPrecedence checks that non-string values in
// firebaseConfig are refused with the offending key named, that site files win
// at either address, and that everything else under /__/ stays 404.
func TestFirebaseInitValidationAndPrecedence(t *testing.T) {
	// Non-string values must be refused and name the offending key.
	for _, tc := range []struct {
		name string
		val  any
	}{
		{"number", 42},
		{"bool", true},
		{"null", nil},
		{"array", []string{"a"}},
		{"object", map[string]string{"a": "b"}},
	} {
		badKey := fbInitRand("badKey_")
		raw, err := json.Marshal(map[string]any{
			"hosting": map[string]any{
				"firebaseConfig": map[string]any{
					"projectId": "ok",
					badKey:      tc.val,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ParseConfig(raw)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), badKey) {
			t.Errorf("ParseConfig(%s value): got %v, want ErrInvalid naming %q", tc.name, err, badKey)
		}
		cfgPath := filepath.Join(t.TempDir(), "firebase.json")
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewLocal(site(t, map[string]string{"index.html": "hi"}), cfgPath); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), badKey) {
			t.Errorf("NewLocal(%s value): got %v, want ErrInvalid naming %q", tc.name, err, badKey)
		}
	}

	// Non-object firebaseConfig is also refused.
	for _, bad := range []string{`{"firebaseConfig":"nope"}`, `{"firebaseConfig":[1,2]}`, `{"firebaseConfig":123}`} {
		if _, err := ParseConfig([]byte(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseConfig(%s): got %v, want ErrInvalid", bad, err)
		}
	}

	// Deployed site with its own /__/firebase/init.js wins at init.js while init.json is generated.
	e, _ := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cfg := map[string]string{"projectId": fbInitRand("prec-"), "apiKey": fbInitRand("pk-")}
	customJS := "// custom site init.js\nwindow.customInit = true;\n"
	r1 := fbInitDeployWithConfig(t, e, "www", map[string]string{
		"index.html":          "<h1>hi</h1>",
		"__/firebase/init.js": customJS,
	}, fbInitConfigJSON(t, cfg, true, nil))
	if _, err := e.Release(ctx, "www", Live, r1, origin); err != nil {
		t.Fatal(err)
	}

	s := &Server{Env: e, Hosts: map[string]Target{"prec.test": {Site: "www", Channel: Live}}}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	defer srv.Close()

	resJS, bodyJS := get(t, srv.URL+"/__/firebase/init.js", "prec.test", "")
	if resJS.StatusCode != http.StatusOK || bodyJS != customJS {
		t.Errorf("site override init.js: got %d %q, want 200 %q", resJS.StatusCode, bodyJS, customJS)
	}
	resJSON, bodyJSON := get(t, srv.URL+"/__/firebase/init.json", "prec.test", "")
	fbInitCheckJSONResp(t, "generated init.json beside site init.js", resJSON, bodyJSON, cfg)
}

// TestFirebaseInitUnchanged checks that sites without firebaseConfig keep
// serving files, rewrites, and 404s for /__/ as they do today.
func TestFirebaseInitUnchanged(t *testing.T) {
	dir := site(t, map[string]string{"index.html": "<h1>plain</h1>", "app.css": "body{}"})
	cfgPath := filepath.Join(t.TempDir(), "firebase.json")
	if err := os.WriteFile(cfgPath, []byte(`{"hosting":{"public":"public"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := NewLocal(dir, cfgPath)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv := httptest.NewServer(local)
	defer srv.Close()

	if res, body := get(t, srv.URL+"/", "", ""); res.StatusCode != http.StatusOK || body != "<h1>plain</h1>" {
		t.Errorf("GET /: %d %q", res.StatusCode, body)
	}
	for _, p := range []string{"/__/firebase/init.json", "/__/firebase/init.js", "/__/other"} {
		if res, _ := get(t, srv.URL+p, "", ""); res.StatusCode != http.StatusNotFound {
			t.Errorf("without firebaseConfig GET %s: got %d, want 404", p, res.StatusCode)
		}
	}
}

// TestFirebaseInitDemo prints what a site serves at /__/firebase/init.json,
// /__/firebase/init.js, and /__/other when firebaseConfig is set.
func TestFirebaseInitDemo(t *testing.T) {
	cfg := map[string]string{
		"projectId": "demo-app",
		"apiKey":    "demo-public-key",
	}
	dir := site(t, map[string]string{"index.html": "<h1>demo</h1>"})
	cfgPath := filepath.Join(t.TempDir(), "firebase.json")
	if err := os.WriteFile(cfgPath, fbInitConfigJSON(t, cfg, true, nil), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := NewLocal(dir, cfgPath)
	if err != nil {
		fmt.Printf("NewLocal error: %v\n", err)
		t.Fatalf("NewLocal failed: %v", err)
	}
	srv := httptest.NewServer(local)
	defer srv.Close()

	resJSON, bodyJSON := get(t, srv.URL+"/__/firebase/init.json", "", "")
	fmt.Printf("GET /__/firebase/init.json -> %d (%s, Cache-Control: %s)\n%s\n",
		resJSON.StatusCode, resJSON.Header.Get("Content-Type"), resJSON.Header.Get("Cache-Control"), strings.TrimSpace(bodyJSON))

	resJS, bodyJS := get(t, srv.URL+"/__/firebase/init.js", "", "")
	fmt.Printf("GET /__/firebase/init.js -> %d (%s, Cache-Control: %s)\n%s\n",
		resJS.StatusCode, resJS.Header.Get("Content-Type"), resJS.Header.Get("Cache-Control"), strings.TrimSpace(bodyJS))

	resOther, _ := get(t, srv.URL+"/__/other", "", "")
	fmt.Printf("GET /__/other -> %d\n", resOther.StatusCode)

	fbInitCheckJSONResp(t, "demo init.json", resJSON, bodyJSON, cfg)
	fbInitCheckJSResp(t, "demo init.js", resJS, bodyJS, cfg)
	if resOther.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /__/other: got %d, want 404", resOther.StatusCode)
	}
}
