package query

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

// Index is a declared composite index on a collection group: every
// collection whose last path segment is Group.
//
// Equality filters are served by the generation's GIN index on data, and a
// query with a single order and no other filters needs nothing more. Any
// query that orders by two fields, or combines an equality filter with an
// order, needs a composite index, as in Firestore, or several that serve it together
// (serve).
type Index struct {
	Group  string
	Fields []Order
	// GroupScope marks an index for collection group queries (queryScope
	// COLLECTION_GROUP). Otherwise it serves queries on one collection of
	// the group.
	GroupScope bool
	// Contains, if set, is an array field whose elements lead the index, for
	// array-contains (array.go).
	Contains string `json:",omitempty"`
	// Vector, if set, is a field with vectors of Dimension numbers, for nearest queries
	// (vector.go). Fields are then ones that such a query filters by equality.
	Vector    string `json:",omitempty"`
	Dimension int    `json:",omitempty"`
}

// HasTable reports whether the index is a table beside the generation's: one with an
// array or a vector.
func (ix Index) HasTable() bool { return ix.Contains != "" || ix.Vector != "" }

// Query scopes in firestore.indexes.json.
const (
	ScopeCollection      = "COLLECTION"
	ScopeCollectionGroup = "COLLECTION_GROUP"
)

// IndexFile is the Firebase CLI's firestore.indexes.json format, so existing
// projects can bring their index definitions.
type IndexFile struct {
	Indexes []struct {
		CollectionGroup string `json:"collectionGroup"`
		QueryScope      string `json:"queryScope,omitempty"`
		Fields          []struct {
			FieldPath   string `json:"fieldPath"`
			Order       string `json:"order,omitempty"`
			ArrayConfig string `json:"arrayConfig,omitempty"`
			// VectorConfig makes it a vector index, for findNearest.
			VectorConfig json.RawMessage `json:"vectorConfig,omitempty"`
		} `json:"fields"`
	} `json:"indexes"`
	// FieldOverrides replace the automatic indexes of single fields.
	FieldOverrides []struct {
		CollectionGroup string `json:"collectionGroup"`
		FieldPath       string `json:"fieldPath"`
		TTL             bool   `json:"ttl,omitempty"`
		Indexes         []struct {
			Order        string          `json:"order,omitempty"`
			ArrayConfig  string          `json:"arrayConfig,omitempty"`
			VectorConfig json.RawMessage `json:"vectorConfig,omitempty"`
			QueryScope   string          `json:"queryScope,omitempty"`
		} `json:"indexes"`
	} `json:"fieldOverrides"`
}

// IndexConfig is what an index file says.
type IndexConfig struct {
	Indexes []Index
	// Arrays are the file's indexes that have an array field beside ordered ones, and
	// those with a vector. The ordered fields beside an array are in Indexes too, for
	// queries without array-contains.
	Arrays []Index
	// Warnings name what the file has that has no effect here.
	Warnings []string
	// Revision is the SHA-256 of the file.
	Revision string
	// overrides has, by group and field ("*" for all other fields), the scopes for which
	// the file keeps an ordered index.
	overrides map[[2]string]keptScopes
}

// All are the ordered indexes and those with an array or a vector.
func (c IndexConfig) All() []Index { return slices.Concat(c.Indexes, c.Arrays) }

type keptScopes struct{ collection, group bool }

// Exempt reports whether the file's fieldOverrides leave out the ordered index of a
// single field.
func (c IndexConfig) Exempt(ix Index) bool {
	if len(ix.Fields) != 1 {
		return false
	}
	kept, ok := c.overrides[[2]string{ix.Group, ix.Fields[0].Field}]
	if !ok {
		if kept, ok = c.overrides[[2]string{ix.Group, "*"}]; !ok {
			return false
		}
	}
	if ix.GroupScope {
		return !kept.group
	}
	return !kept.collection
}

// ParseIndexes reads the ordered indexes of a firestore.indexes.json document. Fields
// with an arrayConfig are left out, and indexes with a vectorConfig whole: see
// IndexConfig.Arrays.
func ParseIndexes(r io.Reader) ([]Index, error) {
	c, err := ParseIndexConfig(r)
	return c.Indexes, err
}

