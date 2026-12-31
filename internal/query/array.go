package query

import (
	"fmt"
	"slices"
	"strings"
)

// An index with an array (Index.Contains) serves array-contains together with equality
// filters and an order. A btree has one entry per document, so it can't hold each of an
// array's elements. Such an index is a table beside the generation's, with a row for each
// element of each document, and a btree on it that starts with the element. A trigger on
// the generation's table keeps the rows. A query reads them in order, looks up each
// document, and checks all of its filters there again.
//
// The rows hold a hash of the element, which is alike for equal JSON values. Another
// element with the same hash costs a lookup and no more.

// arrayIndexPrefix is IndexPrefix for indexes with an array.
const arrayIndexPrefix = "ixa_"

// The columns of an index's table. No column of a generation has such a name.
const (
	arrayPath  = "x_path"
	arrayHash  = "x_elem"
	arrayColl  = "x_coll"
	arrayPlace = "x_place" // the path as the order's last key
)

func arrayKeys(i int) keys {
	return keys{fmt.Sprintf("x_r%d", i), fmt.Sprintf("x_k%d", i), fmt.Sprintf("x_v%d", i)}
}

// ArrayTable is the table of an index with an array on a generation's table.
func ArrayTable(table string, ix Index) string { return table + "_" + ix.Name() + "_t" }

func arrayFunction(table string, ix Index) string { return table + "_" + ix.Name() + "_f" }

// ArrayIndex is what makes and drops an index with an array or a vector.
type ArrayIndex struct {
	// Create makes the empty table and the trigger. From then on every write keeps it.
	Create string
	// Fill adds the rows of the documents with the paths in $1. The caller locks them.
	Fill string
	// Index makes the btree. A query uses the index as soon as that is valid.
	Index string
	// Drop drops everything.
	Drop string
}

