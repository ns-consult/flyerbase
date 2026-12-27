package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// dataAPI answers each request with the next of these bodies, and returns
// what it was asked.
func dataAPI(t *testing.T, answers ...string) (url string, asked func() []string) {
	t.Helper()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, strings.TrimSpace(r.Method+" "+r.URL.EscapedPath()+" "+string(body)))
		if len(got) > len(answers) {
			http.Error(w, "nothing more was expected", http.StatusTeapot)
			return
		}
		_, _ = io.WriteString(w, answers[len(got)-1])
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FLYERBASE_DATA_URL", srv.URL)
	t.Setenv("FLYERBASE_TOKEN", "")
	return srv.URL, func() []string { return got }
}

func runData(args ...string) (stdout, stderr string, err error) {
	var out, errs bytes.Buffer
	err = dataCmd(args, &out, &errs)
	return out.String(), errs.String(), err
}

// People read what the document says: a long number as it is written, text
// without \u003c, and a line for each document, whatever its id.
func TestDataPrintsAsWritten(t *testing.T) {
	doc := `{"path":"posts/a\nb\tc","data":{"id":12345678901234567890,"half":0.10,"text":"\u003cb\u003e Fish \u0026 chips"},"version":9007199254740993}`
	dataAPI(t, doc, doc, `{"documents":[`+doc+`],"readAt":3}`, `{"documents":[`+doc+`],"readAt":3}`)
	const fields = `{"half":0.10,"id":12345678901234567890,"text":"<b> Fish & chips"}`
	whole := `{"data":` + fields + `,"path":"posts/a\nb\tc","version":9007199254740993}` + "\n"
	indented := strings.NewReplacer(`{`, "{\n  ", `,`, ",\n  ", `:`, `: `, `}`, "\n}").Replace(fields) + "\n"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "posts/a\nb\tc"}, indented},
		{[]string{"get", "posts/a\nb\tc", "-json"}, whole},
		{[]string{"list", "posts"}, `posts/a\u000ab\u0009c` + "\t" + fields + "\n"},
		{[]string{"list", "posts", "-json"}, whole},
	} {
		if out, errs, err := runData(c.args...); err != nil || errs != "" || out != c.want {
			t.Errorf("flyerbase data %q prints\n%s%s%v, want\n%s", c.args, out, errs, err, c.want)
		}
	}
}

// A later page may come from another replica: it has to be as far as the first
// was. And who asks hears of rules that the API couldn't apply to a list.
func TestDataLaterPages(t *testing.T) {
	doc := func(id string) string { return `{"path":"a/b/posts/` + id + `","data":{}}` }
	_, asked := dataAPI(t,
		`{"documents":[`+doc("1")+`],"readAt":41,"nextCursor":"one"}`,
		`{"documents":[],"readAt":40,"nextCursor":"two"}`,
		`{"documents":[`+doc("2")+`],"readAt":44,"omittedRules":["friends","staff"]}`)
	out, errs, err := runData("list", "/a/b/posts/", "-where", "`x y` >=  1.50 ", "-order-by", "`x y`  desc", "-limit", "102")
	if err != nil || out != "a/b/posts/1\t{}\na/b/posts/2\t{}\n" {
		t.Errorf("it prints\n%s%s%v", out, errs, err)
	}
	if !strings.Contains(errs, "friends, staff") || strings.Count(errs, "\n") != 1 {
		t.Errorf("want a line that names both rules: %q", errs)
	}
	want := []string{"", `"startAfter":"one","minVersion":41`, `"startAfter":"two","minVersion":41`}
	limits := []string{"100", "100", "100"}
	for i, got := range asked() {
		w := "POST /v1/query {\"collection\":\"a/b/posts\",\"where\":[{\"field\":\"`x y`\",\"op\":\"\\u003e=\",\"value\":1.50}],\"orderBy\":[{\"field\":\"`x y`\",\"direction\":\"desc\"}],\"limit\":" + limits[i]
		if want[i] != "" {
			w += "," + want[i]
		}
		if got != w+"}" {
			t.Errorf("request %d is\n%s, want\n%s}", i+1, got, w)
		}
	}
	if n := len(asked()); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
}

// The token is for the address that it was given for.
func TestDataFollowsNoRedirect(t *testing.T) {
	_, elsewhere := dataAPI(t, `{"path":"posts/1","data":{}}`, `{"documents":[]}`)
	other := os.Getenv("FLYERBASE_DATA_URL")
	srv := httptest.NewServer(http.RedirectHandler(other+"/v1/documents/posts/1", http.StatusPermanentRedirect))
	defer srv.Close()
	t.Setenv("FLYERBASE_TOKEN", "secret-token")
	for _, args := range [][]string{{"get", "posts/1"}, {"list", "posts"}} {
		out, _, err := runData(append(args, "-url", srv.URL)...)
		if err == nil || out != "" || !strings.Contains(err.Error(), "308") || !strings.Contains(err.Error(), other) {
			t.Errorf("flyerbase data %q prints %q and says %v, want an error with the status and the other address", args, out, err)
		}
	}
	if n := len(elsewhere()); n > 0 {
		t.Errorf("the other address was asked %d times", n)
	}
}