// ParseIndexConfig reads a firestore.indexes.json document with its fieldOverrides.
func ParseIndexConfig(r io.Reader) (IndexConfig, error) {
	var f IndexFile
	sum := sha256.New()
	r = io.TeeReader(r, sum)
	err := json.NewDecoder(r).Decode(&f)
	if err == nil {
		_, err = io.Copy(io.Discard, r) // for the sum
	}
	if err != nil {
		return IndexConfig{}, fmt.Errorf("%w: index file: %w", ErrInvalid, err)
	}
	ixs, arrays, warnings, err := f.indexes()
	if err != nil {
		return IndexConfig{}, err
	}
	c := IndexConfig{Indexes: ixs, Arrays: arrays, Warnings: warnings, Revision: hex.EncodeToString(sum.Sum(nil))}
	c.readOverrides(f)
	return c, nil
}

func (c *IndexConfig) readOverrides(f IndexFile) {
	c.overrides = map[[2]string]keptScopes{}
	for _, o := range f.FieldOverrides {
		warn := func(format string, a ...any) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("fieldOverrides of %s in %s: ", o.FieldPath, o.CollectionGroup)+fmt.Sprintf(format, a...))
		}
		field := o.FieldPath
		if field != "*" {
			var err error
			if field, err = canonicalField(field); err != nil {
				warn("%v", err)
				continue
			}
		}
		if !segment.MatchString(o.CollectionGroup) {
			warn("not a collection group's name")
			continue
		}
		if o.TTL {
			warn("ttl isn't supported: documents aren't deleted by themselves")
		}
		var kept keptScopes
		for _, ix := range o.Indexes {
			if len(ix.VectorConfig) > 0 && string(ix.VectorConfig) != "null" {
				warn("a vector index has no effect here: declare it under indexes")
				continue
			}
			if ix.ArrayConfig != "" { // every generation's GIN index has all arrays
				if ix.ArrayConfig != "CONTAINS" {
					warn("arrayConfig %q isn't supported", ix.ArrayConfig)
				}
				continue
			}
			if ix.Order != "ASCENDING" && ix.Order != "DESCENDING" {
				warn("order %q isn't supported", ix.Order)
				continue
			}
			switch ix.QueryScope { // an index is read either way
			case "", ScopeCollection:
				kept.collection = true
			case ScopeCollectionGroup:
				kept.group = true
			default:
				warn("queryScope %q isn't supported", ix.QueryScope)
			}
		}
		c.overrides[[2]string{o.CollectionGroup, field}] = kept
	}
}

func (f IndexFile) indexes() (ordered, arrays []Index, warnings []string, err error) {
	for _, d := range f.Indexes {
		if !segment.MatchString(d.CollectionGroup) {
			return nil, nil, nil, fmt.Errorf("%w: collection group %q", ErrInvalid, d.CollectionGroup)
		}
		ix := Index{Group: d.CollectionGroup}
		switch d.QueryScope {
		case "", ScopeCollection:
		case ScopeCollectionGroup:
			ix.GroupScope = true
		default:
			return nil, nil, nil, fmt.Errorf("%w: queryScope %q", ErrInvalid, d.QueryScope)
		}
		vectors := 0
		var contains []string
		for _, fl := range d.Fields {
			if len(fl.VectorConfig) > 0 && string(fl.VectorConfig) != "null" {
				vectors++
				if err := ix.readVector(fl.FieldPath, fl.VectorConfig); err != nil {
					warnings = append(warnings, fmt.Sprintf("a vector index of %s: %v", d.CollectionGroup, err))
				}
				continue
			}
			field, err := canonicalField(fl.FieldPath)
			if fl.ArrayConfig != "" {
				if err == nil && fl.ArrayConfig == "CONTAINS" {
					contains = append(contains, field)
				}
				continue
			}
			if err != nil {
				return nil, nil, nil, err
			}
			o := Order{Field: field, Direction: "asc"}
			switch fl.Order {
			case "", "ASCENDING":
			case "DESCENDING":
				o.Direction = "desc"
			default:
				return nil, nil, nil, fmt.Errorf("%w: order %q", ErrInvalid, fl.Order)
			}
			ix.Fields = append(ix.Fields, o)
		}
		if vectors > 0 {
			// One table serves a collection and the group of all with its name.
			ix.GroupScope = false
			if vectors == 1 && ix.Vector != "" && len(contains) == 0 && !slices.ContainsFunc(arrays, func(have Index) bool { return have.Name() == ix.Name() }) {
				arrays = append(arrays, ix)
			}
			continue
		}
		if len(ix.Fields) == 0 {
			return nil, nil, nil, fmt.Errorf("%w: index on %s has no ordered fields", ErrInvalid, d.CollectionGroup)
		}
		ordered = append(ordered, ix)
		if len(contains) == 1 { // as many as Firestore takes
			ix.Contains = contains[0]
			arrays = append(arrays, ix)
		}
	}
	return ordered, arrays, warnings, nil
}

