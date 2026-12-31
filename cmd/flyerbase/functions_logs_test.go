package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFunctionsLogs(t *testing.T) {
	var asked string
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.FormValue("query")
		if r.URL.Path != "/select/logsql/query" {
			http.NotFound(w, r)
			return
		}
		// The newest first, as asked.
		_, _ = w.Write([]byte(`{"_time":"2026-12-31T00:00:02Z","_msg":"card refused\u001b[2J","severity":"ERROR","code":"E42","order.id":"o 1","project":"acme","env":"prod","function":"pay","revision":"pay-00002","pod":"x","stream":"stdout"}
{"_time":"2026-12-31T00:00:01Z","_msg":"plain","project":"acme","env":"prod","function":"pay","revision":"pay-00001"}
`))
	}))
	defer store.Close()
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := functionsLogsCmd(append(args, "-logs-url", store.URL), func() {}, &out)
		return out.String(), err
	}

	out, err := run("pay", "-project", "acme", "-env", "prod")
	if err != nil {
		t.Fatal(err)
	}
	want := `2026-12-31T00:00:01Z -       pay-00001  plain
2026-12-31T00:00:02Z ERROR   pay-00002  card refused [2J  code=E42  order.id="o 1"
`
	if out != want {
		t.Errorf("printed\n%s\nwant\n%s", out, want)
	}
	if want := `{project="acme",env="prod",function="pay"} _time:3600s build:="" | sort by (_time desc) limit 100 | delete _stream, _stream_id`; asked != want {
		t.Errorf("asked %s\nwant %s", asked, want)
	}

	// What a person types stays a value.
	if _, err := run("-project", "acme", "-env", "prod", "-since", "90m", "-n", "5", "-severity", "error", "-revision", "pay-00002",
		"-field", `code=E" or *`, "-text", `a"b`, `pay"} or {function="other`); err != nil {
		t.Fatal(err)
	}
	if want := `{project="acme",env="prod",function="pay\"} or {function=\"other"} _time:5400s build:="" revision:="pay-00002" severity:in(ERROR,CRITICAL,ALERT,EMERGENCY) "code":="E\" or *" _msg:"a\"b" | sort by (_time desc) limit 5 | delete _stream, _stream_id`; asked != want {
		t.Errorf("asked %s\nwant %s", asked, want)
	}
	if _, err := run("pay", "-project", "acme", "-env", "prod", "-builds"); err != nil || !strings.Contains(asked, " build:* ") {
		t.Errorf("builds: %v, asked %s", err, asked)
	}
	if out, err := run("pay", "-project", "acme", "-env", "prod", "-json"); err != nil || !strings.HasPrefix(out, `{"_msg":"plain","_time":`) {
		t.Errorf("as JSON: %v\n%s", err, out)
	}
	for _, bad := range [][]string{
		{"-project", "acme", "-env", "prod"},
		{"pay", "-env", "prod"},
		{"pay", "other", "-project", "acme", "-env", "prod"},
		{"pay", "-project", "acme", "-env", "prod", "-severity", "loud"},
		{"pay", "-project", "acme", "-env", "prod", "-field", "code"},
		{"pay", "-project", "acme", "-env", "prod", "-n", "0"},
		{"pay", "-project", "acme", "-env", "prod", "-since", "0s"},
	} {
		if _, err := run(bad...); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestFunctionsLogsWithASignIn(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/functions/pay/logs" || r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error": "no `+r.Header.Get("Authorization")+`"}`, http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"lines":[{"_time":"2","_msg":"two"},{"_time":"1","_msg":"one"}]}`))
	}))
	defer api.Close()
	run := func(args ...string) (string, error) {
		var out strings.Builder
		err := functionsLogsCmd(args, func() {}, &out)
		return out.String(), err
	}
	t.Setenv("FLYERBASE_TOKEN", "tok")
	if out, err := run("pay", "-url", api.URL); err != nil || out != "1 -         one\n2 -         two\n" {
		t.Errorf("%v\n%s", err, out)
	}
	for _, bad := range [][]string{
		{"pay", "-url", api.URL, "-env", "prod"},
		{"pay", "-url", api.URL, "-logs-url", api.URL},
		{"pay", "-project", "acme", "-env", "prod", "-token-file", "x"},
		{"-url", api.URL},
	} {
		if _, err := run(bad...); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	t.Setenv("FLYERBASE_TOKEN", "other")
	if _, err := run("pay", "-url", api.URL); err == nil || strings.Contains(err.Error(), "other") {
		t.Errorf("the token is in %v", err)
	}
	t.Setenv("FLYERBASE_TOKEN", "")
	if _, err := run("pay", "-url", api.URL); err == nil || !strings.Contains(err.Error(), "needs your token") {
		t.Errorf("without a token: %v", err)
	}
}
