package rules

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func TestDecodeValue(t *testing.T) {
	for s, want := range map[string]any{
		"null": nil, "s:": "", "s:null": "null", "b:true": true, "b:false": false, "n:9007199254740993": int64(9007199254740993), "n:-1.5": -1.5,
		"l:[]": []any{}, `l:["n:1","l:[\"s:a,b\"]"]`: []any{int64(1), []any{"a,b"}}, "m:{}": map[string]any{},
		`m:{"a\"":"null","b":"s:x"}`: map[string]any{`a"`: nil, "b": "x"},
	} {
		if got, ok := decodeValue(s); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s is %#v, %v, want %#v", s, got, ok, want)
		}
	}
	for _, s := range []string{"", "s", "nil", "b:yes", "n:", "n:x", "n:+Inf", "t:2026-01-01T00:00:00Z", "y:ab", "l:", "l:[x]", `l:["s:a"`, `l:["x"]`, `m:{"a"}`, `m:{"a":"x"}`} {
		if got, ok := decodeValue(s); ok {
			t.Errorf("%q is %#v, want nothing", s, got)
		}
	}
	if got, ok := decodeValue("n:1e400"); ok && math.IsInf(got.(float64), 0) {
		t.Error("an infinity isn't refused")
	}
}

func TestFieldPath(t *testing.T) {
	for want, names := range map[string][]string{"a.b-c": {"a", "b-c"}, "`a.b`.c": {"a.b", "c"}, "`a\\`b\\\\`": {"a`b\\"}, "`1`": {"1"}} {
		if got := FieldPath(names...); got != want {
			t.Errorf("%q is %s, want %s", names, got, want)
		}
	}
}

func TestUnknownFromAnOlderService(t *testing.T) {
	var got []Unknown
	if err := json.Unmarshal([]byte(`["lookups.r0",{"name":"values.v0","field":"a"}]`), &got); err != nil {
		t.Fatal(err)
	}
	if want := []Unknown{{Name: "lookups.r0"}, {Name: "values.v0", Field: "a"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
}