// String renders the index the way the Firebase console lists them, with
// the query scope after the fields for a collection group index.
func (ix Index) String() string {
	var parts []string
	if ix.Contains != "" {
		parts = append(parts, ix.Contains+" CONTAINS")
	}
	for _, f := range ix.Fields {
		d := "ASCENDING"
		if f.Desc() {
			d = "DESCENDING"
		}
		parts = append(parts, f.Field+" "+d)
	}
	if ix.Vector != "" {
		parts = append(parts, fmt.Sprintf("%s VECTOR<%d>", ix.Vector, ix.Dimension))
	}
	s := ix.Group + " (" + strings.Join(parts, ", ") + ")"
	if ix.GroupScope {
		s += " " + ScopeCollectionGroup
	}
	return s
}

// IndexPrefix starts the name of every composite index. It changes when the
// index keys do, so that EnsureIndexes builds the new ones and drops the
// ones LegacyIndexPrefixes name.
const IndexPrefix = "ixt_"

// LegacyIndexPrefixes are the prefixes of indexes no query uses any more:
// ix_ covered every collection group, ixp_ held whole values, so a long one
// failed the write, and ixk_ held NaN and the infinities as strings.
var LegacyIndexPrefixes = []string{"ix_", "ixp_", "ixk_"}

// IndexPrefixes are the prefixes of all composite indexes, of today's and older layouts.
func IndexPrefixes() []string {
	return append([]string{IndexPrefix, groupIndexPrefix, arrayIndexPrefix}, LegacyIndexPrefixes...)
}

// groupIndexPrefix is IndexPrefix for the indexes of a collection group, which
// hold the paths in the order of such a query (pathKeySQL).
const groupIndexPrefix = "ixu_"

// Name is a stable SQL identifier suffix for the index.
func (ix Index) Name() string {
	if ix.HasTable() {
		return arrayIndexPrefix + ix.hash()
	}
	if ix.GroupScope {
		return groupIndexPrefix + ix.hash()
	}
	return IndexPrefix + ix.hash()
}

// LegacyName is the name of ix when the indexes of a collection group held the
// paths as they are, or "" if no query has stopped using it. EnsureIndexes
// drops that index once the new one is built.
func (ix Index) LegacyName() string {
	if ix.GroupScope && !ix.HasTable() {
		return IndexPrefix + ix.hash()
	}
	return ""
}

func (ix Index) hash() string {
	h := sha256.Sum256([]byte(ix.String()))
	return hex.EncodeToString(h[:6])
}

// eqFields are the fields with filters in conj that the index serves by
// equality.
func eqFields(conj []Filter) []string {
	var out []string
	for _, f := range conj {
		if f.Op == OpEq && f.Field != DocumentID && !slices.Contains(out, f.Field) {
			out = append(out, f.Field)
		}
	}
	slices.Sort(out)
	return out
}

// RequiredIndex returns the composite index a normalized query without OR
// filters needs, or false if the automatic indexes serve it. The returned
// index lists the equality fields first (ascending), then the query's
// orders. For a query with OR filters, see RequiredIndexes.
func RequiredIndex(q Query) (Index, bool) {
	ixs := RequiredIndexes(q)
	if len(ixs) == 0 {
		return Index{}, false
	}
	return ixs[0].Index, true
}

