package boards

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/repos"
)

// The Data and People pages reach the documents and accounts of its own project's environments and nothing else
// behind the front, and only with a token that the service brought.
func TestAppData(t *testing.T) {
	keys, err := auth.EphemeralKeys("k")
	if err != nil {
		t.Fatal(err)
	}
	p := &project{issuer: &auth.Issuer{URL: "https://shop--board.apps.example/auth", Audience: "fb-shop-board", Keys: keys, TTL: time.Minute}}
	var got []string
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/jwks.json") {
			_ = json.NewEncoder(w).Encode(keys.Public())
			return
		}
		b, _ := io.ReadAll(r.Body)
		got = append(got, strings.Join([]string{r.Method, r.Host, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("If-Match"), r.Header.Get("Cookie"), string(b)}, " "))
		if strings.Contains(r.URL.Path, "away") {
			http.Redirect(w, r, "http://elsewhere.example/", http.StatusFound)
			return
		}
		w.Header().Set("Set-Cookie", "a=b")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"ok":1}`))
	}))
	t.Cleanup(front.Close)
	u, _ := url.Parse(front.URL)
	h, err := (&Server{Front: u, Domain: "apps.example", Env: "board", Issuer: "https://{label}.apps.example/auth", Repos: &repos.Store{Dir: t.TempDir()}}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	service := p.token(t, "workload", Role)
	do := func(method, at, app, service string) *httptest.ResponseRecorder {
		got = nil
		r := httptest.NewRequest(method, "/boards/shop/appdata/"+at, strings.NewReader("{}"))
		r.Header.Set(ServiceHeader, service)
		r.Header.Set("If-Match", `"7"`)
		r.Header.Set("Cookie", "session=x")
		if app != "" {
			r.Header.Set(AppHeader, app)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for at, want := range map[string]string{
		"GET prod/v1/collections?parent=notes%2F1":             `GET shop.apps.example /v1/collections?parent=notes%2F1 Bearer app "7"  {}`,
		"POST beta/v1/query":                                   `POST shop--beta.apps.example /v1/query Bearer app "7"  {}`,
		"PATCH prod/v1/documents/notes/a%20b%3Fc?updateMask=x": `PATCH shop.apps.example /v1/documents/notes/a%20b%3Fc?updateMask=x Bearer app "7"  {}`,
		"DELETE prod/v1/documents/notes/1":                     `DELETE shop.apps.example /v1/documents/notes/1 Bearer app "7"  {}`,
		"POST beta/auth/v1/accounts:list":                      `POST shop--beta.apps.example /auth/v1/accounts:list Bearer app "7"  {}`,
		"GET prod/v1/buckets":                                  `GET shop.apps.example /v1/buckets Bearer app "7"  {}`,
		"GET prod/v1/buckets/up/objects?folder=a%2Fb":          `GET shop.apps.example /v1/buckets/up/objects?folder=a%2Fb Bearer app "7"  {}`,
		"GET prod/v1/buckets/up/objects/a/b%20c?alt=url":       `GET shop.apps.example /v1/buckets/up/objects/a/b%20c?alt=url Bearer app "7"  {}`,
		"PUT beta/v1/buckets/up/objects/a/b":                   `PUT shop--beta.apps.example /v1/buckets/up/objects/a/b Bearer app "7"  {}`,
		"DELETE prod/v1/buckets/up/objects/a":                  `DELETE shop.apps.example /v1/buckets/up/objects/a Bearer app "7"  {}`,
	} {
		method, path, _ := strings.Cut(at, " ")
		if w := do(method, path, "app", service); w.Code != http.StatusTeapot || w.Body.String() != `{"ok":1}` || len(got) != 1 || got[0] != want || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("%s: %d %s, asked %q, want %q", at, w.Code, w.Body, got, want)
		}
	}
	if w := do("GET", "prod/v1/documents/away/1", "app", service); w.Code != http.StatusFound || len(got) != 1 || w.Header().Get("Location") != "" {
		t.Errorf("a redirect is followed: %d %q", w.Code, got)
	}
	for at, want := range map[string]int{
		"GET prod/v1/collections":                            403, // without the app's token, below
		"GET board/v1/collections":                           404,
		"GET prod--beta/v1/collections":                      404,
		"GET prod.evil/v1/collections":                       404,
		"GET " + strings.Repeat("a", 31) + "/v1/collections": 404,
		"POST prod/auth/v1/token":                            404,
		"POST prod/auth/v1/accounts:mintToken":               404,
		"POST prod/auth/v1/accounts:setClaims":               404,
		"GET prod/auth/v1/accounts:list":                     404,
		"GET prod/index.html":                                404,
		"POST prod/v1/batch":                                 404,
		"POST prod/v1/documents/notes/1":                     404,
		"GET prod/v1/query":                                  404,
		"GET prod/v1/documents/..%2F..%2Fauth%2Fmetrics":     404,
		"GET prod/v1/documents/%2e%2e/collections":           404,
		"GET prod/v1/buckets/up/objects/a":                   404, // that is the file itself
		"POST prod/v1/buckets/up/objects/a":                  404,
		"DELETE prod/v1/buckets":                             404,
		"GET prod/_files/up/a":                               404,
		"DELETE prod/v1/collections":                         404,
	} {
		method, path, _ := strings.Cut(at, " ")
		app := "app"
		if want == 403 {
			app = ""
		}
		if w := do(method, path, app, service); len(got) != 0 || w.Code != want && w.Code/100 != 3 {
			t.Errorf("%s: %d, want %d; asked %q", at, w.Code, want, got)
		}
	}
	if w := do("GET", "prod/v1/collections", "app", p.token(t, "user", Role)); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden || len(got) != 0 {
		t.Errorf("a person's token opens it: %d %q", w.Code, got)
	}
}
