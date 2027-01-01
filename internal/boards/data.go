package boards

import (
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/ns-consult/flyerbase/internal/front"
)

// maxAnswer is room for a page of documents.
const maxAnswer = 32 << 20

// appData hands what the Data page asks on to the Data API of one of the project's other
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
	// The front has more than the Data API behind it, and the token is good for that too.
	_, isDocument := strings.CutPrefix(rest, "documents/")
	known := r.Method == http.MethodGet && rest == "collections" || r.Method == http.MethodPost && rest == "query" || r.Method != http.MethodPost && isDocument
	if !known || path.Clean("/"+rest) != "/"+rest {
		return nil, refusal{http.StatusNotFound, "no such thing here"}
	}
	to := url.URL{Scheme: "http", Host: front.Label(project, env) + "." + s.Domain, Path: "/v1/" + rest, RawQuery: r.URL.RawQuery}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, to.String(), r.Body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = r.ContentLength
	req.Header.Set("Authorization", "Bearer "+token)
	for _, h := range []string{"Content-Type", "If-Match"} {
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
