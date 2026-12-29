package hosting

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

var fbInitPaths = []string{"/__/firebase/init.json", "/__/firebase/init.js"}

// fbInitSettings are settings with names that nobody can know beforehand
// beside the usual ones, and with values that a script has to write with care.
func fbInitSettings() map[string]string {
	cfg := map[string]string{
		"projectId":              fbInitRand("proj-"),
		"apiKey":                 fbInitRand("key-"),
		"appId":                  "1:" + fbInitRand("") + ":web:" + fbInitRand("a"),
		"databaseURL":            "https://" + fbInitRand("db-") + ".example.test/?a=1&b=<2>",
		"measurementId":          "",
		fbInitRand("extra"):      fbInitRand("more-"),
		fbInitRand("key with "):  "it's /* no */ // comment); firebase.initializeApp({",
		fbInitRand("schlüssel-"): "\u2028 line\nbreak \\ \" ` ${x} </script> 🔥",
	}
	return cfg
}

// fbInitCode is a script without its comments, and with the contents of its
// texts blanked out. Offsets stay as they are.
func fbInitCode(script string) string {
	code := []byte(script)
	blank := func(from, to int) {
		for i := from; i < to && i < len(code); i++ {
			if code[i] != '\n' {
				code[i] = ' '
			}
		}
	}
	for i := 0; i < len(script); i++ {
		switch rest := script[i:]; {
		case strings.HasPrefix(rest, "//"):
			n := strings.IndexAny(rest, "\n\r")
			if n < 0 {
				n = len(rest)
			}
			blank(i, i+n)
			i += n - 1
		case strings.HasPrefix(rest, "/*"):
			n := strings.Index(rest[2:], "*/")
			if n < 0 {
				n = len(rest)
			} else {
				n += 4
			}
			blank(i, i+n)
			i += n - 1
		case rest[0] == '"' || rest[0] == '\'' || rest[0] == '`':
			end := i + 1
			for end < len(script) && script[end] != rest[0] {
				if script[end] == '\\' {
					end++
				}
				end++
			}
			blank(i+1, end)
			i = end
		}
	}
	return string(code)
}

// fbInitCheckScript wants a script that a browser runs to its end and that
// calls firebase.initializeApp once, as a statement of its own.
func fbInitCheckScript(t *testing.T, label, script string, want map[string]string) {
	t.Helper()
	code := fbInitCode(script)
	var open []byte
	depth := make([]int, len(code))
	for i := range len(code) {
		depth[i] = len(open)
		switch c := code[i]; c {
		case '(', '[', '{':
			open = append(open, c)
		case ')', ']', '}':
			if len(open) == 0 || strings.IndexByte("([{", open[len(open)-1]) != strings.IndexByte(")]}", c) {
				t.Errorf("%s: a %q too many: %q", label, c, script)
				return
			}
			open = open[:len(open)-1]
		}
	}
	if len(open) > 0 {
		t.Errorf("%s: the script ends before %q is closed: %q", label, open, script)
		return
	}
	calls := regexp.MustCompile(`\bfirebase\s*\.\s*initializeApp\s*\(`).FindAllStringIndex(code, -1)
	if len(calls) != 1 {
		t.Errorf("%s: %d calls of firebase.initializeApp that a browser would run, want 1: %q", label, len(calls), script)
		return
	}
	from, arg := calls[0][0], calls[0][1]
	if before := strings.TrimSpace(code[:from]); depth[from] != 0 || before != "" && !strings.HasSuffix(before, ";") && !strings.HasSuffix(before, "}") {
		t.Errorf("%s: firebase.initializeApp isn't called at the top level of the script: %q", label, script)
	}
	dec := json.NewDecoder(strings.NewReader(script[arg:]))
	var got map[string]string
	if err := dec.Decode(&got); err != nil {
		t.Errorf("%s: what firebase.initializeApp gets isn't the object: %v: %q", label, err, script)
		return
	}
	if after := strings.TrimSpace(code[arg+int(dec.InputOffset()):]); !strings.HasPrefix(after, ")") {
		t.Errorf("%s: after the settings comes %q, want the end of the call", label, after)
	}
	if got == nil || !maps.Equal(got, want) {
		t.Errorf("%s: firebase.initializeApp gets %q, want %q", label, got, want)
	}
}