// What can't be right is refused here, in words that help.
func TestDataRefusesHere(t *testing.T) {
	_, asked := dataAPI(t)
	file := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(file, []byte("{\n  \"key\": \"s3cret\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	thirty, _ := json.Marshal(make([]int, 31))
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "posts"}, "flyerbase data list posts"},
		{[]string{"list", "posts/1"}, "flyerbase data get posts/1"},
		{[]string{"get", "posts/../users/1"}, `"posts/../users/1" isn't the path of a document`},
		{[]string{"get", "posts//users/1"}, `"posts//users/1" isn't the path of a document`},
		{[]string{"list", "posts//1"}, `"posts//1" is not a collection path`},
		{[]string{"get", "posts/1", "-limit", "3"}, "-limit is for list"},
		{[]string{"list", "posts", "-limit", "0"}, "want a number from 1"},
		{[]string{"list", "posts", "-where", "title == Jazz"}, "Text is in double quotes"},
		{[]string{"list", "posts", "-where", "title=='a'"}, "with spaces between"},
		{[]string{"list", "posts", "-where", "price == 1e999"}, "1e999"},
		{[]string{"list", "posts", "-where", "price in " + string(thirty)}, "a list of 1 to 30 values"},
		{[]string{"list", "posts", "-order-by", "price up"}, `"up"`},
		{[]string{"get", "posts/1", "-url", "localhost:8080"}, `"localhost:8080" isn't one like http://localhost:8080`},
		{[]string{"get", "posts/1", "-token-file", ""}, "no token"},
		{[]string{"get", "posts/1", "-token-file", file}, file + " holds something else than a token"},
	} {
		out, errs, err := runData(c.args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), c.want) {
			t.Errorf("flyerbase data %q prints %q and says %v, want %q", c.args, out, err, c.want)
		}
		if strings.Contains(errs, "s3cret") || err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("flyerbase data %q prints what the file holds: %s%v", c.args, errs, err)
		}
	}
	if out, errs, err := runData("-h"); err != nil || out != "" || !strings.HasPrefix(errs, "usage: flyerbase data get") {
		t.Errorf("-h prints %q and says %v", out+errs, err)
	}
	if n := len(asked()); n > 0 {
		t.Errorf("the API was asked %d times", n)
	}
}

// Whoever writes a document can't make the terminal of whoever reads it do
// something, nor turn the direction of what it shows around. A program that reads
// the output gets the text as it is.
func TestDataSpellsWhatNobodySees(t *testing.T) {
	hidden := "\x7f\u0080\u009b\u009f\u061c\u200e\u200f\u202a\u202e\u2066\u2069"
	const spelledOut = `\u007f\u0080\u009b\u009f\u061c\u200e\u200f\u202a\u202e\u2066\u2069`
	// What stays: an accent, a joined emoji, a line separator that JSON escapes itself.
	const seen = "é 👩\u200d🍳 "
	data := map[string]any{"text" + hidden: seen + hidden, "list": []any{map[string]any{"in": hidden}}}
	path := "posts/a" + hidden + "b"
	b, err := json.Marshal(map[string]any{"path": path, "data": data, "version": 1})
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	dataAPI(t, doc, doc, `{"documents":[`+doc+`],"readAt":3}`, `{"documents":[`+doc+`],"readAt":3}`)
	for _, c := range []struct {
		args []string
		want map[string]any // but for the path in front
	}{
		{[]string{"get", path}, data},
		{[]string{"get", path, "-json"}, map[string]any{"path": path, "data": data, "version": 1.0}},
		{[]string{"list", "posts"}, data},
		{[]string{"list", "posts", "-json"}, map[string]any{"path": path, "data": data, "version": 1.0}},
	} {
		out, errs, err := runData(c.args...)
		if err != nil || errs != "" {
			t.Fatalf("flyerbase data %q: %s%v", c.args, errs, err)
		}
		if i := strings.IndexAny(out, hidden); i >= 0 {
			t.Errorf("flyerbase data %q prints %q as it is, at %d of\n%q", c.args, []rune(out[i:])[0], i, out)
		}
		if !strings.Contains(out, seen+spelledOut) || !strings.Contains(out, `text`+spelledOut) {
			t.Errorf("flyerbase data %q prints\n%s, without %s", c.args, out, seen+spelledOut)
		}
		if c.args[0] == "list" && len(c.args) == 2 {
			front, rest, _ := strings.Cut(out, "\t")
			if front != "posts/a"+spelledOut+"b" {
				t.Errorf("flyerbase data %q begins its line with %s", c.args, front)
			}
			out = rest
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("flyerbase data %q reads as\n%q, want\n%q (%v)", c.args, got, c.want, err)
		}
	}
}
