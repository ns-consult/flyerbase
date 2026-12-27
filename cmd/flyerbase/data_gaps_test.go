package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What isn't a document is an error, for both commands.
func TestDataNotADocument(t *testing.T) {
	for _, data := range []string{`[1,2]`, `"hi"`, `7`, `null`, `true`} {
		doc := `{"path":"posts/p1","data":` + data + `}`
		dataAPI(t, doc, `{"documents":[`+doc+`],"readAt":3}`)
		for _, args := range [][]string{{"get", "posts/p1"}, {"list", "posts"}} {
			if out, errs, err := runData(args...); err == nil || out != "" {
				t.Errorf("%q with data %s: %q %q %v", args, data, out, errs, err)
			}
		}
	}
}

// A filter that the API wouldn't take is refused before it is asked.
func TestDataRefusesWithoutAsking(t *testing.T) {
	_, asked := dataAPI(t)
	for _, f := range []string{"a:b", "a+b", "a!b", "a?b", "a%b", "a;b", "a(b)", `a\b`, "a~b", "a'b"} {
		for _, args := range [][]string{{"-where", f + " == 1"}, {"-order-by", f}, {"-order-by", f + " desc"}} {
			if out, _, err := runData(append([]string{"list", "posts"}, args...)...); err == nil || out != "" {
				t.Errorf("%q: %q %v", args, out, err)
			}
		}
	}
	for _, w := range []string{"published == true ]", "n == 1 }", "n == 1 2", `n == "a" "b"`, "n in 1", "n in []"} {
		if out, _, err := runData("list", "posts", "-where", w); err == nil || out != "" {
			t.Errorf("%q: %q %v", w, out, err)
		}
	}
	for _, args := range [][]string{{"-limit", "0", "-limit", "5"}, {"-limit", "0"}, {"-limit", "-1"}, {"-limit", "x"}} {
		if out, _, err := runData(append([]string{"list", "posts"}, args...)...); err == nil || out != "" {
			t.Errorf("%q: %q %v", args, out, err)
		}
	}
	t.Setenv("FLYERBASE_TOKEN", "from-the-env")
	for _, args := range [][]string{{"-token-file", "", "get", "posts/p1"}, {"get", "posts/p1", "-token-file", ""}, {"get", "-token-file=", "posts/p1"}, {"get", "posts/p1", "--token-file", ""}, {"get", "posts/p1", "--token-file="}} {
		if out, _, err := runData(args...); err == nil || out != "" {
			t.Errorf("%q: %q %v", args, out, err)
		}
	}
	if got := asked(); len(got) > 0 {
		t.Errorf("it asked the API %q", got)
	}
}

// What it sends is what was typed.
func TestDataSends(t *testing.T) {
	const none = `{"documents":[],"readAt":3}`
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-where", "` a ` == 1"}, "{\"field\":\"` a `\",\"op\":\"==\",\"value\":1}"},
		{[]string{"-where", "` ` == 1"}, "{\"field\":\"` `\",\"op\":\"==\",\"value\":1}"},
		{[]string{"-order-by", "desc"}, `"orderBy":[{"field":"desc"`},
		{[]string{"-order-by", "asc"}, `"orderBy":[{"field":"asc"`},
		{[]string{"-where", "id == 12345678901234567890"}, `"value":12345678901234567890}`},
		{[]string{"-where", "n > 0.10"}, `"value":0.10}`},
		{[]string{"-where", `name >= "a"`}, `"op":"\u003e=","value":"a"}`},
		{[]string{"-where", `at < "2026-12-27T00:00:00Z"`}, `"value":"2026-12-27T00:00:00Z"}`},
		{[]string{"-where", `status != "gone"`}, `"op":"!=","value":"gone"}`},
		{[]string{"-where", `status != true`}, `"op":"!=","value":true}`},
		{[]string{"-where", `status not-in ["deleted"]`}, `"op":"not-in","value":["deleted"]}`},
	} {
		_, asked := dataAPI(t, none)
		if out, errs, err := runData(append([]string{"list", "posts"}, c.args...)...); out != "" || errs != "" || err != nil {
			t.Errorf("%q: %q %q %v", c.args, out, errs, err)
		}
		if got := asked(); len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%q sent %q, want %s", c.args, got, c.want)
		}
	}
}