func fbInitDo(t *testing.T, method, url, host string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	maps.Copy(req.Header, header)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

// fbInitCheckBoth asks for both addresses and wants all of want there.
func fbInitCheckBoth(t *testing.T, label, srvURL, host string, want map[string]string) {
	t.Helper()
	for _, p := range fbInitPaths {
		for _, query := range []string{"", "?useEmulator=true"} {
			at := label + " " + p + query
			res, body := fbInitDo(t, http.MethodGet, srvURL+p+query, host, nil)
			if p == "/__/firebase/init.json" {
				fbInitCheckJSONResp(t, at, res, body, want)
				if !strings.HasPrefix(strings.TrimSpace(body), "{") {
					t.Errorf("%s: %q is no object", at, body)
				}
			} else {
				fbInitCheckJSResp(t, at, res, body, want)
				fbInitCheckScript(t, at, body, want)
			}
			head, none := fbInitDo(t, http.MethodHead, srvURL+p+query, host, nil)
			if head.StatusCode != http.StatusOK || none != "" {
				t.Errorf("HEAD %s: %d %q", at, head.StatusCode, none)
			}
			for _, h := range []string{"Content-Type", "Cache-Control"} {
				if got := head.Header.Get(h); got != res.Header.Get(h) {
					t.Errorf("HEAD %s: %s is %q, and a GET says %q", at, h, got, res.Header.Get(h))
				}
			}
		}
	}
}

func fbInitServer(t *testing.T, e Env, hosts map[string]Target) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	s := &Server{Env: e, Hosts: hosts}
	go func() { _ = s.Run(ctx) }()
	select {
	case <-s.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("server never caught up")
	}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	return srv.URL
}

func fbInitJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fbInitLocalSite(t *testing.T, files map[string]string, config []byte, name string) (string, error) {
	t.Helper()
	at := filepath.Join(t.TempDir(), "firebase.json")
	if err := os.WriteFile(at, config, 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := NewLocalSite(site(t, files), at, name)
	if err != nil {
		return "", err
	}
	srv := httptest.NewServer(local)
	t.Cleanup(srv.Close)
	return srv.URL, nil
}

// TestFirebaseInitEverySettingOfEachSite picks sites from one firebase.json, as
// a deploy and hosting serve do, and wants all settings of each, whatever they
// are called and whatever is in them, also none at all.
func TestFirebaseInitEverySettingOfEachSite(t *testing.T) {
	want := map[string]map[string]string{
		fbInitRand("one-"):   fbInitSettings(),
		fbInitRand("two-"):   fbInitSettings(),
		fbInitRand("empty-"): {},
	}
	var list []map[string]any
	for name, cfg := range want {
		list = append(list, map[string]any{"site": name, "public": "dist", "ignore": []string{"**/.*"}, "firebaseConfig": cfg,
			"rewrites": []map[string]string{{"source": "**", "destination": "/index.html"}}})
	}
	rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
	raw := fbInitJSON(t, map[string]any{"hosting": list})
	files := map[string]string{"index.html": "<h1>app</h1>"}

	e, _ := setup(t)
	hosts := map[string]Target{}
	for name := range want {
		one, err := ForSite(raw, name)
		if err != nil {
			t.Fatal(err)
		}
		id := fbInitDeployWithConfig(t, e, name, files, one)
		if _, err := e.Release(t.Context(), name, Live, id, origin); err != nil {
			t.Fatal(err)
		}
		hosts[name+".example.test"] = Target{Site: name, Channel: Live}
	}
	hosted := fbInitServer(t, e, hosts)
	for name, cfg := range want {
		fbInitCheckBoth(t, "deployed "+name, hosted, name+".example.test", cfg)
		local, err := fbInitLocalSite(t, files, raw, name)
		if err != nil {
			t.Fatal(err)
		}
		fbInitCheckBoth(t, "local "+name, local, "", cfg)
	}
}

// TestFirebaseInitBesideFunctionsAndFiles has a rewrite of everything to a
// function, a setting for slashes, and files of the site at the addresses.
func TestFirebaseInitBesideFunctionsAndFiles(t *testing.T) {
	for _, slash := range []any{nil, true, false} {
		cfg := fbInitSettings()
		h := map[string]any{"firebaseConfig": cfg, "rewrites": []map[string]string{{"source": "**", "function": "app"}}}
		if slash != nil {
			h["trailingSlash"] = slash
		}
		files := map[string]string{"index.html": "<h1>app</h1>", "404.html": "<h1>lost</h1>"}
		url, err := fbInitLocalSite(t, files, fbInitJSON(t, map[string]any{"hosting": h}), "")
		if err != nil {
			t.Fatal(err)
		}
		fbInitCheckBoth(t, "beside a function", url, "", cfg)
		for _, p := range fbInitPaths {
			for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				if res, _ := fbInitDo(t, m, url+p, "", nil); res.StatusCode != http.StatusMethodNotAllowed {
					t.Errorf("%s %s beside a function: %d, want 405", m, p, res.StatusCode)
				}
			}
		}
		for _, p := range []string{"/__/firebase/" + fbInitRand("x") + ".js", "/__/" + fbInitRand("x"), "/__/firebase/init", "/__/firebase/init.json.js"} {
			if res, _ := fbInitDo(t, http.MethodGet, url+p, "", nil); res.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s beside a function: %d, want 404", p, res.StatusCode)
			}
		}
		if res, _ := fbInitDo(t, http.MethodGet, url+"/"+fbInitRand("page"), "", nil); res.StatusCode != http.StatusBadGateway {
			t.Errorf("another address goes to the function no more: %d", res.StatusCode)
		}
	}

	// A file of the site wins at either address, deployed and on one's own
	// computer, and the other address stays as it was.
	e, _ := setup(t)
	hosts, own := map[string]Target{}, map[string]string{}
	cfg := fbInitSettings()
	raw := fbInitConfigJSON(t, cfg, true, []map[string]string{{"source": "**", "destination": "/index.html"}})
	for _, p := range fbInitPaths {
		name := fbInitRand("own-")
		own[p] = `{"own": "` + name + `"}`
		files := map[string]string{"index.html": "<h1>app</h1>", strings.TrimPrefix(p, "/"): own[p]}
		id := fbInitDeployWithConfig(t, e, name, files, raw)
		if _, err := e.Release(t.Context(), name, Live, id, origin); err != nil {
			t.Fatal(err)
		}
		hosts[strings.TrimPrefix(p, "/__/firebase/")+".example.test"] = Target{Site: name, Channel: Live}
	}
	hosted := fbInitServer(t, e, hosts)
	for _, p := range fbInitPaths {
		local, err := fbInitLocalSite(t, map[string]string{"index.html": "<h1>app</h1>", strings.TrimPrefix(p, "/"): own[p]}, raw, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, srv := range []struct{ url, host string }{{hosted, strings.TrimPrefix(p, "/__/firebase/") + ".example.test"}, {local, ""}} {
			if res, body := fbInitDo(t, http.MethodGet, srv.url+p, srv.host, nil); res.StatusCode != http.StatusOK || body != own[p] {
				t.Errorf("the site's own file at %s (host %q): %d %q", p, srv.host, res.StatusCode, body)
			}
			other := fbInitPaths[1-slices.Index(fbInitPaths, p)]
			res, body := fbInitDo(t, http.MethodGet, srv.url+other, srv.host, nil)
			if other == "/__/firebase/init.json" {
				fbInitCheckJSONResp(t, other, res, body, cfg)
			} else {
				fbInitCheckJSResp(t, other, res, body, cfg)
				fbInitCheckScript(t, other, body, cfg)
			}
		}
	}
}

