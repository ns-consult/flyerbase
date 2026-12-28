package main

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// When saving a folder with -recursive and -refresh-token-file, per-file errors printed
// to standard output never contain any token, old or new, or its URL-encoded form.
func TestFilesSignedInRecursiveHidesTokens(t *testing.T) {
	s := newSignedFiles(t, 900)
	filesDir(t)
	folder := filesWord("f")
	fileA := folder + "/" + filesWord("a") + ".txt"
	fileB := folder + "/" + filesWord("b") + ".txt"
	s.add(fileA, []byte("first"), "text/plain")

	// Issue access tokens that always contain characters changed by URL/form escaping,
	// so redaction of only the raw token cannot hide their escaped forms.
	s.a.failsWith(func(w http.ResponseWriter, r *http.Request, _ int) bool {
		s.a.set(func() {
			if r.PostForm.Get("grant_type") != "refresh_token" {
				stayNo(w, http.StatusBadRequest, "invalid_request", "bad request")
				return
			}
			if got := r.PostForm.Get("refresh_token"); got != s.a.refresh {
				stayNo(w, http.StatusUnauthorized, "invalid_grant", "invalid token "+got)
				return
			}
			tok := s.a.word("eyJ", []string{"+/="})
			s.a.last, s.a.newest = tok, time.Now().Add(time.Duration(s.a.life)*time.Second)
			s.a.good[tok] = s.a.newest
			s.a.refresh = s.a.word("1//", []string{"+/="})
			lookDataReply(w, http.StatusOK, map[string]any{
				"access_token":      tok,
				"issued_token_type": "urn:ietf:params:oauth:token-type:jwt",
				"token_type":        "Bearer",
				"expires_in":        s.a.life,
				"uid":               "u1",
				"refresh_token":     s.a.refresh,
			})
		})
		return true
	})

	s.instead(func(rw http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("alt") {
			return s.takes(rw, r)
		}
		s.a.sees(r, nil)
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		sent := slices.Compact(slices.Clone(s.sent))
		s.mu.Unlock()
		lookDataReply(rw, http.StatusInternalServerError, map[string]string{
			"error": "storage failed for " + strings.Join(sent, ", ") + ", form " + url.QueryEscape(token) + ", path " + url.PathEscape(token),
		})
		return true
	})

	// Single-page folder: listing succeeds, then the per-file signed-URL request fails
	// with an error containing the query- and path-escaped access token.
	file := s.a.file()
	asked := len(s.a.all())
	s.tokens()
	r := s.ask(false, file, "get", "-recursive", s.bucket, folder, filesWord("out"))
	if r.exit != 1 || len(s.a.all()) == asked || !strings.Contains(r.stdout, "not saved") {
		t.Errorf("get -recursive when download URL fails: %v (asked Auth API %d times), want exit 1 with per-file error", r, len(s.a.all())-asked)
	}

	// Multi-page folder where the second listing page rejects the first token with 401:
	// whether recursive get refreshes for listing or stops on 401, neither the old raw
	// token nor any newer or escaped token may be printed.
	s.add(fileB, []byte("second"), "text/plain")
	s.page = 1
	refusedPage := false
	s.first = func(_ http.ResponseWriter, token string, page int) bool {
		if page == 1 && !refusedPage {
			refusedPage = true
			s.ends(token)
		}
		return false
	}
	asked = len(s.a.all())
	s.tokens()
	r = s.ask(false, file, "get", "-recursive", s.bucket, folder, filesWord("out"))
	if r.exit != 1 || len(s.a.all()) == asked {
		t.Errorf("get -recursive after 401 on listing page: %v (asked Auth API %d times), want exit 1 after asking Auth API", r, len(s.a.all())-asked)
	}
}