// Need is an index a query needs, with the number of equality fields that
// lead it.
type Need struct {
	Index
	EqCount int
}

// RequiredIndexes returns the composite indexes a normalized query needs:
// as in Firestore, one for each disjunction of its filters in disjunctive
// normal form that needs one.
func RequiredIndexes(q Query) []Need {
	if q.Nearest != nil {
		return nil // no index has its order
	}
	var out []Need
	for _, conj := range q.Disjuncts() {
		eq := eqFields(conj)
		var orders []Order
		for _, o := range q.FieldOrders() {
			if !slices.Contains(eq, o.Field) {
				orders = append(orders, o)
			}
		}
		if len(orders) == 0 || (len(orders) == 1 && len(eq) == 0) {
			continue
		}
		ix := Index{Group: q.Group(), GroupScope: q.IsGroup()}
		for _, f := range eq {
			ix.Fields = append(ix.Fields, Order{Field: f, Direction: "asc"})
		}
		ix.Fields = append(ix.Fields, orders...)
		if !slices.ContainsFunc(out, func(n Need) bool { return n.String() == ix.String() }) {
			out = append(out, Need{ix, len(eq)})
		}
	}
	return out
}

// SingleFieldIndexes returns the indexes of one field that a normalized query could read
// in order: one for a disjunction that has a single order and no equality filter.
// CheckIndexes doesn't ask for them, as Firestore has them for every field.
func SingleFieldIndexes(q Query) []Index {
	orders := q.FieldOrders()
	if q.Nearest != nil || len(orders) != 1 || groupLiteral(q.Group()) == "" {
		return nil
	}
	for _, conj := range q.Disjuncts() {
		if len(eqFields(conj)) == 0 {
			return []Index{{Group: q.Group(), GroupScope: q.IsGroup(), Fields: []Order{{Field: orders[0].Field, Direction: "asc"}}}}
		}
	}
	return nil
}

// partOf returns the fields that ix serves by equality if it can serve need, alone or
// together with others: its last fields are need's orders, or all of them reversed, and
// the ones before, in any order and direction, are among need's equality fields.
func (ix Index) partOf(need Need) ([]string, bool) {
	orders := need.Fields[need.EqCount:]
	n := len(ix.Fields) - len(orders)
	if n < 0 || ix.HasTable() || ix.Group != need.Group || ix.GroupScope != need.GroupScope {
		return nil, false
	}
	var eq []string
	for _, f := range ix.Fields[:n] {
		if !slices.ContainsFunc(need.Fields[:need.EqCount], func(o Order) bool { return o.Field == f.Field }) || slices.Contains(eq, f.Field) {
			return nil, false
		}
		eq = append(eq, f.Field)
	}
	same, reversed := true, true
	for i, a := range ix.Fields[n:] {
		b := orders[i]
		if a.Field != b.Field {
			return nil, false
		}
		same = same && a.Desc() == b.Desc()
		reversed = reversed && a.Desc() != b.Desc()
	}
	return eq, same || reversed
}

// serve reports whether the declared indexes have serve need. As in Firestore, several
// that end in its orders do so together if each of its equality fields is in one of
// them. Firestore merges them. Postgres reads one in order and checks the other filters
// on each document, until the limit is reached.
func serve(have []Index, need Need) bool {
	eq := map[string]bool{}
	found := false
	for _, ix := range have {
		fields, ok := ix.partOf(need)
		if !ok {
			continue
		}
		found = true
		for _, f := range fields {
			eq[f] = true
		}
	}
	return found && len(eq) == need.EqCount
}

// CheckIndexes returns an error naming the index to add if q needs a
// composite index and those in have don't serve it.
func CheckIndexes(q Query, have []Index) error {
	q, err := q.Normalize()
	if err != nil {
		return err
	}
	for _, need := range RequiredIndexes(q) {
		if !serve(have, need) {
			return fmt.Errorf("%w: this query needs a composite index: %s", ErrNeedsIndex, need.Index)
		}
	}
	return nil
}

