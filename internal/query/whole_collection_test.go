package query

import (
	"encoding/json"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/nulchar"
)

func wholeRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func wholeArgsHaveNUL(args []any) bool {
	for _, a := range args {
		switch v := a.(type) {
		case string:
			if nulchar.In(v) {
				return true
			}
		case []string:
			for _, s := range v {
				if nulchar.In(s) {
					return true
				}
			}
		default:
			if nulchar.In(v) {
				return true
			}
		}
	}
	return false
}

// TestWholeNameNULBoundsAndCursors checks that NUL characters are allowed in
// __name__ filter bounds and cursor paths (compiling to SQL with no NUL in
// bound arguments, matching and ordering in Firestore's segment order), while
// NUL remains refused in collection names, field filters, field paths, and
// cursor field values.
func TestWholeNameNULBoundsAndCursors(t *testing.T) {
	coll := wholeRand("sessions_")
	sibling := coll + "2"

	// 1. NUL in __name__ filter bounds: Normalize + Compile succeed with no NUL in SQL args.
	for _, tc := range []struct {
		name string
		f    Filter
	}{
		{"lt", Filter{Field: DocumentID, Op: OpLt, Value: coll + "\x00/__id-9223372036854775808__"}},
		{"le", Filter{Field: DocumentID, Op: OpLe, Value: coll + "/doc1\x00"}},
		{"gt", Filter{Field: DocumentID, Op: OpGt, Value: coll + "/\x00"}},
		{"ge", Filter{Field: DocumentID, Op: OpGe, Value: coll + "/\x00"}},
		{"eq", Filter{Field: DocumentID, Op: OpEq, Value: coll + "/a\x00"}},
		{"ne", Filter{Field: DocumentID, Op: OpNe, Value: coll + "/a\x00"}},
		{"in", Filter{Field: DocumentID, Op: OpIn, Value: []any{coll + "/a", coll + "/b\x00"}}},
		{"in-only-nul", Filter{Field: DocumentID, Op: OpIn, Value: []any{coll + "/b\x00"}}},
		{"not-in", Filter{Field: DocumentID, Op: OpNotIn, Value: []any{coll + "/b\x00"}}},
		{"nested-or", Filter{Or: []Filter{
			{Field: DocumentID, Op: OpLt, Value: coll + "/m\x00"},
			{Field: DocumentID, Op: OpGe, Value: coll + "/z\x00"},
		}}},
	} {
		q := Query{Collection: coll, Where: []Filter{tc.f}, Limit: 10}
		nq, err := q.Normalize()
		if err != nil {
			t.Fatalf("%s: Normalize failed: %v", tc.name, err)
		}
		compiled, err := Compile(nq, "documents", nil)
		if err != nil {
			t.Fatalf("%s: Compile failed: %v", tc.name, err)
		}
		if wholeArgsHaveNUL(compiled.Args) {
			t.Errorf("%s: Compile emitted NUL byte in SQL args %v", tc.name, compiled.Args)
		}
	}

	// 2. NUL in cursor Path: DecodeCursor + Normalize + Compile succeed with no NUL in SQL args.
	curTok := Cursor{Path: coll + "\x00/__id-9223372036854775808__"}.Encode()
	dec, err := DecodeCursor(curTok)
	if err != nil {
		t.Fatalf("DecodeCursor(path with NUL): %v", err)
	}
	if dec.Path != coll+"\x00/__id-9223372036854775808__" {
		t.Errorf("DecodeCursor path = %q, want NUL preserved", dec.Path)
	}
	for _, q := range []Query{
		{Collection: coll, StartAt: curTok, Limit: 10},
		{Collection: coll, StartAfter: curTok, Limit: 10},
	} {
		compiled, err := Compile(q, "documents", nil)
		if err != nil {
			t.Fatalf("Compile(cursor with NUL path): %v", err)
		}
		if wholeArgsHaveNUL(compiled.Args) {
			t.Errorf("Compile(cursor with NUL path) emitted NUL in SQL args %v", compiled.Args)
		}
	}

	// 3. Match with NUL bounds obeys Firestore segment order:
	// sessions/a and sessions/a/sub/x are < sessions\x00/..., while sessions2/a is not.
	boundQ, err := (Query{
		Collection: coll,
		Where: []Filter{
			{Field: DocumentID, Op: OpGe, Value: coll + "/\x00"},
			{Field: DocumentID, Op: OpLt, Value: coll + "\x00/__id-9223372036854775808__"},
		},
	}).Normalize()
	if err != nil {
		t.Fatalf("Normalize boundQ: %v", err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{coll + "/a", true},
		{coll + "/a/sub/x", true},
		{coll + "/z", true},
		{sibling + "/a", false},
	} {
		if got := Match(boundQ, Document{Path: tc.path, Data: map[string]any{}}); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	// Prefix bound on a single document id (doc1 vs doc1/sub/x vs doc10).
	docBoundQ, err := (Query{
		Collection: coll,
		Where: []Filter{
			{Field: DocumentID, Op: OpGe, Value: coll + "/doc1"},
			{Field: DocumentID, Op: OpLt, Value: coll + "/doc1\x00"},
		},
	}).Normalize()
	if err != nil {
		t.Fatalf("Normalize docBoundQ: %v", err)
	}
	for _, tc := range []struct {
		path string
		want bool
	}{
		{coll + "/doc1", true},
		{coll + "/doc1/sub/x", true},
		{coll + "/doc10", false},
		{coll + "/doc2", false},
	} {
		if got := Match(docBoundQ, Document{Path: tc.path, Data: map[string]any{}}); got != tc.want {
			t.Errorf("Match(docBound, %q) = %v, want %v", tc.path, got, tc.want)
		}
	}

	// 4. Compare orders document paths segment-by-segment (Firestore order),
	// so coll/a < coll/a/sub/x < coll/a-2 < coll/b < sibling/a.
	orderQ, err := (Query{Collection: coll, OrderBy: []Order{{Field: DocumentID, Direction: "asc"}}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{
		coll + "/a",
		coll + "/a/events/e1",
		coll + "/a/z_sub/z1",
		coll + "/a-2",
		coll + "/a-2/events/e1",
		coll + "/b",
		sibling + "/a",
	}
	gotOrder := slices.Clone(wantOrder)
	slices.Reverse(gotOrder)
	slices.SortFunc(gotOrder, func(a, b string) int {
		c, ok := Compare(orderQ, Document{Path: a, Data: map[string]any{}}, Document{Path: b, Data: map[string]any{}})
		if !ok {
			t.Fatalf("Compare(%q, %q) returned ok=false", a, b)
		}
		return c
	})
	if !slices.Equal(gotOrder, wantOrder) {
		t.Errorf("Compare order:\ngot:  %v\nwant: %v", gotOrder, wantOrder)
	}

	// 5. NUL is still refused everywhere else.
	badValCursor := Cursor{Values: []json.RawMessage{json.RawMessage(`"a\u0000"`)}, Path: coll + "/a"}.Encode()
	if _, err := DecodeCursor(badValCursor); !errors.Is(err, ErrInvalid) {
		t.Errorf("DecodeCursor(NUL in field value): got %v, want ErrInvalid", err)
	}
	if _, err := FieldPath("`a\x00b`"); !errors.Is(err, ErrInvalid) {
		t.Errorf("FieldPath(NUL): got %v, want ErrInvalid", err)
	}
	for _, tc := range []struct {
		name string
		q    Query
	}{
		{"collection-nul", Query{Collection: coll + "\x00"}},
		{"subcollection-nul", Query{Collection: coll + "/a\x00/sub"}},
		{"group-nul", Query{CollectionGroup: "items\x00"}},
		{"field-eq-nul", Query{Collection: coll, Where: []Filter{{Field: "title", Op: OpEq, Value: "a\x00"}}}},
		{"field-lt-nul", Query{Collection: coll, Where: []Filter{{Field: "title", Op: OpLt, Value: "a\x00"}}}},
		{"field-in-nul", Query{Collection: coll, Where: []Filter{{Field: "title", Op: OpIn, Value: []any{"ok", "a\x00"}}}}},
		{"field-or-nul", Query{Collection: coll, Where: []Filter{{Or: []Filter{{Field: "title", Op: OpEq, Value: "\x00"}}}}}},
		{"cursor-val-nul", Query{Collection: coll, OrderBy: []Order{{Field: "title"}}, StartAt: badValCursor}},
	} {
		_, err := tc.q.Normalize()
		if !errors.Is(err, ErrInvalid) || !strings.Contains(strings.ToUpper(err.Error()), "NUL") {
			t.Errorf("%s: Normalize got %v, want ErrInvalid mentioning NUL", tc.name, err)
		}
	}
}

func wholeClause(sql, start, end string) string {
	upper := strings.ToUpper(sql)
	i := strings.Index(upper, start)
	if i < 0 {
		return ""
	}
	rest := sql[i+len(start):]
	if end != "" {
		if j := strings.Index(strings.ToUpper(rest), end); j >= 0 {
			rest = rest[:j]
		}
	}
	return strings.TrimSpace(rest)
}

func wholeIsRawPathOrder(orderBy string) bool {
	s := strings.Join(strings.Fields(orderBy), " ")
	switch s {
	case "path", "path ASC", "path DESC",
		`path COLLATE "C"`, `path COLLATE "C" ASC`, `path COLLATE "C" DESC`:
		return true
	}
	return false
}

func wholeSameCompiled(a, b Compiled) bool {
	return a.SQL == b.SQL && reflect.DeepEqual(a.Args, b.Args)
}

func wholeCompileQ(t *testing.T, q Query) Compiled {
	t.Helper()
	nq, err := q.Normalize()
	if err != nil {
		t.Fatalf("Normalize(%+v): %v", q, err)
	}
	c, err := Compile(nq, "documents", nil)
	if err != nil {
		t.Fatalf("Compile(%+v): %v", q, err)
	}
	if wholeArgsHaveNUL(c.Args) {
		t.Fatalf("Compile(%+v) emitted NUL in args %v", q, c.Args)
	}
	return c
}

// TestWholeClosingSQLAndSemantics closes attack gaps in internal/query:
// verifies compiled SQL preserves segment order, NUL-distinct bounds and
// cursors (never stubbed, skipped, or NUL-stripped), full Match operators
// with NUL, and wider Compare (asc/desc and cursor application).
func TestWholeClosingSQLAndSemantics(t *testing.T) {
	coll := wholeRand("col_")
	sibling := coll + "2"
	group := wholeRand("grp_")

	// 1. Compiled SQL must use segment-aware path ordering (never stubbed or raw byte order).
	baseAsc := wholeCompileQ(t, Query{CollectionGroup: group, Limit: 10})
	baseDesc := wholeCompileQ(t, Query{CollectionGroup: group, OrderBy: []Order{{Field: DocumentID, Direction: "desc"}}, Limit: 10})
	for _, tc := range []struct {
		name     string
		compiled Compiled
		wantDesc bool
	}{
		{"group_asc", baseAsc, false},
		{"group_desc", baseDesc, true},
	} {
		orderBy := wholeClause(tc.compiled.SQL, "ORDER BY ", " LIMIT ")
		if orderBy == "" || !strings.Contains(orderBy, "path") {
			t.Fatalf("%s: missing path ORDER BY in SQL:\n%s", tc.name, tc.compiled.SQL)
		}
		if wholeIsRawPathOrder(orderBy) {
			t.Errorf("%s: ORDER BY %q uses raw byte order, which puts a-2 before a/sub/x in Postgres", tc.name, orderBy)
		}
		hasDesc := strings.Contains(strings.ToUpper(orderBy), "DESC")
		if hasDesc != tc.wantDesc {
			t.Errorf("%s: ORDER BY %q hasDesc=%v, want %v", tc.name, orderBy, hasDesc, tc.wantDesc)
		}
	}

	// 2. __name__ NUL bounds must not be dropped (true) or stripped of NUL in compiled SQL.
	baseColl := wholeCompileQ(t, Query{Collection: coll, Limit: 10})
	for _, tc := range []struct {
		name     string
		op       string
		nulVal   any
		plainVal any
		isRange  bool
	}{
		{"lt_coll_nul", OpLt, coll + "\x00/__id-9223372036854775808__", coll + "/__id-9223372036854775808__", true},
		{"lt_doc_nul", OpLt, coll + "/doc1\x00", coll + "/doc1", true},
		{"le_doc_nul", OpLe, coll + "/doc1\x00", coll + "/doc1", true},
		{"ge_coll_slash_nul", OpGe, coll + "/\x00", coll + "/", true},
		{"gt_doc_nul", OpGt, coll + "/doc1\x00", coll + "/doc1", true},
		{"eq_nul", OpEq, coll + "/a\x00", coll + "/a", false},
		{"ne_nul", OpNe, coll + "/a\x00", coll + "/a", false},
		{"in_only_nul", OpIn, []any{coll + "/b\x00"}, []any{coll + "/b"}, false},
		{"not_in_nul", OpNotIn, []any{coll + "/b\x00"}, []any{coll + "/b"}, false},
	} {
		qNul := Query{Collection: coll, Where: []Filter{{Field: DocumentID, Op: tc.op, Value: tc.nulVal}}, Limit: 10}
		qPlain := Query{Collection: coll, Where: []Filter{{Field: DocumentID, Op: tc.op, Value: tc.plainVal}}, Limit: 10}
		cNul := wholeCompileQ(t, qNul)
		cPlain := wholeCompileQ(t, qPlain)
		if wholeSameCompiled(cNul, cPlain) {
			t.Errorf("%s: NUL bound compiled identically to NUL-stripped bound:\nSQL: %s\nArgs: %v", tc.name, cNul.SQL, cNul.Args)
		}
		if tc.isRange {
			w := wholeClause(cNul.SQL, "WHERE ", " ORDER BY ")
			if wholeSameCompiled(cNul, baseColl) || !strings.Contains(w, "path") || len(cNul.Args) == 0 {
				t.Errorf("%s: NUL range bound was skipped or stubbed:\nSQL: %s\nArgs: %v", tc.name, cNul.SQL, cNul.Args)
			}
		} else if tc.op == OpEq || tc.op == OpIn {
			w := wholeClause(cNul.SQL, "WHERE ", " ORDER BY ")
			if wholeSameCompiled(cNul, baseColl) || strings.HasSuffix(strings.TrimSpace(w), "AND true") || strings.HasSuffix(strings.TrimSpace(w), "AND (true)") {
				t.Errorf("%s: impossible NUL equality/membership filter was turned into true:\nSQL: %s", tc.name, cNul.SQL)
			}
		}
	}

	// Non-NUL __name__ filter on a collection group must not use raw byte-order path COLLATE "C" <.
	cHyphen := wholeCompileQ(t, Query{CollectionGroup: group, Where: []Filter{{Field: DocumentID, Op: OpLt, Value: coll + "/a-2"}}, Limit: 10})
	if w := wholeClause(cHyphen.SQL, "WHERE ", " ORDER BY "); strings.Contains(w, `path COLLATE "C" <`) {
		t.Errorf("non-NUL __name__ < filter uses raw byte order (path COLLATE \"C\" <):\n%s", cHyphen.SQL)
	}

	// 3. NUL cursors must compile distinctly from non-NUL cursors and from no cursor, without binding "".
	curNul := Cursor{Path: coll + "/doc1\x00"}.Encode()
	curPlain := Cursor{Path: coll + "/doc1"}.Encode()
	for _, startAt := range []bool{false, true} {
		mk := func(tok string) Query {
			q := Query{Collection: coll, Limit: 10}
			if startAt {
				q.StartAt = tok
			} else {
				q.StartAfter = tok
			}
			return q
		}
		cNul := wholeCompileQ(t, mk(curNul))
		cPlain := wholeCompileQ(t, mk(curPlain))
		if wholeSameCompiled(cNul, baseColl) {
			t.Errorf("cursor(startAt=%v) with NUL compiled identically to query without cursor", startAt)
		}
		if wholeSameCompiled(cNul, cPlain) {
			t.Errorf("cursor(startAt=%v) with NUL compiled identically to NUL-stripped cursor:\nSQL: %s\nArgs: %v", startAt, cNul.SQL, cNul.Args)
		}
		for _, a := range cNul.Args {
			if s, ok := a.(string); ok && s == "" {
				t.Errorf("cursor(startAt=%v) with NUL bound empty string arg in %v", startAt, cNul.Args)
			}
		}
	}

	// 4. Match across all operators with NUL bounds, hyphenated ids, and mixed depths.
	mBound := coll + "/m\x00"
	docs := []string{
		coll + "/a",
		coll + "/a/events/e1",
		coll + "/a-2",
		coll + "/m",
		coll + "/m/sub/x",
		coll + "/m-2",
		coll + "/n",
		coll + "/z",
		sibling + "/a",
	}
	matchAll := func(f Filter) []string {
		q, err := (Query{Collection: coll, Where: []Filter{f}}).Normalize()
		if err != nil {
			t.Fatalf("Normalize(%+v): %v", f, err)
		}
		var out []string
		for _, p := range docs {
			if Match(q, Document{Path: p, Data: map[string]any{}}) {
				out = append(out, p)
			}
		}
		return out
	}
	wantLT := []string{coll + "/a", coll + "/a/events/e1", coll + "/a-2", coll + "/m", coll + "/m/sub/x"}
	wantGT := []string{coll + "/m-2", coll + "/n", coll + "/z", sibling + "/a"}
	if got := matchAll(Filter{Field: DocumentID, Op: OpLt, Value: mBound}); !slices.Equal(got, wantLT) {
		t.Errorf("Match(< %q) = %v, want %v", mBound, got, wantLT)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpLe, Value: mBound}); !slices.Equal(got, wantLT) {
		t.Errorf("Match(<= %q) = %v, want %v", mBound, got, wantLT)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpGt, Value: mBound}); !slices.Equal(got, wantGT) {
		t.Errorf("Match(> %q) = %v, want %v", mBound, got, wantGT)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpGe, Value: mBound}); !slices.Equal(got, wantGT) {
		t.Errorf("Match(>= %q) = %v, want %v", mBound, got, wantGT)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpLt, Value: coll + "/a-2"}); !slices.Equal(got, []string{coll + "/a", coll + "/a/events/e1"}) {
		t.Errorf("Match(< a-2) = %v, want [a, a/events/e1]", got)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpEq, Value: coll + "/a\x00"}); len(got) != 0 {
		t.Errorf("Match(== a\\x00) = %v, want empty", got)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpNe, Value: coll + "/a\x00"}); !slices.Equal(got, docs) {
		t.Errorf("Match(!= a\\x00) = %v, want all docs", got)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpIn, Value: []any{coll + "/a", coll + "/m\x00"}}); !slices.Equal(got, []string{coll + "/a"}) {
		t.Errorf("Match(in [a, m\\x00]) = %v, want [a]", got)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpIn, Value: []any{coll + "/m\x00"}}); len(got) != 0 {
		t.Errorf("Match(in [m\\x00]) = %v, want empty", got)
	}
	if got := matchAll(Filter{Field: DocumentID, Op: OpNotIn, Value: []any{coll + "/a", coll + "/m\x00"}}); !slices.Equal(got, docs[1:]) {
		t.Errorf("Match(not-in [a, m\\x00]) = %v, want %v", got, docs[1:])
	}

	// 5. Compare across deeper paths, descending order, and applying a decoded NUL cursor.
	wantWide := []string{
		coll + "/a",
		coll + "/a/e/1",
		coll + "/a/e/1/deep/d1",
		coll + "/a/e/1-2",
		coll + "/a/z/1",
		coll + "/a-1",
		coll + "/a-1/sub/s1",
		coll + "/a-2",
		coll + "/m",
		coll + "/m/sub/x",
		coll + "/m-2",
		sibling + "/a",
		sibling + "/a/sub/x",
	}
	ascQ, err := (Query{CollectionGroup: group, OrderBy: []Order{{Field: DocumentID, Direction: "asc"}}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	descQ, err := (Query{CollectionGroup: group, OrderBy: []Order{{Field: DocumentID, Direction: "desc"}}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	gotAsc := slices.Clone(wantWide)
	slices.Reverse(gotAsc)
	slices.SortFunc(gotAsc, func(a, b string) int {
		c, ok := Compare(ascQ, Document{Path: a, Data: map[string]any{}}, Document{Path: b, Data: map[string]any{}})
		if !ok {
			t.Fatalf("Compare asc(%q, %q) ok=false", a, b)
		}
		return c
	})
	if !slices.Equal(gotAsc, wantWide) {
		t.Errorf("Compare asc:\ngot:  %v\nwant: %v", gotAsc, wantWide)
	}
	gotDesc := slices.Clone(wantWide)
	slices.SortFunc(gotDesc, func(a, b string) int {
		c, ok := Compare(descQ, Document{Path: a, Data: map[string]any{}}, Document{Path: b, Data: map[string]any{}})
		if !ok {
			t.Fatalf("Compare desc(%q, %q) ok=false", a, b)
		}
		return c
	})
	wantDesc := slices.Clone(wantWide)
	slices.Reverse(wantDesc)
	if !slices.Equal(gotDesc, wantDesc) {
		t.Errorf("Compare desc:\ngot:  %v\nwant: %v", gotDesc, wantDesc)
	}

	// Apply decoded NUL cursor coll+"/a\x00" against wantWide.
	decCur, err := DecodeCursor(Cursor{Path: coll + "/a\x00"}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	var afterCur []string
	for _, p := range wantWide {
		c, ok := Compare(ascQ, Document{Path: p, Data: map[string]any{}}, Document{Path: decCur.Path, Data: map[string]any{}})
		if !ok {
			t.Fatalf("Compare with cursor failed on %q", p)
		}
		if c > 0 {
			afterCur = append(afterCur, p)
		}
	}
	wantAfterCur := []string{
		coll + "/a-1",
		coll + "/a-1/sub/s1",
		coll + "/a-2",
		coll + "/m",
		coll + "/m/sub/x",
		coll + "/m-2",
		sibling + "/a",
		sibling + "/a/sub/x",
	}
	if !slices.Equal(afterCur, wantAfterCur) {
		t.Errorf("cursor > %q kept:\ngot:  %v\nwant: %v", decCur.Path, afterCur, wantAfterCur)
	}
}
