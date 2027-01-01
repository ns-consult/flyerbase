package boards

import (
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/front"
)

// maxAnswer is room for a page of documents.
const maxAnswer = 32 << 20

// accountCalls are those of the Auth API that the People page makes.
var accountCalls = []string{"list", "lookup", "setDisabled", "signOut", "delete"}

// asked says whether the Data, Files or People page makes such a call.
func asked(method, rest string, query url.Values) bool {
	if call, ok := strings.CutPrefix(rest, "auth/v1/accounts:"); ok {
		return method == http.MethodPost && slices.Contains(accountCalls, call)
	}
	if at, ok := strings.CutPrefix(rest, "v1/buckets/"); ok {
		switch method {
		case http.MethodGet: // of a file only its address
			return query.Get("alt") == "url" || strings.Count(at, "/") == 1 && strings.HasSuffix(at, "/objects")
		case http.MethodPut, http.MethodDelete:
			return true
		}
		return false
	}
	switch rest {
	case "v1/collections", "v1/buckets":
		return method == http.MethodGet
	case "v1/query":
		return method == http.MethodPost
	}
	return method != http.MethodPost && strings.HasPrefix(rest, "v1/documents/")
}

// appData hands what the Data, Files and People pages ask on to the services of one of the project's other
// environments, with the token that the service brought for it. Whether the person may is the
// service's to say, and what the token may the rules of that environment.
func (s *Server) appData(w http.ResponseWriter, r *http.Request, project string, _ *board) (any, error) {
	env, rest, token := r.PathValue("env"), r.PathValue("rest"), r.Header.Get(AppHeader)
	if token == "" {
		return nil, refusal{http.StatusForbidden, "only an owner of the app sees its data"}
	}
	if len(env) > 30 || strings.Contains(env, "--") || !projectName.MatchString(env) || env == s.Env {
		return nil, refusal{http.StatusNotFound, "no such environment"}
	}
	// The front has more behind it, and the token is good for that too.
	if !asked(r.Method, rest, r.URL.Query()) || path.Clean("/"+rest) != "/"+rest {
		return nil, refusal{http.StatusNotFound, "no such thing here"}
	}
	to := url.URL{Scheme: "http", Host: front.Label(project, env) + "." + s.Domain, Path: "/" + rest, RawQuery: r.URL.RawQuery}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, to.String(), r.Body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = r.ContentLength
	req.Header.Set("Authorization", "Bearer "+token)
	for _, h := range []string{"Content-Type", "If-Match", "If-None-Match"} {
		if v := r.Header.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	res, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(res.Body, maxAnswer))
	return nil, nil
}
