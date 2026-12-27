package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func fromRemoteConfig(t *testing.T, template string) (*FlagSet, []string) {
	t.Helper()
	set, lost, err := FromRemoteConfig([]byte(template))
	if err != nil {
		t.Fatalf("%v:\n%s", err, template)
	}
	return set, lost
}

// What a person gets to read before they publish it.
func TestFromRemoteConfig(t *testing.T) {
	set, lost := fromRemoteConfig(t, `{
		"conditions": [
			{"name": "default", "expression": "percent <= 5"},
			{"name": "iPhones", "expression": "device.os == 'ios'"},
			{"name": "Men & \"Women\" <1>", "expression": "percent('new shop') between 12.5 and 50 && percent > 10"},
			{"name": "Nobody", "expression": "percent <= 10 && percent > 20"},
			{"name": "Everyone", "expression": "percent <= 100"}],
		"parameters": {
			"shop": {"valueType": "NUMBER", "defaultValue": {"value": "12345678901234567890"}, "conditionalValues": {
				"Everyone": {"value": "4"}, "Nobody": {"value": "3"}, "Men & \"Women\" <1>": {"value": "2"}, "iPhones": {"value": "1"}, "default": {"value": "0.10"}}},
			"title": {"defaultValue": {"value": "Fish & <chips>"}}},
		"parameterGroups": {"More": {"parameters": {"off": {"valueType": "BOOLEAN", "defaultValue": {"useInAppDefault": true}}}}}}`)
	quarter := func(share string) string {
		return `{"==":[{"fractional":[{"cat":[` + share + `]},"in"]}`
	}
	want := map[string]Flag{
		"shop": {State: "ENABLED", DefaultVariant: "default", Variants: map[string]json.RawMessage{
			"default": json.RawMessage("12345678901234567890"), "default_": json.RawMessage("0.10"),
			"Men _ _Women_ _1_": json.RawMessage("2"), "Everyone": json.RawMessage("4")},
			Targeting: json.RawMessage(`{"if":[` +
				quarter(`"percent ",{"var":"targetingKey"}]},["in",5],["out",95]`) + `,"default_",` +
				`{"and":[` + quarter(`"percent ",{"var":"targetingKey"}]},["out",10],["in",90]`) + `,` +
				quarter(`"percent('new shop') ",{"var":"targetingKey"}]},["out",125],["in",375],["out",500]`) + `]},"Men _ _Women_ _1_",` +
				`true,"Everyone"]}`)},
		"title": {State: "ENABLED", DefaultVariant: "default", Variants: map[string]json.RawMessage{"default": json.RawMessage(`"Fish & <chips>"`)}},
		"off":   {State: "ENABLED", Variants: map[string]json.RawMessage{"unused": json.RawMessage("false")}},
	}
	if !reflect.DeepEqual(set.Flags, want) {
		got, _ := json.MarshalIndent(set.Flags, "", " ")
		w, _ := json.MarshalIndent(want, "", " ")
		t.Errorf("the flags are\n%s\nwant\n%s", got, w)
	}
	if want := []string{`the condition "iPhones" has no counterpart. Without its value: shop`}; !reflect.DeepEqual(lost, want) {
		t.Errorf("it says %q, want %q", lost, want)
	}
}

// What stands under a condition without a counterpart is lost, whatever it is. The app's own default under
// any other condition is lost only where the parameter has another one.
func TestFromRemoteConfigSaysWhoLoses(t *testing.T) {
	const app, personal = `{"useInAppDefault": true}`, `{"personalizationValue": {"personalizationId": "x"}}`
	for _, c := range []struct{ name, first, lost, last, def, says, targeting string }{
		{"a plain value", app, `{"value": "a"}`, "", app, "lost", ""},
		{"the app's own, as by default", app, app, "", app, "lost", ""},
		{"the app's own, before another value", app, app, `{"value": "a"}`, app, "lost", `{"if":[FIRST,null,LAST,"last"]}`},
		{"the app's own, instead of a default", app, app, `{"value": "a"}`, `{"value": "d"}`, "first,lost", `{"if":[LAST,"last"]}`},
		{"what Firebase works out", personal, personal, "", `{"value": "d"}`, "first,lost", ""},
		{"a default that Firebase works out", `{"value": "a"}`, app, "", personal, "lost,default", `{"if":[FIRST,"first"]}`},
	} {
		values := `"first": ` + c.first + `, "lost": ` + c.lost
		if c.last != "" {
			values += `, "last": ` + c.last
		}
		set, lost := fromRemoteConfig(t, `{"conditions": [{"name": "first", "expression": "percent <= 50"}, {"name": "lost", "expression": "app.id == 'x'"}, {"name": "last", "expression": "percent > 50"}],
			"parameters": {"it": {"defaultValue": `+c.def+`, "conditionalValues": {`+values+`}}}}`)
		var says []string
		for _, line := range lost {
			if !strings.HasSuffix(line, ": it") {
				t.Errorf("%s: it says %q, want the parameter's name at the end", c.name, line)
			}
			for _, w := range []string{"first", "lost", "last", "default"} {
				if strings.Contains(line, w) {
					says = append(says, w)
				}
			}
		}
		share := func(weights string) string {
			return `{"==":[{"fractional":[{"cat":["percent ",{"var":"targetingKey"}]},` + weights + `]},"in"]}`
		}
		want := strings.NewReplacer("FIRST", share(`["in",50],["out",50]`), "LAST", share(`["out",50],["in",50]`)).Replace(c.targeting)
		if got := string(set.Flags["it"].Targeting); strings.Join(says, ",") != c.says || got != want {
			t.Errorf("%s: it names %q and targets by\n%s, want %q and\n%s", c.name, says, got, c.says, want)
		}
	}
}

