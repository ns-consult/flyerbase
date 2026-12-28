package main

import (
	"net/http"
	"strings"
	"testing"
)

// Without a token nothing is sent to the Data API, so an error about that doesn't say that the
// document may have changed all the same.
func TestDataChangeWithoutAToken(t *testing.T) {
	a := newStayAuth(t, 60)
	d, file := a.data(), a.file()
	for how, answer := range map[string]struct {
		says string
		fail func(w http.ResponseWriter)
	}{
		"the Auth API says no": {"user disabled", func(w http.ResponseWriter) { stayNo(w, http.StatusForbidden, "access_denied", "user disabled") }},
		"the Auth API breaks":  {"Auth API", func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }},
	} {
		a.failsWith(func(w http.ResponseWriter, _ *http.Request, _ int) bool {
			answer.fail(w)
			return true
		})
		for _, args := range [][]string{{"data", "set", "posts/p1", `{"n":1}`}, {"data", "update", "posts/p1", `{"n":1}`}, {"data", "delete", "posts/p1"}} {
			r := lookData(t, nil, append(args, "-url", d.URL, "-refresh-token-file", file, "-auth-url", a.URL+a.at)...)
			if r.exit != 1 || r.stdout != "" || !strings.Contains(r.stderr, answer.says) || strings.Contains(r.stderr, "may have changed") {
				t.Errorf("%s: %v, want an error with %q that doesn't say that the document may have changed", how, r, answer.says)
			}
		}
	}
	if n := len(d.tokens()); n != 0 {
		t.Errorf("without a token the commands have asked the Data API %d times", n)
	}
}
