package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// remoteConfig is a Firebase Remote Config template, as
// firebase remoteconfig:get saves it.
type remoteConfig struct {
	Conditions []struct {
		Name       string `json:"name"`
		Expression string `json:"expression"`
	} `json:"conditions"`
	Parameters      map[string]rcParameter `json:"parameters"`
	ParameterGroups map[string]struct {
		Parameters map[string]rcParameter `json:"parameters"`
	} `json:"parameterGroups"`
}

type rcParameter struct {
	DefaultValue      rcValue            `json:"defaultValue"`
	ConditionalValues map[string]rcValue `json:"conditionalValues"`
	ValueType         string             `json:"valueType"`
}

// rcValue is a plain value or none: the app's own default, or one that
// Firebase works out for each user (a personalization or a rollout).
type rcValue struct {
	Value           *string `json:"value"`
	UseInAppDefault bool    `json:"useInAppDefault"`
}

// FromRemoteConfig makes a flag set of a Firebase Remote Config template: a
// flag for each parameter, with targeting for its conditions on random
// percentages of the users. What flagd can't decide from the user's key alone
// has no counterpart, and lost says so, a line for each condition with the
// parameters that go without its value.
func FromRemoteConfig(template []byte) (set *FlagSet, lost []string, err error) {
	var rc remoteConfig
	if err := json.Unmarshal(template, &rc); err != nil {
		return nil, nil, fmt.Errorf("not a Remote Config template: %w", err)
	}
	params := maps.Clone(rc.Parameters)
	for _, g := range rc.ParameterGroups {
		for name, p := range g.Parameters {
			if _, twice := params[name]; twice {
				return nil, nil, fmt.Errorf("the template has the parameter %s twice", name)
			}
			if params == nil {
				params = map[string]rcParameter{}
			}
			params[name] = p
		}
	}
	if len(params) == 0 {
		return nil, nil, errors.New("not a Remote Config template: it has no parameters")
	}
	conds := make([]rcCondition, len(rc.Conditions))
	for i, c := range rc.Conditions {
		conds[i] = rcCondition{name: c.Name}
		conds[i].rule, conds[i].known = percentRule(c.Expression)
	}

	set = &FlagSet{Schema: "https://flagd.dev/schema/v0/flags.json", Flags: map[string]Flag{}}
	without := map[string][]string{} // parameters by the condition whose value they lose
	for _, name := range slices.Sorted(maps.Keys(params)) {
		f, loses, err := params[name].flag(conds)
		if err != nil {
			return nil, nil, fmt.Errorf("parameter %s: %w", name, err)
		}
		for _, c := range loses {
			without[c] = append(without[c], name)
		}
		set.Flags[name] = f
	}
	for _, c := range conds {
		if names := strings.Join(without[c.name], ", "); names != "" && c.known {
			lost = append(lost, fmt.Sprintf("a value under the condition \"%s\" has no counterpart. Without it: %s", c.name, names))
		} else if names != "" {
			lost = append(lost, fmt.Sprintf("the condition \"%s\" has no counterpart. Without its value: %s", c.name, names))
		}
	}
	if names := without[rcDefault]; len(names) > 0 {
		lost = append(lost, "a default value that Firebase works out itself has no counterpart. Without one: "+strings.Join(names, ", "))
	}
	// What a flag's name can be, for one, is for Parse to say.
	if _, err := Parse(set.Canonical()); err != nil {
		return nil, nil, err
	}
	return set, lost, nil
}

// rcCondition is one of the template's conditions. known says that it has a
// counterpart: rule, as JSON Logic, or nil if it takes in nobody.
type rcCondition struct {
	name  string
	rule  any
	known bool
}

// rcDefault stands for a parameter's default among the names of conditions,
// which are never empty.
const rcDefault = ""

// flag makes a parameter's flag. Its targeting has the conditions in the
// template's order, since the first one that applies gives the value.
func (p rcParameter) flag(conds []rcCondition) (f Flag, loses []string, err error) {
	f = Flag{State: "ENABLED", Variants: map[string]json.RawMessage{}}
	var kind string
	add := func(name string, v rcValue) (string, error) {
		raw, k, err := rcJSON(p.ValueType, *v.Value)
		if err != nil {
			return "", err
		}
		if kind != "" && k != kind {
			return "", fmt.Errorf("it has %s and %s, and the values of a flag are all of one type", kind, k)
		}
		kind = k
		for name = variantName(name); f.Variants[name] != nil; {
			name += "_"
		}
		f.Variants[name] = raw
		return name, nil
	}
	if p.DefaultValue.Value != nil {
		if f.DefaultVariant, err = add("default", p.DefaultValue); err != nil {
			return f, nil, fmt.Errorf("its default: %w", err)
		}
	} else if p.DefaultValue.personal() {
		loses = append(loses, rcDefault)
	}

	chain := []any{} // condition, variant, condition, variant
	last := 0        // where it ends, without conditions that change nothing
	left := maps.Clone(p.ConditionalValues)
	for _, c := range conds {
		v, ok := left[c.name]
		if !ok {
			continue
		}
		delete(left, c.name)
		switch {
		case v.Value != nil:
			// A value that is lost or that nobody gets has to be right, too.
			variant, err := add(c.name, v)
			if err != nil {
				return f, nil, fmt.Errorf("under the condition %q: %w", c.name, err)
			}
			if !c.known || c.rule == nil {
				delete(f.Variants, variant)
			}
			if !c.known {
				loses = append(loses, c.name)
			} else if c.rule != nil {
				chain = append(chain, c.rule, variant)
				last = len(chain)
			}
		case !c.known || v.personal() || p.DefaultValue.Value != nil:
			// flagd can't take a value back: without a variant it gives the
			// default, and not the app's own.
			loses = append(loses, c.name)
		case c.rule != nil: // the app's own default, which is the flag's too
			chain = append(chain, c.rule, nil)
		}
	}
	for _, c := range slices.Sorted(maps.Keys(left)) {
		return f, nil, fmt.Errorf("it has a value for the condition %q, which the template doesn't have", c)
	}
	if last > 0 {
		f.Targeting = plainJSON(map[string]any{"if": chain[:last]})
	}
	if len(f.Variants) == 0 {
		// Every flag has a variant. No client ever gets this one.
		zero := map[string]string{"BOOLEAN": "false", "NUMBER": "0", "JSON": "{}"}[p.ValueType]
		f.Variants["unused"], _, _ = rcJSON(p.ValueType, zero)
	}
	return f, loses, nil
}