// ArrayIndexDDL returns the statements for ix, which has an array or a vector, on a
// generation's table. For a vector, vectorType is the name of pgvector's type.
func ArrayIndexDDL(table string, ix Index, vectorType string) (ArrayIndex, error) {
	lit := groupLiteral(ix.Group)
	if lit == "" || !ix.HasTable() || len(ix.Fields) == 0 && ix.Vector == "" {
		return ArrayIndex{}, fmt.Errorf("%w: index %s", ErrInvalid, ix)
	}
	segs, err := FieldPath(ix.Contains + ix.Vector) // it has one of them
	if err != nil {
		return ArrayIndex{}, err
	}
	arr := "(data #> " + pathLiteral(segs) + ")"
	place := "path"
	if ix.GroupScope {
		place = "fb_path(path)"
	}
	cols := []string{arrayPath + " text NOT NULL", arrayHash + " bigint NOT NULL",
		arrayColl + ` text COLLATE "C" NOT NULL`, arrayPlace + ` text COLLATE "C" NOT NULL`}
	names := []string{arrayPath, arrayHash, arrayColl, arrayPlace}
	vals := []string{"path", "jsonb_hash_extended(e, 0)", "collection", place}
	where := []string{"NOT deleted"}
	entry := []string{arrayHash}
	if !ix.GroupScope {
		entry = append(entry, arrayColl)
	}
	// What the rows of a document come from: a write that leaves it alone costs nothing.
	from := func(row string) []string {
		return []string{row + ".deleted", row + ".data #> " + pathLiteral(segs)}
	}
	older, newer := from("OLD"), from("NEW")
	dir := ""
	for i, f := range ix.Fields {
		k, err := fieldKeys(f.Field)
		if err != nil {
			return ArrayIndex{}, err
		}
		x, _ := fieldExpr(f.Field)
		s, _ := FieldPath(f.Field)
		c := arrayKeys(i)
		cols = append(cols, c.rank+" int NOT NULL", c.key+` text COLLATE "C" NOT NULL`, c.val+" jsonb NOT NULL")
		names = append(names, c.rank, c.key, c.val)
		vals = append(vals, k.rank, k.key, k.val)
		where = append(where, x+" IS NOT NULL")
		dir = ""
		if f.Desc() {
			dir = " DESC"
		}
		entry = append(entry, c.rank+dir, c.key+dir, c.val+dir)
		for _, r := range []struct {
			row string
			to  *[]string
		}{{"OLD", &older}, {"NEW", &newer}} {
			*r.to = append(*r.to, r.row+".data #> "+pathLiteral(s), r.row+".types ->> "+textLiteral(typeKey(f.Field)))
		}
	}
	t, fn := ArrayTable(table, ix), arrayFunction(table, ix)
	elems := fmt.Sprintf("jsonb_array_elements(CASE WHEN jsonb_typeof(%[1]s) = 'array' THEN %[1]s ELSE '[]' END) e", arr)
	more := ""
	if ix.Vector == "" {
		entry = append(entry, arrayPlace+dir)
	} else {
		v := vectorTable(ix, arr, vectorType)
		cols, names = append(cols, v.column), append(names, vectorCopy)
		vals[1] = "0"
		vals = append(vals, v.value)
		where, entry = append(where, v.where), entry[1:]
		elems = "(SELECT) e"
		more = fmt.Sprintf(`ALTER TABLE %[1]s ALTER COLUMN %[2]s SET STORAGE MAIN;
			CREATE INDEX %[1]s_odd ON %[1]s (%[3]s) WHERE %[2]s IS NULL;`, t, vectorCopy, arrayColl)
	}
	distinct := "DISTINCT "
	if ix.Vector != "" { // one row for each document
		distinct = ""
	}
	rows := func(from string) string {
		return fmt.Sprintf(`SELECT `+distinct+`%s
			FROM %s, %s
			WHERE %s`, strings.Join(vals, ", "), from, elems, strings.Join(where, " AND "))
	}
	var set, was, now []string
	for _, n := range names[2:] {
		set = append(set, n+" = excluded."+n)
		if n != vectorCopy { // pgvector's operators aren't on the search path
			was, now = append(was, "t."+n), append(now, "excluded."+n)
		}
	}
	differ := fmt.Sprintf("(%s) IS DISTINCT FROM (%s)", strings.Join(was, ", "), strings.Join(now, ", "))
	if ix.Vector != "" { // the trigger has seen that something is new
		differ = "true"
	}
	list := strings.Join(names, ", ")
	// A session keeps the function's plans. One made while the table was empty would read
	// all of it at each write once it is large, hence enable_seqscan.
	return ArrayIndex{
		Create: fmt.Sprintf(`
			CREATE TABLE %[1]s (%[2]s, PRIMARY KEY (%[3]s, %[4]s));
			CREATE FUNCTION %[5]s() RETURNS trigger LANGUAGE plpgsql
				SET search_path FROM CURRENT SET enable_seqscan = off SET jit = off AS $fb$
			BEGIN
				IF TG_OP = 'DELETE' THEN
					DELETE FROM %[1]s WHERE %[3]s = OLD.path;
					RETURN NULL;
				ELSIF TG_OP = 'UPDATE' THEN
					IF (%[6]s) IS NOT DISTINCT FROM (%[7]s) THEN
						RETURN NULL;
					END IF;
				END IF;
				WITH n (%[8]s) AS MATERIALIZED (%[9]s),
				gone AS (DELETE FROM %[1]s WHERE %[3]s = NEW.path AND %[4]s NOT IN (SELECT %[4]s FROM n))
				INSERT INTO %[1]s AS t (%[8]s) SELECT %[8]s FROM n
				ON CONFLICT (%[3]s, %[4]s) DO UPDATE SET %[10]s WHERE %[11]s;
				RETURN NULL;
			END $fb$;
			CREATE TRIGGER %[5]s AFTER INSERT OR UPDATE ON %[12]s
				FOR EACH ROW WHEN (NEW.%[13]s = %[14]s) EXECUTE FUNCTION %[5]s();
			CREATE TRIGGER %[5]sd AFTER DELETE ON %[12]s
				FOR EACH ROW WHEN (OLD.%[13]s = %[14]s) EXECUTE FUNCTION %[5]s();
			%[15]s`,
			t, strings.Join(cols, ", "), arrayPath, arrayHash, fn,
			strings.Join(older, ", "), strings.Join(newer, ", "), list,
			rows("(SELECT NEW.path, NEW.collection, NEW.data, NEW.types, NEW.deleted) d (path, collection, data, types, deleted)"),
			strings.Join(set, ", "), differ, table, GroupColumn, lit, more),
		Fill: fmt.Sprintf(`INSERT INTO %s (%s) %s AND path = ANY($1) ON CONFLICT DO NOTHING`, t, list, rows(table+" d")),
		Index: fmt.Sprintf(`CREATE INDEX CONCURRENTLY %s_%s ON %s (%s) INCLUDE (%s)`,
			table, ix.Name(), t, strings.Join(entry, ", "), arrayPath),
		Drop: fmt.Sprintf(`DROP FUNCTION IF EXISTS %s CASCADE; DROP TABLE IF EXISTS %s`, fn, t),
	}, nil
}

// ServingArray returns the index among have, all with an array, that can serve a
// normalized query in its order, or false.
func ServingArray(q Query, have []Index) (Index, bool) {
	conj, ok := arrayQuery(q)
	if !ok {
		return Index{}, false
	}
	need := Need{Index: Index{Group: q.Group(), GroupScope: q.IsGroup()}}
	eq := eqFields(conj)
	need.EqCount = len(eq)
	for _, f := range eq {
		need.Fields = append(need.Fields, Order{Field: f, Direction: "asc"})
	}
	for _, o := range q.FieldOrders() {
		if !slices.Contains(eq, o.Field) {
			need.Fields = append(need.Fields, o)
		}
	}
	for _, ix := range have {
		if _, ok := containsFilter(conj, ix.Contains); !ok {
			continue
		}
		ordered := ix
		ordered.Contains = ""
		if fields, ok := ordered.partOf(need); ok && len(fields) == need.EqCount {
			return ix, true
		}
	}
	return Index{}, false
}

