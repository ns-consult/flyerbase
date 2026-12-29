package query

import (
	"encoding/hex"
	"strings"
)

// ComparePaths orders two document paths the way Firestore orders resource
// names: segment by segment, and a path that is a prefix of another comes
// first. Segment strings compare by bytes (code point order). This is not
// the same as comparing the whole paths as text, which puts "a-2" before
// "a/x" because '-' < '/'.
func ComparePaths(a, b string) int {
	as := strings.Split(a, "/")
	bs := strings.Split(b, "/")
	n := len(as)
	if len(bs) < n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		if c := strings.Compare(as[i], bs[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(as) < len(bs):
		return -1
	case len(as) > len(bs):
		return 1
	}
	return 0
}

// pathOrderKey is a NUL-free encoding of p whose COLLATE "C" order is
// ComparePaths. Each UTF-8 byte b of a segment becomes b+2, written as two
// hex digits, and segments are joined by "01" (the byte 0x01). Encoded
// bytes are at least 0x02, so the separator sorts before any continuation
// of a segment, and a path that ends sorts before one that continues.
// Postgres text cannot hold a NUL, so bounds that contain one are encoded
// here before they are bound.
func pathOrderKey(p string) string {
	segs := strings.Split(p, "/")
	parts := make([]string, len(segs))
	for i, s := range segs {
		raw := []byte(s)
		enc := make([]byte, len(raw))
		for j, b := range raw {
			enc[j] = b + 2
		}
		parts[i] = hex.EncodeToString(enc)
	}
	return strings.Join(parts, "01")
}

// pathOrderSQL is the SQL expression of pathOrderKey(path).
const pathOrderSQL = `fb_path_order(path)`