// personal says that Firebase works the value out for each user.
func (v rcValue) personal() bool {
	return v.Value == nil && !v.UseInAppDefault
}

// rcJSON turns a value's text into JSON of the parameter's type, and names
// flagd's type for it.
func rcJSON(valueType, text string) (raw json.RawMessage, kind string, err error) {
	if valueType != "BOOLEAN" && valueType != "NUMBER" && valueType != "JSON" {
		return plainJSON(text), "text", nil
	}
	var v any
	err = json.Unmarshal([]byte(text), &v)
	switch v.(type) {
	case bool:
		kind = "a boolean"
	case float64:
		kind = "a number"
	case string:
		kind = "text"
	case map[string]any:
		kind = "an object"
	case []any:
		kind = "a list"
	}
	switch {
	case valueType == "BOOLEAN" && kind != "a boolean":
		return nil, "", fmt.Errorf("%q is neither true nor false", text)
	case valueType == "NUMBER" && kind != "a number":
		return nil, "", fmt.Errorf("%q isn't a number", text)
	case err != nil:
		return nil, "", fmt.Errorf("can't read %q: %w", text, err)
	case v == nil:
		return nil, "", errors.New("null can't be the value of a flag")
	}
	return json.RawMessage(strings.TrimSpace(text)), kind, nil
}

// variantName is a condition's name as flagd takes it from targeting: it
// doesn't find a variant with a character that JSON escapes in its name.
func variantName(condition string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("\"\\<>&\u2028\u2029", r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, condition)
}

// percentOne is a millionth of a percent, the smallest share that Remote
// Config tells apart.
const (
	percentOne = 1_000_000
	percentAll = 100 * percentOne
)

var percentPart = regexp.MustCompile(`^\s*percent\s*(?:\(\s*(?:'([^'\\]*)'|"([^"\\]*)")\s*\)\s*)?` +
	`(?:(<=|>)\s*(\d+(?:\.\d+)?)|between\s+(\d+(?:\.\d+)?)\s+and\s+(\d+(?:\.\d+)?))\s*(&&|$)`)

// percentRule turns a condition on random percentages alone into JSON Logic:
// percent or percent('seed') with <= N, > N or between A and B, or several of
// these with && between them. It is nil for one that takes in nobody, and any
// other condition isn't ok.
//
// Each user has one number from 0 to 100 for each seed, and a part takes in
// those above from and up to to.
func percentRule(expression string) (rule any, ok bool) {
	type share struct{ from, to int64 }
	shares := map[string]share{}
	for rest := expression; ; {
		m := percentPart.FindStringSubmatch(rest)
		if m == nil {
			return nil, false
		}
		rest = rest[len(m[0]):]
		key := "percent"
		if seed := m[1] + m[2]; strings.Contains(m[0], "(") {
			key = "percent('" + seed + "')"
		}
		s, seen := shares[key]
		if !seen {
			s = share{0, percentAll}
		}
		switch m[3] {
		case "<=":
			s.to = min(s.to, percentOf(m[4]))
		case ">":
			s.from = max(s.from, percentOf(m[4]))
		default:
			s.from, s.to = max(s.from, percentOf(m[5])), min(s.to, percentOf(m[6]))
		}
		shares[key] = s
		if m[7] == "" {
			break
		}
	}
	all := []any{}
	for _, key := range slices.Sorted(maps.Keys(shares)) {
		s := shares[key]
		if s.from >= s.to {
			return nil, true
		}
		if s.from > 0 || s.to < percentAll {
			all = append(all, inShare(key, s.from, s.to))
		}
	}
	switch len(all) {
	case 0:
		return true, true
	case 1:
		return all[0], true
	}
	return map[string]any{"and": all}, true
}

// percentOf reads a percentage, and more than 100 is everybody as well.
func percentOf(s string) int64 {
	n, _ := strconv.ParseFloat(s, 64)
	return int64(min(math.Round(n*percentOne), percentAll))
}

// inShare is whether a user's number for a seed is in a share, by flagd's
// fractional: it hashes the text that it goes by to a place among the weights.
// The place doesn't depend on the weights, so a user keeps it in every rule.
func inShare(key string, from, to int64) any {
	total := int64(percentAll)
	for ; total > 100 && from%10 == 0 && to%10 == 0; total /= 10 {
		from, to = from/10, to/10
	}
	by := []any{map[string]any{"cat": []any{key + " ", map[string]any{"var": "targetingKey"}}}}
	if from > 0 {
		by = append(by, []any{"out", from})
	}
	by = append(by, []any{"in", to - from})
	if to < total {
		by = append(by, []any{"out", total - to})
	}
	return map[string]any{"==": []any{map[string]any{"fractional": by}, "in"}}
}

// plainJSON is v as JSON in which <, > and & stay as they are.
func plainJSON(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // of texts, numbers, lists and maps, which can't fail
	return bytes.TrimSpace(b.Bytes())
}
