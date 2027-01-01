package athome

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/boards"
	"github.com/ns-consult/flyerbase/internal/repos"
)

func TestWhoGetsIn(t *testing.T) {
	s := &Server{Project: "shop", Key: "pagekey", ToolKey: "toolkey", Join: "flyerbase projects join shop codex"}
	h := s.Handler()
	do := func(method, at, host string, set func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, at, nil)
		r.Host = host
		if set != nil {
			set(r)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	const home = "127.0.0.1:4519"
	cookies := do(http.MethodGet, "/tools?key=pagekey", home, nil).Result().Cookies() //nolint:bodyclose // none
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("the key in the address gives %v", cookies)
	}
	in := func(r *http.Request) { r.AddCookie(cookies[0]) }
	from := func(origin string) func(*http.Request) {
		return func(r *http.Request) { in(r); r.Header.Set("Origin", origin) }
	}
	bearer := func(key string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
	}
	for name, c := range map[string]struct {
		method, at, host string
		set              func(*http.Request)
		want             int
	}{
		"with the cookie":                  {http.MethodGet, "/tools", home, in, 200},
		"without":                          {http.MethodGet, "/tools", home, nil, 403},
		"a wrong key":                      {http.MethodGet, "/tools?key=x", home, nil, 403},
		"no key":                           {http.MethodGet, "/tools?key=", home, nil, 403},
		"a name that leads here":           {http.MethodGet, "/tools?key=pagekey", "evil.example:4519", nil, 421},
		"a token for another page":         {http.MethodPost, "/swarm/auth/token", home, from("http://evil.example"), 403},
		"a release without an origin":      {http.MethodPost, "/releases", home, in, 403},
		"a release from another port":      {http.MethodPost, "/releases", home, from("http://127.0.0.1:1"), 403},
		"a tool without a key":             {http.MethodPut, "/api/app", home, nil, 401},
		"a tool with a wrong one":          {http.MethodPut, "/api/app", home, bearer("codex.x"), 401},
		"a tool without a name":            {http.MethodPut, "/api/app", home, bearer(".toolkey"), 401},
		"a tool at a name that leads here": {http.MethodPut, "/api/app", "evil.example", bearer("codex.toolkey"), 401},
		"a tool":                           {http.MethodPut, "/api/app", home, bearer("codex.toolkey"), 400}, // it sent no files
		"the page's key from a tool":       {http.MethodPut, "/api/app", home, bearer("codex.pagekey"), 401},
		"the data without the cookie":      {http.MethodGet, "/swarm/appdata/prod/v1/collections", home, nil, 403},
		"the data with a tool's key":       {http.MethodGet, "/swarm/appdata/prod/v1/collections", home, bearer("codex.toolkey"), 403},
		"a delete from another page":       {http.MethodDelete, "/swarm/appdata/prod/v1/documents/a/b", home, from("http://evil.example"), 403},
		"the data of no such environment":  {http.MethodGet, "/swarm/appdata/board/v1/collections", home, in, 404},
		"the functions without the cookie": {http.MethodGet, "/swarm/appfunctions/prod/state", home, nil, 403},
		"a secret from another page":       {http.MethodPut, "/swarm/appfunctions/prod/secrets/A", home, from("http://evil.example"), 403},
		"a secret with a tool's key":       {http.MethodPut, "/swarm/appfunctions/prod/secrets/A", home, bearer("codex.toolkey"), 403},
		"the functions of the board":       {http.MethodGet, "/swarm/appfunctions/board/state", home, in, 404},
		"a tool's key on a page":           {http.MethodGet, "/releases", home, bearer("codex.toolkey"), 403},
	} {
		if w := do(c.method, c.at, c.host, c.set); w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, c.want)
		}
	}
}

func TestRead(t *testing.T) {
	good := func() map[string][]byte {
		return map[string][]byte{"app/index.html": []byte("hi"), "rules/app.cedar": []byte("permit(principal,action,resource);"),
			"rules/types.json": []byte(`{"notes":"Note"}`), "functions/index.js": []byte("x")}
	}
	v, err := read(good())
	if err != nil || string(v.page["index.html"]) != "hi" || v.app.Types["notes"] != "Note" || v.app.Rules["types.json"] != "" || len(v.app.Functions.Files) == 0 {
		t.Fatalf("%+v, %v", v, err)
	}
	for want, change := range map[string]func(map[string][]byte){
		"two versions": func(f map[string][]byte) { f["app/a.js"] = []byte("a\n<<<<<<< beta\nb\n") },
		"index.html":   func(f map[string][]byte) { delete(f, "app/index.html") },
		"The rules":    func(f map[string][]byte) { delete(f, "rules/app.cedar") },
		"must look":    func(f map[string][]byte) { f["rules/types.json"] = []byte("[") },
		"isn't text":   func(f map[string][]byte) { f["functions/index.js"] = []byte{0xff} },
	} {
		f := good()
		change(f)
		if _, err := read(f); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want something with %q", err, want)
		}
	}
}

