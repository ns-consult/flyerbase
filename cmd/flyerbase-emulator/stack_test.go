package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/testenv"
)

const stackFunctions = `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: on-note}
spec:
  image: example.com/app:v1
  trigger: {document: {path: "notes/{id}"}}
---
apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata: {name: web}
spec:
  image: example.com/app:v1
`

func TestReadFunctions(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.yaml"), []byte(stackFunctions), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		paths string
		at    functionFlag
		want  string // the functions, or the error
	}{
		{"", nil, ""},
		{dir, nil, ""},
		{dir, functionFlag{"on-note": "npm start"}, "on-note"},
		{dir, functionFlag{"on-note": "npm start", "web": "http://127.0.0.1:9000"}, "on-note web"},
		{dir, functionFlag{"on-notes": "npm start"}, "-function on-notes: none of the files has a function with this name"},
		{"", functionFlag{"on-note": "npm start"}, "-function needs -functions"},
		{dir + "," + filepath.Join(dir, "none.yaml"), nil, "no such file"},
	} {
		l, err := readFunctions("demo", "emulator", c.paths, c.at)
		var got []string
		if l != nil {
			for _, f := range l.list {
				got = append(got, f.fn.Name)
			}
		}
		if err != nil {
			got = []string{err.Error()}
		}
		if s := strings.Join(got, " "); err == nil && s != c.want || err != nil && (c.want == "" || !strings.Contains(s, c.want)) {
			t.Errorf("%q %v: %q, want %q", c.paths, map[string]string(c.at), s, c.want)
		}
	}
	at := functionFlag{}
	for _, bad := range []string{"on-note", "=npm start", "on-note=", "on-note=http://"} {
		if at.Set(bad) == nil {
			t.Errorf("-function %q was taken", bad)
		}
	}
	if at.Set("a=x") != nil || at.Set("a=y") == nil {
		t.Error("a function given twice was taken")
	}
}

// signInTest is what the tests ask of a running Auth API.
func signInTest(t *testing.T, a *authService, body string) (int, map[string]any) {
	t.Helper()
	return askAuth(t, a.url+"/_emulator/signIn", "application/json", body)
}

func askAuth(t *testing.T, url, kind, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", kind)
	req.Close = true // one kept from before a restart can end just as it is used again
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func TestSignInWithoutAProvider(t *testing.T) {
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	data := t.TempDir()
	begin := func(addr string) *authService {
		a, err := startAuth(ctx, js, "demo", "emulator", addr, "", data, nil, unsignedTokens{})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := begin("127.0.0.1:0")

	status, ana := signInTest(t, a, `{"uid":"ana","email":"ana@example.com","emailVerified":true,"name":"Ana","roles":["editor"],"claims":{"plan":"pro"}}`)
	if status != 200 {
		t.Fatalf("sign in: %d %v", status, ana)
	}
	token, _ := ana["access_token"].(string)
	raw, err := a.Verify(ctx, token)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if roles, _ := json.Marshal(c["roles"]); c["sub"] != "ana" || c["email"] != "ana@example.com" || c["email_verified"] != true || string(roles) != `["editor"]` {
		t.Errorf("the token says %s", raw)
	}
	// Again without roles: they stay.
	if _, again := signInTest(t, a, `{"uid":"ana"}`); again["access_token"] == nil {
		t.Errorf("sign in again: %v", again)
	} else if raw, _ := a.Verify(ctx, again["access_token"].(string)); !strings.Contains(string(raw), "editor") {
		t.Errorf("the roles are gone: %s", raw)
	}

	// One that was changed is refused, and one without a signature goes on to the emulator's own.
	parts := strings.Split(token, ".")
	if _, err := a.Verify(ctx, parts[0]+"."+parts[1]+"."+strings.Repeat("A", len(parts[2]))); err == nil {
		t.Error("a token with a wrong signature was taken")
	}
	if raw, err := a.Verify(ctx, "eyJzdWIiOiJib2IifQ"); err != nil || !strings.Contains(string(raw), "bob") {
		t.Errorf("an unsigned token: %s %v", raw, err)
	}

	for body, want := range map[string]int{
		`{"workload":"emulator-admin"}`: 200,
		`{"workload":"nobody"}`:         404,
		`{}`:                            400,
		`{"uid":"a","workload":"b"}`:    400,
		`{"uid":"a/b"}`:                 400,
		`{"uid":"ana","role":"admin"}`:  400,
	} {
		if got, out := signInTest(t, a, body); got != want {
			t.Errorf("%s: %d %v, want %d", body, got, out, want)
		}
	}
	if got, _ := askAuth(t, a.url+"/_emulator/signIn", "text/plain", `{"uid":"ana"}`); got != 415 {
		t.Errorf("a type that any page can send: %d", got)
	}

	// With the data kept, people stay signed in over a restart.
	addr := strings.TrimPrefix(a.url, "http://")
	a.close()
	b := begin(addr)
	defer b.close()
	refresh := "grant_type=refresh_token&refresh_token=" + ana["refresh_token"].(string)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		got, out := askAuth(t, b.url+"/v1/token", "application/x-www-form-urlencoded", refresh)
		if got == 200 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("refresh after a restart: %d %v", got, out)
		}
	}
}
