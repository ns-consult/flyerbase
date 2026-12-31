package functionlogs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

func TestAPI(t *testing.T) {
	var asked string
	down := false
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.FormValue("query")
		if down {
			http.Error(w, "secret details", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"_time":"2026-12-31T00:00:02Z","_msg":"two"}` + "\n" + `{"_time":"2026-12-31T00:00:01Z","_msg":"one"}` + "\n"))
	}))
	defer store.Close()
	mux := http.NewServeMux()
	(&API{Auth: caller.Authenticator{TrustPayloadHeader: true}, Store: store.URL, Project: "acme", Env: "prod", Roles: []string{"oncall", "lead"}}).Register(mux)
	get := func(claims, path string) *httptest.ResponseRecorder {
		asked = ""
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if claims != "" {
			r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(claims)))
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	const ana = `{"sub":"ana","roles":["editor","oncall"]}`

	w := get(ana, "/v1/functions/pay/logs?since=90m&limit=5&severity=ERROR&field=code%3DE42&field=a%3Db")
	var got Answer
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 || len(got.Lines) != 2 || got.Lines[0]["_msg"] != "two" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if want := `{project="acme",env="prod",function="pay"} _time:5400s build:="" severity:in(ERROR,CRITICAL,ALERT,EMERGENCY) "code":="E42" "a":="b" | sort by (_time desc) limit 5 | delete _stream, _stream_id`; asked != want {
		t.Errorf("asked %s\nwant %s", asked, want)
	}

	for name, c := range map[string]struct {
		claims string
		want   int
	}{
		"nobody":                     {"", 401},
		"without the role":           {`{"sub":"bo","roles":["editor"]}`, 403},
		"no roles":                   {`{"sub":"bo"}`, 403},
		"anonymous":                  {`{"sub":"x","anonymous":true,"roles":["oncall"]}`, 403},
		"a function":                 {`{"sub":"fn","kind":"workload","roles":["oncall"]}`, 403},
		"an agent of somebody's":     {`{"sub":"ag","kind":"agent","obo":"ana","obo_roles":["oncall"],"roles":["oncall"]}`, 403},
		"a role as a custom claim":   {`{"sub":"bo","claims":{"roles":["oncall"]}}`, 403},
		"a role with another's name": {`{"sub":"bo","roles":["oncall2","Oncall",""]}`, 403},
	} {
		if w := get(c.claims, "/v1/functions/pay/logs"); w.Code != c.want || asked != "" {
			t.Errorf("%s: %d, want %d; asked %q", name, w.Code, c.want, asked)
		}
	}
	for _, bad := range []string{
		"/v1/functions/pay/logs?project=other", "/v1/functions/pay/logs?limit=1001", "/v1/functions/pay/logs?limit=0",
		"/v1/functions/pay/logs?since=forever", "/v1/functions/pay/logs?since=-1h", "/v1/functions/pay/logs?since=9999h",
		"/v1/functions/pay/logs?severity=loud", "/v1/functions/pay/logs?field=code", "/v1/functions/pay/logs?text=a&text=b",
		"/v1/functions/pay/logs?" + strings.Repeat("field=a%3Db&", 11),
		"/v1/functions/pay%22%7D%20or%20%7Benv=%22dev/logs", "/v1/functions/Pay/logs",
	} {
		if w := get(ana, bad); w.Code != 400 || asked != "" {
			t.Errorf("%s: %d %s; asked %q", bad, w.Code, w.Body, asked)
		}
	}
	down = true
	if w := get(ana, "/v1/functions/pay/logs"); w.Code != 503 || strings.Contains(w.Body.String(), "secret") {
		t.Errorf("without a store: %d %s", w.Code, w.Body)
	}
}

// What the command asks is what the API understands.
func TestReadAPI(t *testing.T) {
	want := Ask{Function: "pay", Revision: "pay-00002", Severity: "ERROR", Fields: []string{"a=b=c", "d="}, Text: "x & y", Builds: true,
		Since: 90 * time.Minute, Limit: 7}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/base/v1/functions/pay/logs" {
			t.Errorf("%s %s", r.URL.Path, r.Header)
		}
		got, err := askOf(r.URL.Query())
		got.Function = "pay"
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(want)
		if err != nil || string(a) != string(b) {
			t.Errorf("got %s %v, want %s", a, err, b)
		}
		refuse(w, http.StatusForbidden, "no role")
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL + "/base")
	if _, err := ReadAPI(context.Background(), srv.Client(), base, "tok", want); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "no role") {
		t.Errorf("%v", err)
	}
}
