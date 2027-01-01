package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSecretsOfAHostedApp(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".flyerbase"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, "k1\n", filepath.Join(dir, cloudKey))
	t.Setenv("FLYERBASE_KEY", "")
	var asked map[string]any
	var states []string
	page := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch {
		case r.Header.Get("Authorization") != "Bearer k1":
			t.Errorf("%s with %q", r.URL, r.Header.Get("Authorization"))
		case r.Method == http.MethodPost && r.URL.Path == "/api/app/secrets":
			asked = nil
			_ = json.NewDecoder(r.Body).Decode(&asked)
			out = map[string]any{"code": "C1", "check": "4821", "url": page, "seconds": 600}
		case r.URL.Path == "/api/app/secrets":
			out = map[string]any{"app": []string{}, "beta": []string{"PAY_KEY"}}
		case r.URL.Path == "/api/app/secrets/C1":
			out = map[string]string{"state": states[0]}
			states = states[1:]
		default:
			t.Errorf("%s %s", r.Method, r.URL)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	page = srv.URL + "/apps/a1/secrets/C1"
	run := func(cmd, name, env string, answers ...string) (string, error) {
		states = answers
		var out strings.Builder
		d := hostedApp(dir, srv.URL, &out)
		err := (&cloudSecrets{d, time.Millisecond}).run(t.Context(), cmd, name, env, func() ([]byte, error) { return []byte("sk-hush"), nil })
		if strings.Contains(out.String(), "sk-hush") || err != nil && strings.Contains(err.Error(), "sk-hush") {
			t.Errorf("%s shows the value", cmd)
		}
		return out.String(), err
	}

	out, err := run("set", "PAY_KEY", "", "waiting", "waiting", "done")
	if err != nil || !strings.Contains(out, page) || !strings.Contains(out, "4821") || !strings.Contains(out, "PAY_KEY: set") || asked["value"] != "sk-hush" || asked["in"] != nil {
		t.Errorf("%q, %v, %v", out, err, asked)
	}
	out, err = run("destroy", "PAY_KEY", "beta", "done")
	if err != nil || !strings.Contains(out, "deleted") || asked["delete"] != true || asked["value"] != nil || asked["in"].([]any)[0] != "beta" {
		t.Errorf("%q, %v, %v", out, err, asked)
	}
	for _, no := range []string{"refused", "gone"} {
		if out, err := run("set", "PAY_KEY", "prod", no); err == nil || strings.Contains(out, ": set") {
			t.Errorf("%s: %q, %v", no, out, err)
		}
	}
	if out, err = run("get", "", ""); err != nil || out != "beta  PAY_KEY\n" {
		t.Errorf("%q, %v", out, err)
	}
	asked = nil
	for _, bad := range [][]string{{"access", "PAY_KEY", ""}, {"prune", "", ""}, {"set", "PAY-KEY", ""}, {"set", "PAY_KEY", "board"}, {"get", "OTHER", ""}} {
		if out, err := run(bad[0], bad[1], bad[2]); err == nil || asked != nil {
			t.Errorf("%v: %q", bad, out)
		}
	}
	// It sends nobody to another site.
	page = "https://evil.example/apps/a1/secrets/C1"
	if out, err := run("set", "PAY_KEY", ""); err == nil || strings.Contains(out, "evil") {
		t.Errorf("%q, %v", out, err)
	}
	d := hostedApp(dir, "http://plain.example", &strings.Builder{})
	if err := (&cloudSecrets{d, time.Millisecond}).run(t.Context(), "get", "", "", nil); err == nil {
		t.Error(errors.New("the key went over plain http"))
	}
}
