package hosting

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
)

// Under reserved, Firebase Hosting has addresses of its own on every site. Of
// those, a release with a firebaseConfig has these two.
const (
	reserved     = "/__/"
	settingsJSON = "/__/firebase/init.json"
	settingsJS   = "/__/firebase/init.js"
)

// parseSettings reads a firebaseConfig: an object with nothing but texts.
func parseSettings(raw json.RawMessage) (map[string]string, error) {
	var given map[string]json.RawMessage
	if err := json.Unmarshal(raw, &given); err != nil || given == nil {
		return nil, fmt.Errorf("%w: site config: firebaseConfig must be an object", ErrInvalid)
	}
	out := make(map[string]string, len(given))
	for _, k := range slices.Sorted(maps.Keys(given)) {
		var v *string
		if err := json.Unmarshal(given[k], &v); err != nil || v == nil {
			return nil, fmt.Errorf("%w: site config: firebaseConfig: %q must be a text", ErrInvalid, k)
		}
		out[k] = *v
	}
	return out, nil
}

// settings is what the release answers at a path with its firebaseConfig, if
// the path is one of the two for it and the site has no file there.
func (m *loaded) settings(urlPath string) (File, []byte, bool) {
	if m.Config == nil || m.Config.FirebaseConfig == nil || strings.HasSuffix(urlPath, "/") {
		return File{}, nil, false
	}
	p := path.Clean("/" + urlPath)
	if _, own := m.Files[p]; own || p != settingsJSON && p != settingsJS {
		return File{}, nil, false
	}
	// This also escapes what a script or a page could trip over, such as </script>.
	body, _ := json.Marshal(m.Config.FirebaseConfig)
	typ := "application/json"
	if p == settingsJS {
		typ = "text/javascript; charset=utf-8"
		body = fmt.Appendf(nil, `if (typeof firebase === "undefined") {
  throw new Error("Load the Firebase SDK before %s.");
}
firebase.initializeApp(%s);
`, settingsJS, body)
	}
	sum := sha256.Sum256(body)
	return File{Hash: hex.EncodeToString(sum[:]), Size: int64(len(body)), ContentType: typ}, body, true
}

// sendSettings sends what settings made. The config's headers count here too,
// but for those that say how long to keep it or how it is encoded: the next
// release can have other settings.
func (m *loaded) sendSettings(w http.ResponseWriter, r *http.Request, b backend, f File, body []byte) {
	if !readsOnly(w, r) {
		return
	}
	h := w.Header()
	m.rules.header(path.Clean("/"+r.URL.Path), h)
	for _, k := range []string{"Expires", "Content-Encoding", "CDN-Cache-Control", "Surrogate-Control"} {
		h.Del(k)
	}
	h.Set("Cache-Control", "no-cache")
	b.body = func(File) ([]byte, error) { return body, nil }
	b.send(w, r, f, http.StatusOK)
}

// keepsReserved says whether a path is one that no rewrite may answer: with a
// firebaseConfig, all that is under /__/.
func (m *loaded) keepsReserved(urlPath string) bool {
	return m.Config != nil && m.Config.FirebaseConfig != nil && strings.HasPrefix(path.Clean("/"+urlPath)+"/", reserved)
}
