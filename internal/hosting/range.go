package hosting

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// span is the one range of a file that a request asks for, as in RFC 9110,
// 14.1.2.
type span struct {
	first, last int64 // last is -1 for a range that goes to the end
	suffix      int64 // or the last so many bytes, and -1 for one of the others
}

// askedSpan is the range that a request for the file with this ETag asks for.
// There is none, and the whole file goes out, if the range can't be read, if
// there are several, or if If-Range names another file.
func askedSpan(r *http.Request, etag string) (span, bool) {
	ranges := r.Header.Values("Range")
	if r.Method != http.MethodGet || len(ranges) != 1 {
		return span{}, false
	}
	if _, conditional := r.Header["If-Range"]; conditional && r.Header.Get("If-Range") != etag {
		return span{}, false
	}
	unit, spec, _ := strings.Cut(ranges[0], "=")
	first, last, ok := strings.Cut(strings.Trim(spec, " \t"), "-")
	if !ok || !strings.EqualFold(strings.Trim(unit, " \t"), "bytes") {
		return span{}, false
	}
	if first == "" {
		n, ok := position(last)
		return span{suffix: n}, ok
	}
	s := span{last: -1, suffix: -1}
	if s.first, ok = position(first); !ok {
		return span{}, false
	}
	if last != "" {
		if s.last, ok = position(last); !ok || s.last < s.first {
			return span{}, false
		}
	}
	return s, true
}

// position reads a number of only digits. One that is too large for an int64
// is the largest one, which is behind the end of every file too.
func position(s string) (int64, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, _ := strconv.ParseInt(s, 10, 64)
	return n, true
}

// of is where the range begins in a file of this size, and where it ends,
// which is one behind its last byte. It is false for one that begins behind
// the file, and an empty file has no part at all.
func (s span) of(size int64) (from, to int64, ok bool) {
	if s.suffix >= 0 {
		return max(0, size-s.suffix), size, s.suffix > 0 && size > 0
	}
	if s.first >= size {
		return 0, 0, false
	}
	if s.last < 0 || s.last >= size {
		return s.first, size, true
	}
	return s.first, s.last + 1, true
}

// sendSpan answers with a part of the file.
func sendSpan(w http.ResponseWriter, f File, body []byte, s span) {
	h := w.Header()
	from, to, ok := s.of(int64(len(body)))
	if !ok {
		// These are about the file, and this answer is not one of it.
		h.Del("Cache-Control")
		h.Del("Content-Encoding")
		h.Del("ETag")
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
		http.Error(w, "the file ends before this range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	h.Set("Content-Type", f.ContentType)
	h.Set("Content-Length", strconv.FormatInt(to-from, 10))
	h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(body)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(body[from:to])
}
