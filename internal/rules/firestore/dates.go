package firestore

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// splitOf is split() of a text, of which the rules can read int() of a part.
func (t *translator) splitOf(recv *val, args []*val) *val {
	if len(args) != 1 || args[0].str == nil {
		fail("split() needs a literal separator")
	}
	sep := *args[0].str
	if _, err := splitter(sep); err != nil {
		fail("split(%q) is not a valid RE2 pattern", sep)
	}
	src := recv.textSource()
	if src == nil || recv.str != nil {
		fail("split() of %s: only a path part, a document field, a get() field, a claim or request.auth.uid is translated", recv.describe())
	}
	if !unify(recv.t, tString(), t.infer) {
		fail("split() of %s", recv.t)
	}
	return &val{k: kSplit, split: &CalcStep{Op: "int", Part: src, Sep: &sep, At: -1}}
}

func (t *translator) splitPart(x *val, i int64) *val {
	if x.k != kSplit || x.split.At >= 0 || i < 0 {
		fail("index with a computed key")
	}
	s := *x.split
	s.At = i
	return &val{k: kSplit, split: &s}
}

// toInt is int() of a part that split() gives, of a text or of a number.
func (t *translator) toInt(x *val) *val {
	switch {
	case x.k == kSplit:
		if x.split.At < 0 {
			fail("int() of a list")
		}
		return t.stepped("calc", []CalcStep{*x.split})
	case x.k != kExpr:
		fail("int() of %s", x.describe())
	case x.t.Kind == "String":
		src := x.textSource()
		if src == nil || x.str != nil {
			fail("int() of %s: only a path part, a document field, a get() field, a claim or request.auth.uid is translated", x.describe())
		}
		return t.stepped("calc", []CalcStep{{Op: "int", Part: src}})
	case x.t.Kind == "Long":
		return x
	case x.t.numeric():
		return t.computed("calc", "whole", x)
	}
	fail("int() of %s", x.t)
	return nil
}

func (t *translator) computedDuration(n, unit *val) *val {
	if unit.str == nil {
		fail("duration.value() with a computed unit")
	}
	if _, ok := unitLength[*unit.str]; !ok {
		fail("duration.value() with the unit %q", *unit.str)
	}
	if n.k != kExpr || !unify(n.t, tNumber(), t.infer) {
		fail("duration.value() of %s", n.describe())
	}
	s := steps("duration", n)
	if s == nil {
		fail("duration.value() of %s", n.describe())
	}
	s[len(s)-1].Unit = *unit.str
	return t.stepped("duration", s)
}

// computed has the enforcement point work out a value of the kind from op of vs.
func (t *translator) computed(kind, op string, vs ...*val) *val {
	for _, v := range vs {
		if v.k != kExpr || v.computed || (v.t.Kind != "duration" && !unify(v.t, tNumber(), t.infer)) {
			fail("a date or a number worked out from %s", v.describe())
		}
	}
	s := steps(op, vs...)
	if s == nil {
		fail("a date or a number worked out from something other than fields, claims, sizes and numbers")
	}
	return t.stepped(kind, s)
}

func (t *translator) stepped(kind string, s []CalcStep) *val {
	if len(s) > maxCalc {
		fail("a calculation of more than %d steps", maxCalc)
	}
	if t.listing && kind != "calc" && readsDocument(s) {
		t.issue(t.line, SevApprox, "a date or duration is worked out from a document: a query that needs this rule is refused, since it has no document yet")
	}
	return t.value(ValueInfo{Kind: kind, Calc: s})
}

// readsDocument tells whether steps read a document, which a query doesn't have.
func readsDocument(steps []CalcStep) bool {
	for _, s := range steps {
		if s.Part != nil && (s.Part.Doc != "" || s.Part.Lookup != "") || readsDocument(s.Default) {
			return true
		}
	}
	return false
}

// splitter is what split() splits at: a pattern, as in Firestore, but for a
// single character, which stands for itself.
func splitter(sep string) (*regexp.Regexp, error) {
	if len([]rune(sep)) == 1 {
		sep = regexp.QuoteMeta(sep)
	}
	return regexp.Compile(sep)
}

// intOfText is int() of a text or of a part of it.
func intOfText(s CalcStep, params map[string]any, op Op, looks map[string]map[string]any) (any, bool) {
	v, found, _ := valueAt(*s.Part, params, op, looks)
	if s.Part.Auth == "uid" {
		v, found = op.UID, op.UID != ""
	}
	if s.Part != nil {
		if typed, ok := typedAt(*s.Part, params, op, lookedUp{docs: looks}); ok {
			v = typed
		}
	}
	text, ok := v.(string)
	if !found || !ok {
		return nil, false
	}
	if s.Sep != nil {
		re, err := splitter(*s.Sep)
		if err != nil {
			return nil, false
		}
		// The rest behind the part isn't split.
		limit := -1
		if s.At < math.MaxInt32 {
			limit = int(s.At) + 2
		}
		parts := re.Split(text, limit)
		if s.At < 0 || s.At >= int64(len(parts)) {
			return nil, false
		}
		text = parts[s.At]
	}
	if strings.Contains(text, "_") {
		return nil, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil
}

// wholeOf is int() of a number: what is behind the point is cut off.
func wholeOf(v any) (any, bool) {
	d, ok := v.(rules.Double)
	if !ok {
		_, ok = v.(int64)
		return v, ok
	}
	f := math.Trunc(float64(d))
	if math.IsNaN(f) || f < math.MinInt64 || f >= 1<<63 {
		return nil, false
	}
	return int64(f), true
}

// dateOf is midnight UTC of a day, and false for one that doesn't exist.
func dateOf(year, month, day int64) (any, bool) {
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 || day > 31 {
		return nil, false
	}
	at := time.Date(int(year), time.Month(month), int(day), 0, 0, 0, 0, time.UTC)
	return at, at.Day() == int(day)
}

// unitLength are the units of duration.value() in milliseconds, as Cedar counts.
var unitLength = map[string]int64{"w": 7 * 86400000, "d": 86400000, "h": 3600000, "m": 60000, "s": 1000, "ms": 1}

// durationOf takes whole numbers only.
func durationOf(v any, unit string) (any, bool) {
	n, ok := v.(int64)
	length := unitLength[unit]
	if !ok || length == 0 || n > math.MaxInt64/length || n < -math.MaxInt64/length {
		return nil, false
	}
	return millis(n * length), true
}

// millis is a duration as Cedar counts it.
type millis int64

// cedarInput is what was worked out as the rules engine reads it.
func cedarInput(v any) any {
	switch x := v.(type) {
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case millis:
		return strconv.FormatInt(int64(x), 10) + "ms"
	}
	return v
}