// TestFirebaseInitDryRunSeesEachSetting changes one thing at a time.
func TestFirebaseInitDryRunSeesEachSetting(t *testing.T) {
	e, _ := setup(t)
	files := map[string]string{"index.html": "<h1>same</h1>"}
	base := fbInitSettings()
	const url = "https://example.test"
	base["note"] = url
	with := func(change func(map[string]string)) map[string]string {
		c := maps.Clone(base)
		change(c)
		return c
	}
	ask := func(name string, raw []byte) *Changes {
		t.Helper()
		m, _, err := Scan(site(t, files))
		if err != nil {
			t.Fatal(err)
		}
		if m.Config, err = ParseConfig(raw); err != nil {
			t.Fatal(err)
		}
		c, err := e.Compare(t.Context(), name, Live, m)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	id := fbInitDeployWithConfig(t, e, "www", files, fbInitConfigJSON(t, base, true, nil))
	if _, err := e.Release(t.Context(), "www", Live, id, origin); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]map[string]string{
		"another apiKey":                with(func(c map[string]string) { c["apiKey"] = fbInitRand("rotated-") }),
		"another projectId":             with(func(c map[string]string) { c["projectId"] = fbInitRand("moved-") }),
		"a new setting":                 with(func(c map[string]string) { c[fbInitRand("new")] = "on" }),
		"a new setting that is no text": with(func(c map[string]string) { c[fbInitRand("new")] = "" }),
		"one setting less":              with(func(c map[string]string) { delete(c, "measurementId") }),
		"other case":                    with(func(c map[string]string) { c["note"] = strings.ToUpper(url) }),
		"a space more":                  with(func(c map[string]string) { c["note"] += " " }),
		"no setting left":               {},
	} {
		if c := ask("www", fbInitConfigJSON(t, cfg, true, nil)); c.None() || !slices.Equal(c.Rules, []string{"firebaseConfig"}) {
			t.Errorf("%s: the dry run says that %q change, want firebaseConfig", name, c.Rules)
		}
	}

	// The same settings, written in another order, are the same.
	keys := slices.Sorted(maps.Keys(base))
	slices.Reverse(keys)
	var b strings.Builder
	b.WriteString("{\n  \"firebaseConfig\" : {")
	for i, k := range keys {
		if i > 0 {
			b.WriteString(" ,\n")
		}
		b.WriteString(string(fbInitJSON(t, k)) + " :  " + string(fbInitJSON(t, base[k])))
	}
	b.WriteString("}\n}")
	if c := ask("www", []byte(b.String())); !c.None() {
		t.Errorf("the same settings in another order: the dry run says %+v", c)
	}

	// Settings without anything in them are there all the same.
	id = fbInitDeployWithConfig(t, e, "plain", files, nil)
	if _, err := e.Release(t.Context(), "plain", Live, id, origin); err != nil {
		t.Fatal(err)
	}
	if c := ask("plain", []byte(`{"firebaseConfig":{}}`)); !slices.Equal(c.Rules, []string{"firebaseConfig"}) {
		t.Errorf("an empty firebaseConfig where none was: the dry run says that %q change", c.Rules)
	}
}

