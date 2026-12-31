package dataapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// The answers here are those of Google's Firestore emulator, asked on 2026-12-30
// with the same documents and conditions, for the stored document, the new one and
// one that get() finds alike.

// tellTime and the others are values as the Data API has them (ADR-0016): in JSON
// they are texts, and the type map beside the document says what they are.
const (
	tellTime  = "2026-07-01T00:00:00.000000Z"
	tellBytes = "YWI=" // ab
	tellRef   = "x/y"
)

type tellValue struct {
	json any
	kind string
}

type tellDoc struct {
	data  string
	types map[string]string
}

// tellDocs are the documents that every condition is asked about. The value is at a,
// m.k and d.e.k, and in the lists l and d.e.l. A second one, of a name with two
// parts, is at b, n.k, o and d.e.o; the others have it behind an "x" in l2.
func tellDocs() map[string]tellDoc {
	at, raw, ref := tellValue{tellTime, "timestamp"}, tellValue{tellBytes, "bytes"}, tellValue{tellRef, "reference"}
	text := func(s string) tellValue { return tellValue{s, ""} }
	docs := map[string]tellDoc{"none": {`{"z":1}`, nil}}
	for name, v := range map[string][]tellValue{
		"time": {at}, "bytes": {raw}, "ref": {ref},
		"textS": {text("2026-07-01T00:00:00Z")}, "textC": {text(tellTime)}, "text64": {text(tellBytes)}, "textP": {text(tellRef)}, "word": {text("ab")},
		"n": {{5, ""}}, "yes": {{true, ""}}, "null": {{nil, ""}}, "map": {{map[string]any{"x": "y"}, ""}}, "list": {{[]any{"x"}, ""}},
		"time=textC": {at, text(tellTime)}, "textC=time": {text(tellTime), at}, "time=time": {at, at},
		"bytes=text64": {raw, text(tellBytes)}, "bytes=bytes": {raw, raw},
		"ref=textP": {ref, text(tellRef)}, "ref=ref": {ref, ref},
		"textC=textC": {text(tellTime), text(tellTime)}, "word=n": {text("ab"), {5, ""}},
	} {
		e := map[string]any{"k": v[0].json, "l": []any{v[0].json}}
		doc := map[string]any{"a": v[0].json, "m": map[string]any{"k": v[0].json}, "l": []any{v[0].json}, "d": map[string]any{"e": e}}
		kinds := map[string]string{"a": v[0].kind, "m.k": v[0].kind, "l.0": v[0].kind, "d.e.k": v[0].kind, "d.e.l.0": v[0].kind}
		if len(v) == 1 {
			doc["l2"], kinds["l2.1"] = []any{"x", v[0].json}, v[0].kind
		} else {
			doc["b"], doc["n"], doc["o"] = v[1].json, map[string]any{"k": v[1].json}, []any{v[1].json}
			e["j"], e["o"] = v[1].json, []any{v[1].json}
			for _, p := range []string{"b", "n.k", "o.0", "d.e.j", "d.e.o.0"} {
				kinds[p] = v[1].kind
			}
		}
		maps.DeleteFunc(kinds, func(_, kind string) bool { return kind == "" })
		b, err := json.Marshal(doc)
		if err != nil {
			panic(err)
		}
		docs[name] = tellDoc{string(b), kinds}
	}
	return docs
}

// tellCase is a condition on the document D, the documents that it lets in, and those
// where the answer is open: Google says yes, and a no is no harm, or a text looks like
// a time where the rule needs one. For all others the answer is no. A condition that
// may be reported needn't be translated.
type tellCase struct {
	cond, yes, open string
	mayReport       bool
}