// arrayQuery returns q's filters if an index with an array could serve it.
func arrayQuery(q Query) ([]Filter, bool) {
	ds := q.Disjuncts()
	if q.Nearest != nil || len(ds) != 1 || len(q.FieldOrders()) == 0 {
		return nil, false
	}
	ok := slices.ContainsFunc(ds[0], func(f Filter) bool { return f.Op == OpArrayContains && !isNaN(f.Value) })
	return ds[0], ok
}

func containsFilter(conj []Filter, field string) (Filter, bool) {
	i := slices.IndexFunc(conj, func(f Filter) bool {
		return f.Op == OpArrayContains && f.Field == field && !isNaN(f.Value)
	})
	if i < 0 {
		return Filter{}, false
	}
	return conj[i], true
}

// CompileArray is Compile for a query that ix, which has an array, serves
// (ServingArray). table is the generation's own table.
//
// Postgres has to read ix's rows in order and to look up each document. It can't know
// how few that is, so the caller turns off its other ways (enable_sort and
// enable_bitmapscan).
func CompileArray(q Query, table string, ix Index, extra Pred) (Compiled, error) {
	q, err := q.Normalize()
	if err != nil {
		return Compiled{}, err
	}
	conj, _ := arrayQuery(q)
	contains, ok := containsFilter(conj, ix.Contains)
	if !ok {
		return Compiled{}, fmt.Errorf("%w: %s doesn't serve this query", ErrInvalid, ix)
	}
	p, err := compileParts(q, extra)
	if err != nil {
		return Compiled{}, err
	}
	b := p.b
	col := map[string]keys{}
	for i, f := range ix.Fields {
		col[f.Field] = arrayKeys(i)
	}
	el, _ := spelled(contains.Value)
	j, err := b.jsonArg(el)
	if err != nil {
		return Compiled{}, err
	}
	where := []string{arrayHash + " = jsonb_hash_extended(" + j + ", 0)"}
	if !ix.GroupScope {
		where = append(where, arrayColl+" = "+b.arg(q.Collection))
	}
	// Each of these follows from a condition on the document, which stays. They say where
	// in the index to start and to stop.
	for _, f := range conj {
		k, ok := col[f.Field]
		if !ok {
			continue
		}
		switch f.Op {
		case OpEq:
			_, v, err := b.valueSQL(f.Value)
			if err != nil {
				return Compiled{}, err
			}
			where = append(where, fmt.Sprintf("%s = %s AND %s = %s AND %s = %s", k.rank, v.rank, k.key, v.key, k.val, v.val))
		case OpLt, OpLe, OpGt, OpGe:
			if isNaN(f.Value) {
				continue
			}
			_, v, err := b.valueSQL(f.Value)
			if err != nil {
				return Compiled{}, err
			}
			where = append(where, fmt.Sprintf("%s = %s AND (%[1]s, %[3]s, %[4]s) %[5]s= (%[2]s, %[6]s, %[7]s)",
				k.rank, v.rank, k.key, k.val, f.Op[:1], v.key, v.val))
		}
	}
	// An order by a field that an equality filter pins says nothing.
	var ks []sortKey
	var from []string
	for i, o := range p.fields {
		if slices.Contains(eqFields(conj), o.Field) {
			continue
		}
		k, ok := col[o.Field]
		if !ok {
			return Compiled{}, fmt.Errorf("%w: %s doesn't serve this query", ErrInvalid, ix)
		}
		ks = append(ks, sortKey{k.rank, o.Desc()}, sortKey{k.key, o.Desc()}, sortKey{k.val, o.Desc()})
		if p.cursor != nil {
			from = append(from, p.cursor[3*i:3*i+3]...)
		}
	}
	ks = append(ks, sortKey{arrayPlace, q.PathDesc()})
	if p.cursor != nil {
		from = append(from, p.cursor[len(p.cursor)-1])
		// As far as all go one way, a comparison of rows is where the page starts. The
		// document's own condition says whether the cursor's place is on the page.
		n := 1
		for n < len(ks) && ks[n].desc == ks[0].desc {
			n++
		}
		exprs := make([]string, n)
		for i, k := range ks[:n] {
			exprs[i] = k.expr
		}
		op := ">="
		if ks[0].desc {
			op = "<="
		}
		where = append(where, "("+strings.Join(exprs, ", ")+") "+op+" ("+strings.Join(from[:n], ", ")+")")
	}
	sql := fmt.Sprintf(`SELECT %s FROM %s x CROSS JOIN LATERAL (SELECT * FROM %s WHERE path = %s OFFSET 0) d WHERE %s ORDER BY %s LIMIT %d`,
		strings.Join(p.cols, ", "), ArrayTable(table, ix), table, arrayPath,
		strings.Join(append(where, p.where...), "\n  AND "), strings.Join(orderSQL(ks), ", "), q.Limit)
	return Compiled{SQL: sql, Args: b.args, OrderBy: p.fields}, nil
}