func TestJoin(t *testing.T) {
	ctx, tmp := context.Background(), t.TempDir()
	store := &repos.Store{Dir: filepath.Join(tmp, "code")}
	files := map[string][]byte{"app/index.html": []byte("hi"), "rules/app.cedar": []byte("x")}
	m, err := store.Merge(ctx, "shop", repos.Change{Files: files, Author: "ann", Message: "One"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Land(ctx, "shop", m.On, m.Commit); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(tmp, "shop-codex")
	if err := Join(ctx, store, "shop", "codex", "http://127.0.0.1:4519", "toolkey", dir); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"app/index.html": "hi", ".flyerbase/key": "codex.toolkey\n", ".flyerbase/url": "http://127.0.0.1:4519\n", ".flyerbase/base": m.Commit + "\n"} {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want { //nolint:gosec // the test's own
			t.Errorf("%s: %q, %v, want %q", name, b, err, want)
		}
	}
	// Each file with the key stays out of Git, and is for its owner only.
	ignored, _ := os.ReadFile(filepath.Join(dir, ".gitignore")) //nolint:gosec // as above
	for _, name := range []string{".mcp.json", ".cursor/mcp.json", ".agents/mcp_config.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // as above
		var got struct {
			MCPServers map[string]struct{ Headers map[string]string } `json:"mcpServers"`
		}
		if err != nil || json.Unmarshal(b, &got) != nil || got.MCPServers["flyerbase"].Headers["Authorization"] != "Bearer codex.toolkey" {
			t.Errorf("%s: %s, %v", name, b, err)
		}
		if i, err := os.Stat(filepath.Join(dir, name)); err != nil || i.Mode().Perm() != 0o600 || !slices.Contains(strings.Split(string(ignored), "\n"), name) {
			t.Errorf("%s: %v, %v", name, i, err)
		}
	}
	if err := Join(ctx, store, "shop", "codex", "http://x", "k", dir); err == nil {
		t.Error("a folder that is there was taken again")
	}
	if err := Join(ctx, store, "shop", "../codex", "http://x", "k", dir+"2"); err == nil {
		t.Error("a name that leads elsewhere was taken")
	}

	// The console's own repository begins with the branches of the folder.
	from := &repos.Store{Dir: filepath.Join(tmp, "new")}
	for _, want := range []bool{true, false} {
		if did, err := from.Seed(ctx, "shop", filepath.Join(store.Dir, "shop.git")); err != nil || did != want {
			t.Errorf("seeded: %v, %v, want %v", did, err, want)
		}
	}
	if commit, got, err := from.Files(ctx, "shop"); err != nil || commit != m.Commit || string(got["app/index.html"]) != "hi" {
		t.Errorf("after the seed: %s, %q, %v", commit, got, err)
	}
}

// An agent hears of the desk's tools that this console has an answer for, and of no others.
func TestTools(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := auth.ParseKey("key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	s := &Server{Project: "shop", ToolKey: "toolkey", owner: "ann", issuer: &auth.Issuer{URL: "https://x/auth", Audience: "fb-shop-board", Keys: keys, TTL: passes}}
	s.boards = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path != "/boards/shop/mcp" || r.Header.Get(boards.ServiceHeader) == "" || strings.Contains(r.Header.Get("Authorization"), "toolkey") {
			t.Errorf("%s with %q", r.URL, r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "tools/list") {
			_, _ = w.Write([]byte(`{"id":1,"result":{"tools":[{"name":"desk_next"},{"name":"desk_handin"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"result":{"instructions":"open a pull request"}}`))
	})
	call := func(body string) (int, string) {
		r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		r.Host = "127.0.0.1:4519"
		r.Header.Set("Authorization", "Bearer codex.toolkey")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, got := call(`{"id":1,"method":"initialize"}`); code != 200 || !strings.Contains(got, "flyerbase deploy -done") || strings.Contains(got, "open a pull request") {
		t.Errorf("%d %s", code, got)
	}
	if code, got := call(`{"id":1,"method":"tools/list"}`); code != 200 || !strings.Contains(got, "desk_next") || strings.Contains(got, "desk_handin") {
		t.Errorf("%d %s", code, got)
	}
	if code, _ := call(`{"id":1,"method":"tools/call","params":{"name":"desk_next"}}`); code != 200 || asked != 3 {
		t.Errorf("%d, asked %d times", code, asked)
	}
	if code, got := call(`{"id":1,"method":"tools/call","params":{"name":"desk_handin"}}`); code != 400 || asked != 3 {
		t.Errorf("%d %s, asked %d times", code, got, asked)
	}
}