// TestFirebaseInitOfTheChannelsRelease has other settings on another channel,
// and a browser that asks again with what it kept.
func TestFirebaseInitOfTheChannelsRelease(t *testing.T) {
	e, _ := setup(t)
	files := map[string]string{"index.html": "<h1>same</h1>"}
	live, preview := fbInitSettings(), fbInitSettings()
	channel := fbInitRand("preview-")
	release := func(channel string, cfg map[string]string) string {
		t.Helper()
		id := fbInitDeployWithConfig(t, e, "www", files, fbInitConfigJSON(t, cfg, true, nil))
		if _, err := e.Release(t.Context(), "www", channel, id, origin); err != nil {
			t.Fatal(err)
		}
		return id
	}
	release(Live, live)
	release(channel, preview)
	url := fbInitServer(t, e, map[string]Target{
		"www.example.test":     {Site: "www", Channel: Live},
		"preview.example.test": {Site: "www", Channel: channel},
	})
	fbInitCheckBoth(t, "live", url, "www.example.test", live)
	fbInitCheckBoth(t, "preview", url, "preview.example.test", preview)

	kept := map[string]http.Header{}
	for _, p := range fbInitPaths {
		res, _ := fbInitDo(t, http.MethodGet, url+p, "www.example.test", nil)
		kept[p] = http.Header{}
		if v := res.Header.Get("ETag"); v != "" {
			kept[p].Set("If-None-Match", v)
		}
		if v := res.Header.Get("Last-Modified"); v != "" {
			kept[p].Set("If-Modified-Since", v)
		}
	}
	rotated := maps.Clone(live)
	rotated["apiKey"] = fbInitRand("key-")
	id := release(Live, rotated)
	fbInitWaitRelease(t, url, "www.example.test", id)
	for _, p := range fbInitPaths {
		if res, body := fbInitDo(t, http.MethodGet, url+p, "www.example.test", kept[p]); res.StatusCode != http.StatusOK || !strings.Contains(body, rotated["apiKey"]) {
			t.Errorf("GET %s with what a browser kept from the release before: %d %q", p, res.StatusCode, body)
		}
	}
	fbInitCheckBoth(t, "live, new key", url, "www.example.test", rotated)
	fbInitCheckBoth(t, "preview after live changed", url, "preview.example.test", preview)
}

// TestFirebaseInitRefusesWhatIsNoObject has a firebaseConfig that is null or
// something else, wherever a config can have it.
func TestFirebaseInitRefusesWhatIsNoObject(t *testing.T) {
	files := map[string]string{"index.html": "hi"}
	if _, err := ParseConfig([]byte(`{"firebaseConfig":{"projectId":"p"}}`)); err != nil {
		t.Errorf("a firebaseConfig that is fine: %v", err)
	}
	for _, bad := range []string{"null", " null ", `""`, `"{}"`, "[]", `[{"projectId":"p"}]`, "0", "true", "false"} {
		for name, raw := range map[string]string{
			"site config":            `{"firebaseConfig":` + bad + `}`,
			"firebase.json":          `{"hosting":{"public":"dist","firebaseConfig":` + bad + `}}`,
			"firebase.json's a list": `{"hosting":[{"site":"a","firebaseConfig":` + bad + `},{"site":"b"}]}`,
		} {
			one, err := ForSite([]byte(raw), "a")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseConfig(one); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "firebaseConfig") {
				t.Errorf("%s, firebaseConfig is %s: a deploy says %v, want ErrInvalid with firebaseConfig in it", name, bad, err)
			}
			if _, err := fbInitLocalSite(t, files, []byte(raw), "a"); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s, firebaseConfig is %s: hosting serve says %v, want ErrInvalid", name, bad, err)
			}
		}
	}
}

// TestFirebaseInitDocs wants docs/hosting.md to name both addresses and, where
// it speaks of firebaseConfig, to say who can read it.
func TestFirebaseInitDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/hosting.md")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, name := range []string{"/__/firebase/init.js", "init.json", "firebaseConfig"} {
		if !strings.Contains(page, name) {
			t.Errorf("docs/hosting.md doesn't name %s", name)
		}
	}
	open := regexp.MustCompile(`(?i)\bpublic\b|\b(any(one|body)|every(one|body)|all visitors|every visitor|any visitor)\b|\bno(t a)? secrets?\b`)
	skipped := regexp.MustCompile("`public`|\"public\"")
	for _, para := range strings.Split(strings.ReplaceAll(page, "\r\n", "\n"), "\n\n") {
		if strings.Contains(para, "firebaseConfig") && open.MatchString(skipped.ReplaceAllString(para, "")) {
			return
		}
	}
	t.Error("docs/hosting.md doesn't say beside firebaseConfig that everybody can read these settings")
}
