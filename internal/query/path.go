package query

import (
	"regexp"
	"strconv"
	"strings"
)

// numericID is a document id that Firestore keeps for a number: __id7__.
var numericID = regexp.MustCompile(`^__id(0|-?[1-9][0-9]{0,18})__$`)

// pathKey is the key that orders a document path as Firestore does, segment by
// segment, so that a/b/c/d comes before a/b-2: compared by bytes, a key ends
// lower than it goes on, a separator is \x01, and nothing in a segment is as low.
// So a segment's \x01 and \x02 have a \x02 before them. Ids that stand for a
// number come first, by the number. It is fb_path, and also takes the NUL that
// a query's bound may have, which no stored path holds.
func pathKey(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if n, ok := idNumber(s); ok {
			d := strconv.FormatUint(uint64(n)^1<<63, 10)
			segs[i] = "\x01" + strings.Repeat("0", 20-len(d)) + d
			continue
		}
		segs[i] = keyEscaper.Replace(s)
	}
	return strings.Join(segs, "\x01")
}

var keyEscaper = strings.NewReplacer("\x00", "\x02\x00", "\x01", "\x02\x01", "\x02", "\x02\x02")

func idNumber(id string) (int64, bool) {
	m := numericID.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return n, err == nil
}

// boundKey is the key of a path that a query is bounded by, for SQL. With a NUL
// in the path no stored key equals the path's, and between says so: key is then
// the lowest that a path after it can have.
func boundKey(p string) (key string, between bool) {
	key = pathKey(p)
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[:i] + "\x01", true
	}
	return key, false
}

// inCollection tells whether p is a path of a document in the one collection
// that q reads. Among them the path itself is the order's key, as an index
// holds it.
func (q Query) inCollection(p string) bool {
	id, ok := strings.CutPrefix(p, q.Collection+"/")
	return ok && !q.IsGroup() && !strings.ContainsAny(id, "/\x00")
}

// ComparePaths orders two document paths as q orders the documents, but for its
// direction.
func (q Query) ComparePaths(a, b string) int {
	if q.inCollection(a) && q.inCollection(b) {
		return strings.Compare(a, b)
	}
	return strings.Compare(pathKey(a), pathKey(b))
}
