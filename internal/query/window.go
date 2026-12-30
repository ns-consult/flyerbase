package query

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
)

// InWindow reports whether d, which matches q, may be between q's start cursor
// and until, a cursor of the same query ("": no end). It says yes when only the
// database could tell. q is normalized.
func InWindow(q Query, d Document, until string) (bool, error) {
	if tok := q.StartAt + q.StartAfter; tok != "" {
		c, known, err := q.compareCursor(d, tok)
		if err != nil {
			return false, err
		}
		if known && (c < 0 || c == 0 && q.StartAfter != "") {
			return false, nil
		}
	}
	if until == "" {
		return true, nil
	}
	c, known, err := q.compareCursor(d, until)
	return !known || c <= 0, err
}

// compareCursor orders d against a cursor's position, as Compare does. A cursor
// made of values alone has a path that is no document's, before or after all of
// them: known is false for a document with those very values.
func (q Query) compareCursor(d Document, tok string) (c int, known bool, err error) {
	cur, err := DecodeCursor(tok)
	if err != nil {
		return 0, false, err
	}
	fields := q.FieldOrders()
	if len(cur.Values) != len(fields) {
		return 0, false, fmt.Errorf("%w: cursor does not match the query's order", ErrInvalid)
	}
	at := make([]any, len(fields))
	for i, raw := range cur.Values {
		if err := event.Unmarshal(raw, &at[i]); err != nil {
			return 0, false, fmt.Errorf("%w: bad cursor", ErrInvalid)
		}
		if slices.Contains(cur.Doubles, i) {
			at[i] = typed(at[i], typeDouble)
		}
	}
	c, known = compareKeys(q, d.orderKeys(q), at, d.Path, d.Path)
	if c != 0 || !known {
		return c, known, nil
	}
	if !q.names(cur.Path) {
		return 0, false, nil
	}
	c = q.ComparePaths(d.Path, cur.Path)
	if q.PathDesc() {
		c = -c
	}
	return c, true, nil
}

// names reports whether a cursor's path is a document's that q may return.
func (q Query) names(p string) bool {
	segs := strings.Split(p, "/")
	return len(segs)%2 == 0 && !slices.Contains(segs, "") && segs[len(segs)-1] != "\U0010FFFF" && q.Scope(p)
}