// ErrNeedsIndex means the query needs a composite index that is not declared.
var ErrNeedsIndex = fmt.Errorf("%w: missing index", ErrInvalid)

// IndexDDL returns the CREATE INDEX statement for ix on a generation table.
// Each field uses the same three keys as the query's ORDER BY, and equality
// filters pin all three, so Postgres can seek to the equality prefix, read
// rows in order and stop at the limit.
//
// The index is partial on the collection group column, so only documents of
// that group are in it and a write to another group does not touch it.
// Compile states the same group as a literal, which lets the planner use it.
// A collection scope index leads with the collection; a collection group
// index does not, so it reads the whole group in order.
func IndexDDL(table string, ix Index, concurrently bool) (string, error) {
	if ix.HasTable() {
		return "", fmt.Errorf("%w: %s has an array or a vector", ErrInvalid, ix)
	}
	var cols []string
	if !ix.GroupScope {
		cols = append(cols, "collection")
	}
	for _, f := range ix.Fields {
		k, err := fieldKeys(f.Field)
		if err != nil {
			return "", err
		}
		dir := ""
		if f.Desc() {
			dir = " DESC"
		}
		cols = append(cols, k.rank+dir, "("+k.key+")"+dir, k.val+dir)
	}
	last := ""
	if ix.Fields[len(ix.Fields)-1].Desc() {
		last = " DESC"
	}
	place := `path COLLATE "C"`
	if ix.GroupScope {
		place = pathKeySQL
	}
	cols = append(cols, "("+place+")"+last)
	conc := ""
	if concurrently {
		conc = "CONCURRENTLY "
	}
	lit := groupLiteral(ix.Group)
	if lit == "" {
		return "", fmt.Errorf("%w: collection group %q", ErrInvalid, ix.Group)
	}
	return fmt.Sprintf("CREATE INDEX %sIF NOT EXISTS %s_%s ON %s (%s) WHERE NOT deleted AND %s = %s",
		conc, table, ix.Name(), table, strings.Join(cols, ", "), GroupColumn, lit), nil
}

// maxIndexEntry is the most a composite index entry may hold. Postgres
// refuses a btree entry over 2704 bytes; the rest is for its header.
const maxIndexEntry = 2600

// CheckEntries returns an error naming the first of ixs whose entry for a
// document would be too large for Postgres. The order keys are cut to a
// bounded size, so only several long strings in one index come to that.
// Such a write must be refused before it is logged: once logged, it would
// stop the projection.
func CheckEntries(ixs []Index, docPath string, data map[string]any) error {
	parent := path.Dir(docPath)
	group := path.Base(parent)
	for _, ix := range ixs {
		if ix.Group != group {
			continue
		}
		size := 4 + len(docPath)
		if ix.Contains != "" {
			if a, _ := Lookup(data, ix.Contains); len(asList(a)) == 0 {
				continue
			}
			size += 8 + 4 + len(docPath) // the element, and the path beside the entry's keys
		}
		if ix.Vector != "" {
			if v, _ := Lookup(data, ix.Vector); v == nil {
				continue
			}
			size += len(docPath) // beside the entry's keys
		}
		if ix.GroupScope {
			size += len(pathKey(docPath)) - len(docPath)
		} else {
			size += 4 + len(parent)
		}
		for _, f := range ix.Fields {
			v, _ := Lookup(data, f.Field)
			size += entrySize(v)
		}
		if size > maxIndexEntry {
			return fmt.Errorf("%w: the values of %s are too long together for that index", ErrInvalid, ix)
		}
	}
	return nil
}

// entrySize is at least what a value's three order keys take in an index
// entry, alignment included.
func entrySize(v any) int {
	const keys = 8 + 8 + 8 // rank, and the headers of an empty string and value
	switch x := v.(type) {
	case string:
		return keys + len(OrderPrefix(x)) + 8
	case []any, map[string]any:
		// fb_val keeps at most 128 bytes of JSON text; in jsonb each
		// element of "1, " takes up to 12 bytes.
		b, _ := json.Marshal(x)
		return keys + min(8*len(b), 640)
	}
	return keys + 24 // the longest number a float64 makes
}