var tellCases = []tellCase{
	{"D.a is string", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"!(D.a is string)", "time bytes ref time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "n yes null map list", false},
	{"D.a is timestamp", "time time=textC time=time", "textS textC textC=time textC=textC", false},
	{"!(D.a is timestamp)", "bytes ref textC=time bytes=text64 bytes=bytes ref=textP ref=ref", "textS textC text64 textP word n yes null map list textC=textC word=n", false},
	{"D.a is bytes", "bytes bytes=text64 bytes=bytes", "", false},
	{"!(D.a is bytes)", "time ref textS textC text64 textP word n yes null map list time=textC textC=time time=time ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a is path", "ref ref=textP ref=ref", "", false},
	{"!(D.a is path)", "time bytes textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes textC=textC word=n", "", false},
	{"D.a is int", "n", "", false},
	{"!(D.a is int)", "", "time bytes ref textS textC text64 textP word yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", false},
	{"D.a is bool", "yes", "", false},
	{"!(D.a is bool)", "", "time bytes ref textS textC text64 textP word n null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", false},
	{"D.a is map", "map", "", false},
	{"!(D.a is map)", "time bytes ref textS textC text64 textP word n yes null list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a is list", "list", "", false},
	{"!(D.a is list)", "time bytes ref textS textC text64 textP word n yes null map time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a == '2026-07-01T00:00:00.000000Z'", "textC textC=time textC=textC", "", false},
	{"!(D.a == '2026-07-01T00:00:00.000000Z')", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.a != '2026-07-01T00:00:00.000000Z'", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"!(D.a != '2026-07-01T00:00:00.000000Z')", "textC textC=time textC=textC", "", false},
	{"D.a in ['2026-07-01T00:00:00.000000Z', 'q']", "textC textC=time textC=textC", "", false},
	{"!(D.a in ['2026-07-01T00:00:00.000000Z', 'q'])", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"D.a == 'YWI='", "text64", "", false},
	{"!(D.a == 'YWI=')", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a != 'YWI='", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.a != 'YWI=')", "text64", "", false},
	{"D.a in ['YWI=', 'q']", "text64", "", false},
	{"!(D.a in ['YWI=', 'q'])", "time bytes ref textS textC textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.a == 'x/y'", "textP", "", false},
	{"!(D.a == 'x/y')", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a != 'x/y'", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.a != 'x/y')", "textP", "", false},
	{"D.a in ['x/y', 'q']", "textP", "", false},
	{"!(D.a in ['x/y', 'q'])", "time bytes ref textS textC text64 word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"'2026-07-01T00:00:00.000000Z' == D.a", "textC textC=time textC=textC", "", false},
	{"!('2026-07-01T00:00:00.000000Z' == D.a)", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.a.matches('.*')", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"!(D.a.matches('.*'))", "", "", false},
	{"D.a.size() > 0", "bytes textS textC text64 textP word map list textC=time bytes=text64 bytes=bytes textC=textC word=n", "", false},
	{"!(D.a.size() > 0)", "", "", false},
	{"D.a.size() == 2", "bytes word bytes=text64 bytes=bytes word=n", "", false},
	{"!(D.a.size() == 2)", "textS textC text64 textP map list textC=time textC=textC", "", false},
	{"D.a is string && D.a.size() < 100", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"!(D.a is string && D.a.size() < 100)", "time bytes ref time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "n yes null map list", false},
	{"D.a == '2026-07-01T00:00:00Z'", "textS", "", false},
	{"!(D.a == '2026-07-01T00:00:00Z')", "time bytes ref textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a in ['2026-07-01T00:00:00Z', '2026-07-01T00:00:00.000000Z', 'YWI=', 'x/y']", "textS textC text64 textP textC=time textC=textC", "", false},
	{"!(D.a in ['2026-07-01T00:00:00Z', '2026-07-01T00:00:00.000000Z', 'YWI=', 'x/y'])", "time bytes ref word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"D.a in ['2026-07-01T00:00:00.000000Z', 5]", "textC n textC=time textC=textC", "", false},
	{"!(D.a in ['2026-07-01T00:00:00.000000Z', 5])", "time bytes ref textS text64 textP word yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.a.lower() != 'q'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a.lower() != 'q')", "", "", true},
	{"D.a.upper() != 'q'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a.upper() != 'q')", "", "", true},
	{"D.a.trim() != 'q'", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"!(D.a.trim() != 'q')", "", "", false},
	{"D.a.split('-').size() > 0", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a.split('-').size() > 0)", "", "", true},
	{"D.a.split('-')[0] == '2026'", "", "textS textC textC=time textC=textC", true},
	{"!(D.a.split('-')[0] == '2026')", "", "text64 textP word word=n", true},
	{"D.a.replace('a', 'b') != 'q'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a.replace('a', 'b') != 'q')", "", "", true},
	{"D.a + 'x' != 'q'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a + 'x' != 'q')", "", "", true},
	{"'x' + D.a != 'q'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!('x' + D.a != 'q')", "", "", true},
	{"D.a[0:2] == '20'", "textS textC textC=time textC=textC", "", true},
	{"!(D.a[0:2] == '20')", "text64 textP word word=n", "ref ref=textP ref=ref", true},
	{"D.a > '0'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a > '0')", "", "", true},
	{"D.a <= 'zzzz'", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a <= 'zzzz')", "", "", true},
	{"D.a > ''", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.a > '')", "", "", true},
	{"D.a < request.time", "time time=textC time=time", "textS textC textC=time textC=textC", false},
	{"!(D.a < request.time)", "", "textS textC textC=time textC=textC", false},
	{"D.a > timestamp.date(2020, 1, 1)", "time time=textC time=time", "textS textC textC=time textC=textC", false},
	{"!(D.a > timestamp.date(2020, 1, 1))", "", "textS textC textC=time textC=textC", false},
	{"D.a.toMillis() > 0", "", "time textS textC time=textC textC=time time=time textC=textC", true},
	{"!(D.a.toMillis() > 0)", "", "textS textC textC=time textC=textC", true},
	{"D.a.year() == 2026", "", "time textS textC time=textC textC=time time=time textC=textC", true},
	{"!(D.a.year() == 2026)", "", "textS textC textC=time textC=textC", true},
	{"D.a == timestamp.date(2026, 7, 1)", "time time=textC time=time", "textS textC textC=time textC=textC", false},
	{"!(D.a == timestamp.date(2026, 7, 1))", "", "bytes ref textS textC text64 textP word n yes null map list textC=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", false},
	{"D.a != timestamp.date(2026, 7, 1)", "", "bytes ref textS textC text64 textP word n yes null map list textC=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", false},
	{"!(D.a != timestamp.date(2026, 7, 1))", "time time=textC time=time", "textS textC textC=time textC=textC", false},
	{"D.get('a', '') is string", "textS textC text64 textP word none textC=time textC=textC word=n", "", false},
	{"!(D.get('a', '') is string)", "time bytes ref n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "", false},
	{"D.get('a', 'none') == '2026-07-01T00:00:00.000000Z'", "textC textC=time textC=textC", "", false},
	{"!(D.get('a', 'none') == '2026-07-01T00:00:00.000000Z')", "time bytes ref textS text64 textP word n yes null map list none time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.get('a', 'none') != '2026-07-01T00:00:00.000000Z'", "time bytes ref textS text64 textP word n yes null map list none time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"!(D.get('a', 'none') != '2026-07-01T00:00:00.000000Z')", "textC textC=time textC=textC", "", false},
	{"D.get('a', null) is string", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"!(D.get('a', null) is string)", "time bytes ref n yes null map list none time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "", false},
	{"D.get('a', 'ab').matches('.*')", "textS textC text64 textP word none textC=time textC=textC word=n", "", false},
	{"!(D.get('a', 'ab').matches('.*'))", "", "", false},
	{"D.get('a', 'ab').size() > 0", "", "bytes textS textC text64 textP word map list none textC=time bytes=text64 bytes=bytes textC=textC word=n", true},
	{"!(D.get('a', 'ab').size() > 0)", "", "", true},
	{"D.get(['m', 'k'], '') == '2026-07-01T00:00:00.000000Z'", "textC textC=time textC=textC", "", false},
	{"!(D.get(['m', 'k'], '') == '2026-07-01T00:00:00.000000Z')", "time bytes ref textS text64 textP word n yes null map list none time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"(D.a is string ? D.a : 'q') == '2026-07-01T00:00:00.000000Z'", "textC textC=time textC=textC", "", false},
	{"!((D.a is string ? D.a : 'q') == '2026-07-01T00:00:00.000000Z')", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"(D.a is string ? 'q' : 'w') == 'w'", "time bytes ref time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "n yes null map list", false},
	{"!((D.a is string ? 'q' : 'w') == 'w')", "textS textC text64 textP word textC=time textC=textC word=n", "", false},
	{"D.a is string || D.a is timestamp", "time textS textC text64 textP word time=textC textC=time time=time textC=textC word=n", "", false},
	{"!(D.a is string || D.a is timestamp)", "bytes ref bytes=text64 bytes=bytes ref=textP ref=ref", "textS textC n yes null map list textC=time textC=textC", false},
	{"D.a is string || D.a == null", "textS textC text64 textP word null textC=time textC=textC word=n", "", false},
	{"!(D.a is string || D.a == null)", "time bytes ref time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", "n yes map list", false},
	{"D.a == null", "null", "", false},
	{"!(D.a == null)", "time bytes ref textS textC text64 textP word n yes map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.a != null", "time bytes ref textS textC text64 textP word n yes map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.a != null)", "null", "", false},
	{"request.auth.uid == D.a", "", "", false},
	{"!(request.auth.uid == D.a)", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"request.auth.uid != D.a", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(request.auth.uid != D.a)", "", "", false},
	{"'a' in D", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.keys().hasAny(['a'])", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.keys().hasAny(['a']))", "none", "", false},
	{"D.l.hasAny(['2026-07-01T00:00:00.000000Z'])", "textC textC=time textC=textC", "", false},
	{"!(D.l.hasAny(['2026-07-01T00:00:00.000000Z']))", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"D.l.hasAll(['2026-07-01T00:00:00.000000Z'])", "textC textC=time textC=textC", "", false},
	{"!(D.l.hasAll(['2026-07-01T00:00:00.000000Z']))", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"D.l.hasOnly(['2026-07-01T00:00:00.000000Z'])", "textC textC=time textC=textC", "", false},
	{"!(D.l.hasOnly(['2026-07-01T00:00:00.000000Z']))", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"D.l2.hasOnly(['x', '2026-07-01T00:00:00.000000Z'])", "textC", "", false},
	{"!(D.l2.hasOnly(['x', '2026-07-01T00:00:00.000000Z']))", "time bytes ref textS text64 textP word", "n yes null map list", false},
	{"'2026-07-01T00:00:00.000000Z' in D.l", "textC textC=time textC=textC", "", false},
	{"!('2026-07-01T00:00:00.000000Z' in D.l)", "time bytes ref textS text64 textP word time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "n yes null map list", false},
	{"'2026-07-01T00:00:00.000000Z' in D.l2", "textC", "", false},
	{"!('2026-07-01T00:00:00.000000Z' in D.l2)", "time bytes ref textS text64 textP word", "n yes null map list", false},
	{"D.l == ['2026-07-01T00:00:00.000000Z']", "textC textC=time textC=textC", "", false},
	{"!(D.l == ['2026-07-01T00:00:00.000000Z'])", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.l != ['2026-07-01T00:00:00.000000Z']", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"!(D.l != ['2026-07-01T00:00:00.000000Z'])", "textC textC=time textC=textC", "", false},
	{"D.m == {'k': '2026-07-01T00:00:00.000000Z'}", "textC textC=time textC=textC", "", false},
	{"!(D.m == {'k': '2026-07-01T00:00:00.000000Z'})", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"D.m != {'k': '2026-07-01T00:00:00.000000Z'}", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", "", false},
	{"!(D.m != {'k': '2026-07-01T00:00:00.000000Z'})", "textC textC=time textC=textC", "", false},
	{"D.m.values().hasAny(['2026-07-01T00:00:00.000000Z'])", "", "textC textC=time textC=textC", true},
	{"!(D.m.values().hasAny(['2026-07-01T00:00:00.000000Z']))", "", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", true},
	{"D.l.hasAny(['YWI='])", "text64", "", false},
	{"!(D.l.hasAny(['YWI=']))", "time bytes ref textS textC textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l.hasAll(['YWI='])", "text64", "", false},
	{"!(D.l.hasAll(['YWI=']))", "time bytes ref textS textC textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l.hasOnly(['YWI='])", "text64", "", false},
	{"!(D.l.hasOnly(['YWI=']))", "time bytes ref textS textC textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l2.hasOnly(['x', 'YWI='])", "text64", "", false},
	{"!(D.l2.hasOnly(['x', 'YWI=']))", "time bytes ref textS textC textP word", "n yes null map list", false},
	{"'YWI=' in D.l", "text64", "", false},
	{"!('YWI=' in D.l)", "time bytes ref textS textC textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"'YWI=' in D.l2", "text64", "", false},
	{"!('YWI=' in D.l2)", "time bytes ref textS textC textP word", "n yes null map list", false},
	{"D.l == ['YWI=']", "text64", "", false},
	{"!(D.l == ['YWI='])", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.l != ['YWI=']", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.l != ['YWI='])", "text64", "", false},
	{"D.m == {'k': 'YWI='}", "text64", "", false},
	{"!(D.m == {'k': 'YWI='})", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.m != {'k': 'YWI='}", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.m != {'k': 'YWI='})", "text64", "", false},
	{"D.m.values().hasAny(['YWI='])", "", "text64", true},
	{"!(D.m.values().hasAny(['YWI=']))", "", "time bytes ref textS textC textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", true},
	{"D.l.hasAny(['x/y'])", "textP", "", false},
	{"!(D.l.hasAny(['x/y']))", "time bytes ref textS textC text64 word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l.hasAll(['x/y'])", "textP", "", false},
	{"!(D.l.hasAll(['x/y']))", "time bytes ref textS textC text64 word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l.hasOnly(['x/y'])", "textP", "", false},
	{"!(D.l.hasOnly(['x/y']))", "time bytes ref textS textC text64 word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"D.l2.hasOnly(['x', 'x/y'])", "textP", "", false},
	{"!(D.l2.hasOnly(['x', 'x/y']))", "time bytes ref textS textC text64 word", "n yes null map list", false},
	{"'x/y' in D.l", "textP", "", false},
	{"!('x/y' in D.l)", "time bytes ref textS textC text64 word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"'x/y' in D.l2", "textP", "", false},
	{"!('x/y' in D.l2)", "time bytes ref textS textC text64 word", "n yes null map list", false},
	{"D.l == ['x/y']", "textP", "", false},
	{"!(D.l == ['x/y'])", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.l != ['x/y']", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.l != ['x/y'])", "textP", "", false},
	{"D.m == {'k': 'x/y'}", "textP", "", false},
	{"!(D.m == {'k': 'x/y'})", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"D.m != {'k': 'x/y'}", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.m != {'k': 'x/y'})", "textP", "", false},
	{"D.m.values().hasAny(['x/y'])", "", "textP", true},
	{"!(D.m.values().hasAny(['x/y']))", "", "time bytes ref textS textC text64 word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", true},
	{"D.l[0] is string", "", "textS textC text64 textP word textC=time textC=textC word=n", true},
	{"!(D.l[0] is string)", "", "time bytes ref n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref", true},
	{"D.l[0] == '2026-07-01T00:00:00.000000Z'", "", "textC textC=time textC=textC", true},
	{"!(D.l[0] == '2026-07-01T00:00:00.000000Z')", "", "time bytes ref textS text64 textP word n yes null map list time=textC time=time bytes=text64 bytes=bytes ref=textP ref=ref word=n", true},
	{"D.l.size() == 1", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.l.size() == 1)", "", "", false},
	{"D.l.join(',') != 'q'", "", "ref textS textC text64 textP word n yes null textC=time ref=textP ref=ref textC=textC word=n", true},
	{"!(D.l.join(',') != 'q')", "", "", true},
	{"D.m.size() == 1", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "", false},
	{"!(D.m.size() == 1)", "", "", false},
	{"D.a in D.l", "time bytes ref textS textC text64 textP word time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", "n yes null map list", false},
	{"!(D.a in D.l)", "", "", false},
	{"D.a == D.l[0]", "", "time bytes ref textS textC text64 textP word n yes null map list time=textC textC=time time=time bytes=text64 bytes=bytes ref=textP ref=ref textC=textC word=n", true},
	{"!(D.a == D.l[0])", "", "", true},
	{"D.a == D.b", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.a == D.b)", "time=textC textC=time bytes=text64 ref=textP word=n", "", false},
	{"D.a != D.b", "time=textC textC=time bytes=text64 ref=textP word=n", "", false},
	{"!(D.a != D.b)", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"D.l == D.o", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.l == D.o)", "time=textC textC=time bytes=text64 ref=textP word=n", "", false},
	{"D.l != D.o", "time=textC textC=time bytes=text64 ref=textP word=n", "", false},
	{"!(D.l != D.o)", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"D.m == D.n", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.m == D.n)", "time=textC textC=time bytes=text64 ref=textP word=n", "", false},
	{"D.a in D.o", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.a in D.o)", "time=textC textC=time bytes=text64 ref=textP", "word=n", false},
	{"D.b in D.l", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.b in D.l)", "time=textC textC=time bytes=text64 ref=textP", "word=n", false},
	{"D.l.hasAny(D.o)", "time=time bytes=bytes ref=ref textC=textC", "", false},
	{"!(D.l.hasAny(D.o))", "time=textC textC=time bytes=text64 ref=textP", "word=n", false},
}

var (
	tellRoot   = regexp.MustCompile(`\bD\b`)
	tellFields = strings.NewReplacer("D.a", "D.m.k", "D.b", "D.n.k")
	tellDeep   = strings.NewReplacer("D.a", "D.d.e.k", "D.b", "D.d.e.j", "D.l2", "D.l2", "D.l", "D.d.e.l", "D.o", "D.d.e.o")
)

type tellPlace struct{ name, action, doc string }

// tellPlaces are the places where a condition finds its document, and the action that asks it.
var tellPlaces = []tellPlace{
	{"stored", "get", "resource.data"},
	{"new", "create", "request.resource.data"},
	{"found", "get", "get(/databases/$(database)/documents/kept/$(id)).data"},
}

func tellID(name string) string { return strings.ReplaceAll(name, "=", "-") }

// tellWorld has the documents in "docs" and in "kept". What get() finds is read from
// the log, as the Data API's programs do.
func tellWorld(t *testing.T) (*fractionsHarness, map[string]tellDoc, []string) {
	t.Helper()
	h := newFractionsHarness(t, "    match /docs/{id} { allow get: if true; }")
	docs := tellDocs()
	for name, d := range docs {
		h.seed("docs/"+tellID(name), d.data, d.types)
		h.seed("kept/"+tellID(name), d.data, d.types)
	}
	return h, docs, slices.Sorted(maps.Keys(docs))
}

// tellUse has only the one condition in the rules, so that no other tells what type a
// field has. It is false if the import reports it.
func tellUse(t *testing.T, h *fractionsHarness, action, cond string) bool {
	t.Helper()
	coll := map[string]string{"get": "docs", "list": "docs", "create": "made"}[action]
	h.use(fmt.Sprintf("    match /%s/{id} { allow %s: if %s; }\n    match /kept/{id} { allow delete; }", coll, action, cond))
	from, ok := h.eng.Loader.(projection.RulesLoader)
	if !ok {
		t.Fatalf("the harness has another loader: %T", h.eng.Loader)
	}
	h.eng.Loader = ruledata.Loader{Log: h.api.Log, Collections: from.Collections}
	return len(h.res.Report.Issues) == 0
}

// tellAsk is whether the rules let somebody do the action with the document.
func tellAsk(t *testing.T, h *fractionsHarness, action, name string, d tellDoc) bool {
	t.Helper()
	return tellAskAs(t, h, fractionsClaimsHeader("alice", ""), action, name, d)
}

func tellAskAs(t *testing.T, h *fractionsHarness, header, action, name string, d tellDoc) bool {
	t.Helper()
	var status int
	var said string
	if action == "create" {
		status, said = h.batchCreate(header, h.nextID("made/x"), d.data, d.types)
	} else {
		status, said = h.doRaw(header, http.MethodGet, "/v1/documents/docs/"+tellID(name), "")
	}
	if status != http.StatusOK && status != http.StatusForbidden {
		t.Fatalf("%s %s: HTTP %d %s", action, name, status, said)
	}
	return status == http.StatusOK
}

func (c tellCase) check(t *testing.T, h *fractionsHarness, action, cond string, docs map[string]tellDoc, names []string) {
	t.Helper()
	translated := tellUse(t, h, action, cond)
	if !translated && !c.mayReport {
		t.Errorf("%s: the import reports it:\n%s", cond, h.res.Report.Markdown())
		return
	}
	yes, open := strings.Fields(c.yes), strings.Fields(c.open)
	var more, less []string
	for _, name := range names {
		got := tellAsk(t, h, action, name, docs[name])
		switch {
		case slices.Contains(open, name):
		case got && !slices.Contains(yes, name):
			more = append(more, name)
		case !got && slices.Contains(yes, name):
			// What the import reports says no to everybody.
			less = append(less, name)
		}
	}
	if more != nil {
		t.Errorf("%s: %s of %v is a yes, and in Firestore a no", cond, action, more)
	}
	if less != nil && translated {
		t.Errorf("%s: %s of %v is a no, and in Firestore a yes", cond, action, less)
	}
}

// TestTellATimeAnswers asks every condition of the stored document, of the new one and
// of one that get() finds: of the first at the top, of the others also in a map.
func TestTellATimeAnswers(t *testing.T) {
	t.Run("without kinds", tellWithoutKinds)
	for i, place := range tellPlaces {
		t.Run(place.name, func(t *testing.T) {
			t.Parallel()
			h, docs, names := tellWorld(t)
			for _, c := range tellCases {
				conds := []string{c.cond}
				if at := []*strings.Replacer{tellDeep, tellFields, tellDeep}[i].Replace(c.cond); at != c.cond {
					conds = append(conds, at)
				}
				if place.name != "stored" {
					conds = conds[len(conds)-1:]
				}
				for _, cond := range conds {
					c.check(t, h, place.action, tellRoot.ReplaceAllString(cond, place.doc), docs, names)
				}
			}
		})
	}
}

func tellFind(t *testing.T, cond string) tellCase {
	t.Helper()
	i := slices.IndexFunc(tellCases, func(c tellCase) bool { return c.cond == cond })
	if i < 0 {
		t.Fatalf("no answers for %s", cond)
	}
	return tellCases[i]
}

// tellFew are the conditions that the other ways to a document are asked with.
var tellFew = []string{
	"D.a is string", "!(D.a is string)", "D.a is bytes", "!(D.a is path)",
	"D.a == '2026-07-01T00:00:00.000000Z'", "D.a != '2026-07-01T00:00:00.000000Z'", "D.a in ['x/y', 'q']", "!(D.a in ['YWI=', 'q'])",
	"D.a.matches('.*')", "D.a.size() > 0", "D.a.size() == 2", "D.a == D.b", "D.a != D.b",
	"D.l.hasAny(['2026-07-01T00:00:00.000000Z'])", "!(D.l.hasOnly(['x/y']))", "'YWI=' in D.l",
}

// TestTellATimeAfterTheWrite asks what getAfter() finds: the document of the write
// itself, one that the write leaves as it is, and one that is written beside it.
func TestTellATimeAfterTheWrite(t *testing.T) {
	h, docs, names := tellWorld(t)
	batch := func(got, body string, may, yes bool, name string) {
		t.Helper()
		status, said := h.doRaw(fractionsClaimsHeader("alice", ""), http.MethodPost, "/v1/batch", body)
		if status != http.StatusOK && status != http.StatusForbidden {
			t.Fatalf("%s: HTTP %d %s", got, status, said)
		}
		if status == http.StatusOK && !may {
			t.Errorf("%s: a yes for %s, and in Firestore a no", got, name)
		}
		if status != http.StatusOK && yes {
			t.Errorf("%s: a no for %s, and in Firestore a yes", got, name)
		}
	}
	for _, cond := range tellFew {
		c := tellFind(t, cond)
		// These two can't be asked of what getAfter() finds today. The others can.
		c.mayReport = strings.Contains(cond, "size()") || strings.Contains(cond, "is bytes") || strings.Contains(cond, "is path")
		if strings.Contains(cond, "size()") {
			// No size of what getAfter() finds is known today, also of a text: a no is as good.
			c.yes, c.open = "", c.yes+" "+c.open
		}
		yes := func(name string) bool { return slices.Contains(strings.Fields(c.yes), name) }
		may := func(name string) bool { return yes(name) || slices.Contains(strings.Fields(c.open), name) }
		at := func(path string) string {
			return tellRoot.ReplaceAllString(cond, "getAfter(/databases/$(database)/documents/"+path+").data")
		}
		c.check(t, h, "create", at("made/$(id)"), docs, names)

		// A document that the write leaves as it is.
		got := at("kept/$(request.resource.data.of)")
		translated := tellUse(t, h, "create", got)
		for _, name := range names {
			batch(got, fmt.Sprintf(`{"writes":[{"op":"create","path":%q,"data":{"of":%q}}]}`, h.nextID("made/x"), tellID(name)), may(name), yes(name) && translated, name)
		}

		// One that is written beside it.
		got = at("beside/$(id)")
		h.use(fmt.Sprintf("    match /made/{id} { allow create: if %s; }\n    match /beside/{id} { allow create: if true; }", got))
		translated = len(h.res.Report.Issues) == 0
		for _, name := range names {
			id, kinds := h.nextID("x"), []byte("{}")
			if docs[name].types != nil {
				kinds, _ = json.Marshal(docs[name].types)
			}
			batch(got+" (written beside it)", fmt.Sprintf(`{"writes":[{"op":"create","path":"beside/%s","data":%s,"types":%s},{"op":"create","path":"made/%s","data":{"z":1}}]}`, id, docs[name].data, kinds, id),
				may(name), yes(name) && translated, name)
		}
	}
}

// TestTellATimeOverTheRulesService asks a rules service of its own, as the Data API does
// in a cluster: the kinds have to get there too.
func TestTellATimeOverTheRulesService(t *testing.T) {
	h, docs, names := tellWorld(t)
	after := tellPlace{"after", "create", "getAfter(/databases/$(database)/documents/made/$(id)).data"}
	for _, place := range append(slices.Clone(tellPlaces), after) {
		for _, cond := range tellFew {
			if place == after && (strings.Contains(cond, "size()") || strings.Contains(cond, "is bytes") || strings.Contains(cond, "is path")) {
				continue
			}
			c, got := tellFind(t, cond), tellRoot.ReplaceAllString(cond, place.doc)
			if !tellUse(t, h, place.action, got) {
				t.Errorf("%s: the import reports it", got)
				continue
			}
			h.api.Rules = groupedRulesClient(h.eng)
			for _, name := range names {
				yes := slices.Contains(strings.Fields(c.yes), name)
				if slices.Contains(strings.Fields(c.open), name) {
					continue
				}
				if let := tellAsk(t, h, place.action, name, docs[name]); let != yes {
					t.Errorf("%s: %s of %s gives %t, Firestore %t", got, place.action, name, let, yes)
				}
			}
		}
	}
}

// TestTellATimeInAQuery lists the documents under each condition: a query that the rules
// allow has only documents that they allow.
func TestTellATimeInAQuery(t *testing.T) {
	h, _, names := tellWorld(t)
	for _, c := range tellCases {
		for _, cond := range []string{c.cond, tellFields.Replace(c.cond)} {
			got := tellRoot.ReplaceAllString(cond, "resource.data")
			tellUse(t, h, "list", got)
			status, said := h.doRaw(fractionsClaimsHeader("alice", ""), http.MethodPost, "/v1/query", `{"collection":"docs","limit":50}`)
			if status == http.StatusForbidden || status == http.StatusBadRequest {
				continue
			}
			var page struct {
				Documents []struct {
					Path string `json:"path"`
				} `json:"documents"`
			}
			if err := json.Unmarshal([]byte(said), &page); status != http.StatusOK || err != nil {
				t.Fatalf("%s: HTTP %d %s", got, status, said)
			}
			for _, d := range page.Documents {
				i := slices.IndexFunc(names, func(name string) bool { return "docs/"+tellID(name) == d.Path })
				if i < 0 {
					t.Fatalf("%s: the query has %q, which nobody wrote", got, d.Path)
				}
				if name := names[i]; !slices.Contains(strings.Fields(c.yes+" "+c.open), name) {
					t.Errorf("%s: the query has %s, and in Firestore the rule doesn't allow it", got, name)
				}
			}
		}
	}
	// What a query could do before, it still can: it asks for what the rule asks for.
	for cond, uid := range map[string]string{
		"resource.data.a == 'ab'": "alice", "request.auth.uid == resource.data.a": "ab", "resource.data.a is string && resource.data.a == 'ab'": "alice",
	} {
		tellUse(t, h, "list", cond)
		status, said := h.doRaw(fractionsClaimsHeader(uid, ""), http.MethodPost, "/v1/query", `{"collection":"docs","where":[{"field":"a","op":"==","value":"ab"}],"limit":50}`)
		if status != http.StatusOK || !strings.Contains(said, `"docs/word"`) {
			t.Errorf("%s: a query for what the rule asks for: HTTP %d %s", cond, status, said)
		}
	}
}

// TestTellATimeInAPath looks a document up by the value: a text names one, a time and
// bytes are an error, also under !exists().
func TestTellATimeInAPath(t *testing.T) {
	h, docs, names := tellWorld(t)
	for _, name := range []string{tellTime, tellBytes, "ab"} {
		h.seed("kept/"+name, `{"z":1}`, nil)
	}
	for i := range 4 {
		place, field := tellPlaces[i%2], []string{"a", "m.k"}[i/2]
		for _, no := range []string{"", "!"} {
			got := fmt.Sprintf("%sexists(/databases/$(database)/documents/kept/$(%s.%s))", no, place.doc, field)
			if !tellUse(t, h, place.action, got) {
				t.Errorf("%s: the import reports it", got)
				continue
			}
			for name, there := range map[string]bool{"textC": true, "text64": true, "word": true, "textS": false, "textP": false} {
				if let := tellAsk(t, h, place.action, name, docs[name]); let != (there == (no == "")) {
					t.Errorf("%s: %s of %s gives %t", got, place.action, name, let)
				}
			}
			for _, name := range names {
				if v := strings.Split(name, "=")[0]; v != "time" && v != "bytes" {
					continue
				}
				if tellAsk(t, h, place.action, name, docs[name]) {
					t.Errorf("%s: %s of %s is a yes, and in Firestore an error", got, place.action, name)
				}
			}
		}
	}
}

// tellWithoutKinds has documents that were written without kinds, whose times are texts:
// a rule that needs a time still takes them for one, and one that needs a text for a text.
func tellWithoutKinds(t *testing.T) {
	t.Parallel()
	h, _, _ := tellWorld(t)
	early := tellDoc{`{"a":"2020-01-01T00:00:00Z","m":{"k":"2020-01-01T00:00:00Z"},"until":"2999-01-01T00:00:00Z"}`, nil}
	h.seed("docs/early", early.data, nil)
	h.seed("kept/early", early.data, nil)
	for _, place := range tellPlaces {
		for cond, want := range map[string]bool{
			"D.a < request.time": true, "!(D.a < request.time)": false, "D.m.k < request.time": true, "D.until > request.time": true, "D.until < request.time": false,
			"D.a < timestamp.date(2021, 1, 1)": true, "D.a > timestamp.date(2021, 1, 1)": false,
			"D.a is string": true, "D.a == '2020-01-01T00:00:00Z'": true, "D.a != '2020-01-01T00:00:00Z'": false,
			"D.a.matches('2020.*')": true, "D.a.size() == 20": true, "D.a in ['2020-01-01T00:00:00Z']": true, "D.a == D.m.k": true, "D.a != D.until": true,
		} {
			got := tellRoot.ReplaceAllString(cond, place.doc)
			if !tellUse(t, h, place.action, got) {
				t.Errorf("%s: the import reports it", got)
				continue
			}
			if let := tellAsk(t, h, place.action, "early", early); let != want {
				t.Errorf("%s: %s gives %t, want %t", got, place.action, let, want)
			}
		}
	}
}

// The values that tellOthers have, besides those of tellDocs: of each kind another one,
// and bytes of three lengths. Beside each stands the text that looks the same in JSON.
const (
	tellTime2  = "2019-03-04T05:06:07.123456Z"
	tellBytes5 = "aGVsbG8=" // hello
	tellRef2   = "posts/abc"
)

func tellOthers() map[string]tellValue {
	return map[string]tellValue{
		"time": {tellTime, "timestamp"}, "time2": {tellTime2, "timestamp"},
		"bytes": {tellBytes, "bytes"}, "bytes5": {tellBytes5, "bytes"}, "bytes0": {"", "bytes"},
		"ref": {tellRef, "reference"}, "ref2": {tellRef2, "reference"},
		"textT": {tellTime, ""}, "textT2": {tellTime2, ""}, "textB": {tellBytes, ""}, "textB5": {tellBytes5, ""}, "text0": {"", ""},
		"textR": {tellRef, ""}, "textR2": {tellRef2, ""}, "word": {"ab", ""},
	}
}

func (v tellValue) isText(s string) bool { return v == tellValue{s, ""} }

// size is what size() gives, or -1 if that is an error in Firestore.
func (v tellValue) size() int {
	s, _ := v.json.(string)
	switch v.kind {
	case "":
		return len(s)
	case "bytes":
		b, _ := base64.StdEncoding.DecodeString(s)
		return len(b)
	}
	return -1
}

// tellAnswer is Firestore's: yes, no, or an error, which is a no with ! before it too.
type tellAnswer int

const (
	tellNo tellAnswer = iota
	tellYes
	tellError
)

func tellIf(yes bool) tellAnswer {
	if yes {
		return tellYes
	}
	return tellNo
}

func (a tellAnswer) lets(negated bool) bool {
	return a == tellYes && !negated || a == tellNo && negated
}

// TestTellATimeOtherValues asks with other values than those of tellDocs, for people whose
// id and whose claim t read like one of them. The answers are Google's here too, which
// follow from the value, its kind and nothing else.
func TestTellATimeOtherValues(t *testing.T) {
	type who struct{ uid, claim string }
	sized := func(is func(n int) bool) func(tellValue, who) tellAnswer {
		return func(v tellValue, _ who) tellAnswer {
			if v.size() < 0 {
				return tellError
			}
			return tellIf(is(v.size()))
		}
	}
	conds := map[string]func(v tellValue, w who) tellAnswer{
		"D.a is string":                  func(v tellValue, _ who) tellAnswer { return tellIf(v.kind == "") },
		"D.a is bytes":                   func(v tellValue, _ who) tellAnswer { return tellIf(v.kind == "bytes") },
		"D.a is path":                    func(v tellValue, _ who) tellAnswer { return tellIf(v.kind == "reference") },
		"D.a.size() == 5":                sized(func(n int) bool { return n == 5 }),
		"D.a.size() == 0":                sized(func(n int) bool { return n == 0 }),
		"D.a.size() > 0":                 sized(func(n int) bool { return n > 0 }),
		"D.a.size() <= 2":                sized(func(n int) bool { return n <= 2 }),
		"D.a.size() == 8":                sized(func(n int) bool { return n == 8 }),
		"request.auth.uid == D.a":        func(v tellValue, w who) tellAnswer { return tellIf(v.isText(w.uid)) },
		"request.auth.uid != D.a":        func(v tellValue, w who) tellAnswer { return tellIf(!v.isText(w.uid)) },
		"D.a in [request.auth.uid]":      func(v tellValue, w who) tellAnswer { return tellIf(v.isText(w.uid)) },
		"request.auth.token.t == D.a":    func(v tellValue, w who) tellAnswer { return tellIf(v.isText(w.claim)) },
		"D.a != request.auth.token.t":    func(v tellValue, w who) tellAnswer { return tellIf(!v.isText(w.claim)) },
		"request.auth.token.t is string": func(tellValue, who) tellAnswer { return tellYes },
		"D.a.matches('.+')": func(v tellValue, _ who) tellAnswer {
			if v.kind != "" {
				return tellError
			}
			return tellIf(v.json != "")
		},
	}
	for _, s := range []string{tellTime2, tellBytes5, tellRef2, ""} {
		conds["D.a == '"+s+"'"] = func(v tellValue, _ who) tellAnswer { return tellIf(v.isText(s)) }
		conds["D.a != '"+s+"'"] = func(v tellValue, _ who) tellAnswer { return tellIf(!v.isText(s)) }
		conds["D.a in ['"+s+"', 'q']"] = func(v tellValue, _ who) tellAnswer { return tellIf(v.isText(s)) }
	}
	people := []who{{"YWI=", tellTime2}, {tellRef2, tellBytes5}, {tellTime, tellRef}}
	for _, place := range tellPlaces {
		t.Run(place.name, func(t *testing.T) {
			t.Parallel()
			h := newFractionsHarness(t, "    match /docs/{id} { allow get: if true; }")
			docs := map[string]tellDoc{}
			for name, v := range tellOthers() {
				d := tellDoc{fmt.Sprintf(`{"a":%q,"m":{"k":%q}}`, v.json, v.json), nil}
				if v.kind != "" {
					d.types = map[string]string{"a": v.kind, "m.k": v.kind}
				}
				docs[name] = d
				h.seed("docs/"+name, d.data, d.types)
				h.seed("kept/"+name, d.data, d.types)
			}
			for cond, answer := range conds {
				for i := range 4 {
					got := tellRoot.ReplaceAllString([]string{cond, "!(" + cond + ")"}[i%2], place.doc)
					if i >= 2 {
						got = strings.ReplaceAll(got, place.doc+".a", place.doc+".m.k")
					}
					if !tellUse(t, h, place.action, got) {
						t.Errorf("%s: the import reports it", got)
						continue
					}
					ask := people
					if place.action == "create" {
						ask = people[len(cond)%len(people):][:1] // each of these writes a document
					}
					for _, w := range ask {
						claims, _ := json.Marshal(map[string]string{"t": w.claim})
						for name, v := range tellOthers() {
							want := answer(v, w).lets(i%2 == 1)
							if let := tellAskAs(t, h, fractionsClaimsHeader(w.uid, string(claims)), place.action, name, docs[name]); let != want {
								t.Errorf("%s: %s of %s by %v gives %t, Firestore %t", got, place.action, name, w, let, want)
							}
						}
					}
				}
			}
		})
	}
	t.Run("two fields", func(t *testing.T) {
		t.Parallel()
		h := newFractionsHarness(t, "    match /docs/{id} { allow get: if true; }")
		for x, v := range tellOthers() {
			for y, w := range tellOthers() {
				kinds := map[string]string{"a": v.kind, "b": w.kind}
				maps.DeleteFunc(kinds, func(_, kind string) bool { return kind == "" })
				h.seed("docs/"+x+"-"+y, fmt.Sprintf(`{"a":%q,"b":%q}`, v.json, w.json), kinds)
			}
		}
		for _, cond := range []string{"resource.data.a == resource.data.b", "resource.data.a != resource.data.b", "!(resource.data.a == resource.data.b)"} {
			if !tellUse(t, h, "get", cond) {
				t.Fatalf("%s: the import reports it", cond)
			}
			for x, v := range tellOthers() {
				for y, w := range tellOthers() {
					want := (v == w) == (cond == "resource.data.a == resource.data.b")
					if let := tellAsk(t, h, "get", x+"-"+y, tellDoc{}); let != want {
						t.Errorf("%s: %s and %s give %t, Firestore %t", cond, x, y, let, want)
					}
				}
			}
		}
	})
}

// TestTellATimeInAnUpdate changes a value of one kind into one of another. Each side of the
// update has kinds of its own, and what an update leaves alone keeps those that it had.
func TestTellATimeInAnUpdate(t *testing.T) {
	const was, is = "resource.data.a", "request.resource.data.a"
	conds := map[string]func(old, now tellValue) tellAnswer{
		is + " is string":  func(_, now tellValue) tellAnswer { return tellIf(now.kind == "") },
		is + " is bytes":   func(_, now tellValue) tellAnswer { return tellIf(now.kind == "bytes") },
		is + " is path":    func(_, now tellValue) tellAnswer { return tellIf(now.kind == "reference") },
		was + " is string": func(old, _ tellValue) tellAnswer { return tellIf(old.kind == "") },
		was + " is bytes":  func(old, _ tellValue) tellAnswer { return tellIf(old.kind == "bytes") },
		is + " == " + was:  func(old, now tellValue) tellAnswer { return tellIf(old == now) },
		is + " != " + was:  func(old, now tellValue) tellAnswer { return tellIf(old != now) },
		is + " is string && !(" + was + " is string)":          func(old, now tellValue) tellAnswer { return tellIf(now.kind == "" && old.kind != "") },
		is + " == '" + tellTime + "'":                          func(_, now tellValue) tellAnswer { return tellIf(now.isText(tellTime)) },
		is + " != '" + tellBytes + "'":                         func(_, now tellValue) tellAnswer { return tellIf(!now.isText(tellBytes)) },
		was + " != '" + tellTime + "'":                         func(old, _ tellValue) tellAnswer { return tellIf(!old.isText(tellTime)) },
		is + " in ['" + tellRef + "', 'q']":                    func(_, now tellValue) tellAnswer { return tellIf(now.isText(tellRef)) },
		"request.resource.data.m.k is string":                  func(_, now tellValue) tellAnswer { return tellIf(now.kind == "") },
		"request.resource.data.l.hasAny(['" + tellTime + "'])": func(_, now tellValue) tellAnswer { return tellIf(now.isText(tellTime)) },
		is + ".matches('.*')": func(_, now tellValue) tellAnswer {
			if now.kind != "" {
				return tellError
			}
			return tellYes
		},
		is + ".size() == 2": func(_, now tellValue) tellAnswer {
			if now.size() < 0 {
				return tellError
			}
			return tellIf(now.size() == 2)
		},
	}
	names := []string{"time", "bytes", "ref", "textT", "textR", "word"}
	doc := func(name string) (string, map[string]string) {
		v := tellOthers()[name]
		d := fmt.Sprintf(`{"a":%q,"m":{"k":%q},"l":[%q]}`, v.json, v.json, v.json)
		if v.kind == "" {
			return d, nil
		}
		return d, map[string]string{"a": v.kind, "m.k": v.kind, "l.0": v.kind}
	}
	h := newFractionsHarness(t, "    match /changed/{id} { allow get: if true; }")
	for cond, answer := range conds {
		for _, negated := range []bool{false, true} {
			got := cond
			if negated {
				got = "!(" + cond + ")"
			}
			h.use(fmt.Sprintf("    match /changed/{id} { allow update: if %s; }", got))
			if len(h.res.Report.Issues) != 0 {
				t.Errorf("%s: the import reports it", got)
				continue
			}
			for _, old := range names {
				data, kinds := doc(old)
				for _, now := range append([]string{""}, names...) {
					id := h.nextID("changed/x")
					h.seed(id, data, kinds)
					to, next, mask := old, `{"z":1}`, []string{"z"}
					var types map[string]string
					if now != "" {
						to, mask = now, []string{"a", "m", "l"}
						next, types = doc(now)
					}
					status, said := h.batchUpdate(fractionsClaimsHeader("alice", ""), id, next, mask, types)
					if status != http.StatusOK && status != http.StatusForbidden {
						t.Fatalf("%s: HTTP %d %s", got, status, said)
					}
					if want := answer(tellOthers()[old], tellOthers()[to]).lets(negated); (status == http.StatusOK) != want {
						t.Errorf("%s: from %s to %q gives HTTP %d, in Firestore it is %t", got, old, now, status, want)
					}
				}
			}
		}
	}
}

// TestTellATimeFromTheStore has get() find a document in the store that queries read, and
// not in the log.
func TestTellATimeFromTheStore(t *testing.T) {
	h, docs, names := tellWorld(t)
	for _, cond := range tellFew {
		c, got := tellFind(t, cond), tellRoot.ReplaceAllString(cond, tellPlaces[2].doc)
		h.use(fmt.Sprintf("    match /docs/{id} { allow get: if %s; }\n    match /kept/{id} { allow delete; }", got))
		if len(h.res.Report.Issues) != 0 {
			t.Errorf("%s: the import reports it", got)
			continue
		}
		for _, name := range names {
			if slices.Contains(strings.Fields(c.open), name) {
				continue
			}
			if let, yes := tellAsk(t, h, "get", name, docs[name]), slices.Contains(strings.Fields(c.yes), name); let != yes {
				t.Errorf("%s: %s gives %t, Firestore %t", got, name, let, yes)
			}
		}
	}
}

// TestTellATimeDemo is a note with a time in one document and the same time as a text in
// another.
func TestTellATimeDemo(t *testing.T) {
	h := newFractionsHarness(t, "    match /notes/{id} { allow get: if true; }")
	h.seed("notes/a-time", `{"at":"2026-07-01T00:00:00.000000Z"}`, map[string]string{"at": "timestamp"})
	h.seed("notes/a-text", `{"at":"2026-07-01T00:00:00.000000Z"}`, nil)
	var wrong []string
	for _, c := range []struct {
		cond       string
		time, text bool
	}{
		{"resource.data.at is string", false, true},
		{"!(resource.data.at is string)", true, false},
		{"resource.data.at == '2026-07-01T00:00:00.000000Z'", false, true},
		{"resource.data.at in ['2026-07-01T00:00:00.000000Z']", false, true},
		{"resource.data.at.matches('2026.*')", false, true},
	} {
		h.use("    match /notes/{id} { allow get: if " + c.cond + "; }")
		said := "allow get: if " + c.cond
		for _, d := range []struct {
			id   string
			want bool
		}{{"a-time", c.time}, {"a-text", c.text}} {
			status, _ := h.doRaw(fractionsClaimsHeader("alice", ""), http.MethodGet, "/v1/documents/notes/"+d.id, "")
			said += fmt.Sprintf("\n    %s: HTTP %d", d.id, status)
			if (status == http.StatusOK) != d.want {
				wrong = append(wrong, c.cond+" for "+d.id)
			}
		}
		fmt.Println(said)
	}
	if wrong != nil {
		t.Errorf("Firestore gives another answer to:\n%s", strings.Join(wrong, "\n"))
	}
}