func TestPercentRule(t *testing.T) {
	is := func(expression string) string {
		rule, ok := percentRule(expression)
		if !ok {
			return "no"
		}
		return string(plainJSON(rule))
	}
	share := func(key, weights string) string {
		return `{"==":[{"fractional":[{"cat":["` + key + ` ",{"var":"targetingKey"}]},` + weights + `]},"in"]}`
	}
	for expression, want := range map[string]string{
		"percent<=7":                      share("percent", `["in",7],["out",93]`),
		"  percent  >  7.50  ":            share("percent", `["out",75],["in",925]`),
		"percent <= 0.000001":             share("percent", `["in",1],["out",99999999]`),
		"percent <= 0.0000001":            "null",
		"percent ('a&&b') <= 7":           share("percent('a&&b')", `["in",7],["out",93]`),
		`percent("a") between 1 and 2`:    share("percent('a')", `["out",1],["in",1],["out",98]`),
		"percent('') > 7":                 share("percent('')", `["out",7],["in",93]`),
		"percent > 1 && percent <= 99999": share("percent", `["out",1],["in",99]`),
		"percent <= 100 && percent > 0":   "true",
		"percent > 100":                   "null",
		"percent between 7 and 7":         "null",
		"":                                "no",
		"true":                            "no",
		"percent":                         "no",
		"percent <= ":                     "no",
		"percent <= -7":                   "no",
		"percent <= 7%":                   "no",
		"percent <= 1.2.3":                "no",
		"percent <= 7 &&":                 "no",
		"&& percent <= 7":                 "no",
		"percent <= 7 & percent > 3":      "no",
		"percent <= 7 percent > 3":        "no",
		"(percent <= 7)":                  "no",
		"percent between 7":               "no",
		"percent between 7 and 9 and 11":  "no",
		"percent('a <= 7":                 "no",
		`percent('a\'b') <= 7`:            "no",
		"device.percent <= 7":             "no",
		"percent <= 7 && device.os == ''": "no",
	} {
		if got := is(expression); got != want {
			t.Errorf("%q is %s, want %s", expression, got, want)
		}
	}
}

func TestFromRemoteConfigRefuses(t *testing.T) {
	param := func(kind, def, other string) string {
		return `{"conditions": [{"name": "Some", "expression": "device.os == 'ios'"}], "parameters": {"it": {"valueType": "` + kind + `",
			"defaultValue": {"value": ` + def + `}, "conditionalValues": {"Some": {"value": ` + other + `}}}}}`
	}
	for template, want := range map[string]string{
		`{"flags": {"it": {"state": "ENABLED"}}}`: "no parameters",
		`null`: "no parameters",
		`{"parameters": {"it": {"defaultValue": {"value": 1}}}}`:                                                "not a Remote Config template",
		`{"parameters": {"a b": {"defaultValue": {"value": "1"}}}}`:                                             `"a b"`,
		`{"parameters": {"it": {}}, "parameterGroups": {"More": {"parameters": {"it": {}}}}}`:                   "it twice",
		`{"parameters": {"it": {"defaultValue": {"value": ""}, "conditionalValues": {"Gone": {"value": ""}}}}}`: `it: it has a value for the condition "Gone"`,
		param("JSON", `"null"`, `"{}"`):                                                                         "it: its default: null",
		param("JSON", `"[]"`, `"{}"`):                                                                           `it: under the condition "Some": it has a list and an object`,
		param("NUMBER", `"1"`, `"0x10"`):                                                                        `it: under the condition "Some": "0x10" isn't a number`,
		param("NUMBER", `"1e999"`, `"1"`):                                                                       `can't read "1e999"`,
		param("BOOLEAN", `"true"`, `"\"true\""`):                                                                "neither true nor false",
	} {
		if set, _, err := FromRemoteConfig([]byte(template)); err == nil || set != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s\ngives %v and says %v, want %q", template, set, err, want)
		}
	}
	// A list is JSON like an object.
	if set, _ := fromRemoteConfig(t, param("JSON", `"[1, {}]"`, `"[]"`)); string(set.Flags["it"].Variants["default"]) != "[1, {}]" {
		t.Errorf("a list came over as %s", set.Flags["it"].Variants)
	}
}