func TestDataFlagForms(t *testing.T) {
	const doc = `{"path":"posts/-p","data":{"n":12345678901234567890},"version":0,"updateTime":"x","more":{"a":[1]}}`
	const whole = `{"data":{"n":12345678901234567890},"more":{"a":[1]},"path":"posts/-p","updateTime":"x","version":0}` + "\n"
	const fields = "{\n  \"n\": 12345678901234567890\n}\n"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "posts/-p", "-json"}, whole}, {[]string{"get", "--json=true", "posts/-p"}, whole}, {[]string{"-json=true", "get", "posts/-p"}, whole},
		{[]string{"get", "posts/-p", "-json=false"}, fields}, {[]string{"get", "--", "posts/-p"}, fields},
	} {
		dataAPI(t, doc)
		if out, errs, err := runData(c.args...); err != nil || errs != "" || out != c.want {
			t.Errorf("%q: %q %q %v, want %q", c.args, out, errs, err, c.want)
		}
	}
	// A path that starts with a dash, after --.
	_, asked := dataAPI(t, `{"path":"-posts/p","data":{}}`)
	if out, errs, err := runData("get", "--", "-posts/p"); err != nil || out != "{}\n" {
		t.Errorf("%q %q %v, asked %q", out, errs, err, asked())
	}
}

// It never asks for more than it has to print, also after an answer with more than that.
func TestDataAsksForNoMore(t *testing.T) {
	doc := `{"path":"posts/p","data":{}}`
	many := strings.TrimSuffix(strings.Repeat(doc+",", 103), ",")
	_, asked := dataAPI(t, `{"documents":[`+many+`],"nextCursor":"one","readAt":1}`, `{"documents":[`+doc+`,`+doc+`,`+doc+`],"nextCursor":"two","readAt":1}`)
	out, _, err := runData("list", "posts", "-limit", "105")
	if got := asked(); err != nil || strings.Count(out, "\n") != 105 || len(got) != 2 || !strings.Contains(got[0], `"limit":100`) || !strings.Contains(got[1], `"limit":2,`) {
		t.Errorf("%d lines, %v, asked %q", strings.Count(out, "\n"), err, got)
	}
}

// The token shows nowhere, whatever answers and with whatever status.
func TestDataKeepsTheToken(t *testing.T) {
	const token = "s3cret-token"
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{200, 201, 202, 204, 206, 301, 400, 401, 403, 404, 429, 500, 502} {
		for _, body := range []string{"bad " + token, `{"error":"no ` + token + `"}`, `"` + token + `"`, ``} {
			for _, second := range []bool{false, true} {
				n := 0
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if n++; second && n == 1 {
						_, _ = io.WriteString(w, `{"documents":[{"path":"posts/p","data":{}}],"nextCursor":"one","readAt":1}`)
						return
					}
					w.Header().Set("Location", "/"+token)
					w.WriteHeader(status)
					if status != 204 {
						_, _ = io.WriteString(w, body)
					}
				}))
				for _, args := range [][]string{{"get", "posts/p"}, {"list", "posts"}} {
					if second && args[0] == "get" {
						continue
					}
					n = 0
					out, errs, err := runData(append(args, "-url", srv.URL, "-token-file", file)...)
					if err == nil || strings.Contains(out+errs+err.Error(), token) {
						t.Errorf("%q, status %d, %q: %q %q %v", args, status, body, out, errs, err)
					}
				}
				srv.Close()
			}
		}
	}
	// A document with another status than 200 isn't an answer to what was asked.
	for _, status := range []int{201, 202, 206} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"path":"posts/p","data":{}}`)
		}))
		if out, _, err := runData("get", "posts/p", "-url", srv.URL); err == nil || out != "" {
			t.Errorf("status %d: %q %v", status, out, err)
		}
		srv.Close()
	}
}
