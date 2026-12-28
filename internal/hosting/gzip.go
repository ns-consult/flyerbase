package hosting

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sync/singleflight"
)

// gzipFrom is the size from which a file is compressed. A smaller one fits in
// a packet or two as it is.
const gzipFrom = 1024

// zipper compresses files, each one once for as long as its cache keeps it.
type zipper struct {
	files *lru
	now   singleflight.Group
}

func gzipKey(hash string) string { return hash + "-gzip" }

// known is the compressed form of a file if it was made before. It is nil for
// a file that doesn't get smaller.
func (z *zipper) known(f File) ([]byte, bool) { return z.files.get(gzipKey(f.Hash)) }

// zip is the compressed form of a file, or nil if that isn't smaller. It only
// asks for the file itself if it has to compress it.
func (z *zipper) zip(f File, body func(File) ([]byte, error)) ([]byte, error) {
	if b, ok := z.known(f); ok {
		return b, nil
	}
	// Not within Do: a browser that goes away would take the file from the
	// others that wait for it.
	whole, err := body(f)
	if err != nil {
		return nil, err
	}
	v, err, _ := z.now.Do(f.Hash, func() (any, error) {
		if b, ok := z.known(f); ok {
			return b, nil
		}
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(whole); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		var small []byte
		if buf.Len() < len(whole) {
			small = bytes.Clone(buf.Bytes()) // without the buffer's spare room, which the cache wouldn't count
		}
		z.files.add(gzipKey(f.Hash), small)
		return small, nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]byte), nil
}

// compressible says whether files of this type are text, or as easy to
// compress as text.
func compressible(contentType string) bool {
	t, _, _ := strings.Cut(contentType, ";")
	t = strings.ToLower(strings.TrimSpace(t))
	switch t {
	case "text/html", "text/css", "text/javascript", "text/plain", "text/xml",
		"application/javascript", "application/x-javascript", "application/json", "application/xml", "application/wasm":
		return true
	}
	// Such as image/svg+xml, application/xhtml+xml and application/manifest+json.
	return strings.HasSuffix(t, "+xml") || strings.HasSuffix(t, "+json")
}

// takesGzip reads Accept-Encoding. A browser that likes the file as it is
// better gets it so.
func takesGzip(h http.Header) bool {
	quality := map[string]float64{}
	for part := range strings.SplitSeq(strings.Join(h.Values("Accept-Encoding"), ","), ",") {
		coding, params, _ := strings.Cut(part, ";")
		coding = strings.ToLower(strings.TrimSpace(coding))
		if coding == "x-gzip" {
			coding = "gzip" // RFC 9110, 8.4.1.3
		}
		q := 1.0
		for param := range strings.SplitSeq(params, ";") {
			if k, v, ok := strings.Cut(param, "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				var err error
				if q, err = strconv.ParseFloat(strings.TrimSpace(v), 64); err != nil || !(q >= 0 && q <= 1) {
					q = 0
				}
			}
		}
		quality[coding] = max(q, quality[coding])
	}
	q, ok := quality["gzip"]
	if !ok {
		q = quality["*"]
	}
	return q > 0 && q >= quality["identity"]
}

// varyByEncoding adds Accept-Encoding to what the site's config says in Vary.
func varyByEncoding(h http.Header) {
	names := h.Values("Vary")
	for name := range strings.SplitSeq(strings.Join(names, ","), ",") {
		if name = strings.TrimSpace(name); name == "*" || strings.EqualFold(name, "Accept-Encoding") {
			return
		}
	}
	names = slices.DeleteFunc(slices.Clone(names), func(s string) bool { return strings.TrimSpace(s) == "" })
	h.Set("Vary", strings.Join(append(names, "Accept-Encoding"), ", "))
}

// hasETag says whether If-None-Match names this ETag. A cache that keeps both
// forms of a file asks with both, and one on the way may have made it weak.
func hasETag(h http.Header, etag string) bool {
	for tag := range strings.SplitSeq(strings.Join(h.Values("If-None-Match"), ","), ",") {
		if strings.TrimPrefix(strings.TrimSpace(tag), "W/") == etag {
			return true
		}
	}
	return false
}
