package schemas

import (
	"fmt"
	"strings"
)

// CheckReads checks a consumer's declaration that it reads fields of typ's
// data: typ (with or without the dev.flyerbase. prefix) must have a schema,
// and each dotted field path must be one the schema allows. The walk stops
// at a free-form object, such as a document's fields, and at a property an
// object without additionalProperties: false doesn't list.
func CheckReads(typ string, fields []string) error { return mustLoad().CheckReads(typ, fields) }

// CheckReads checks a consumer's declaration against the set.
func (s *Set) CheckReads(typ string, fields []string) error {
	if !strings.HasPrefix(typ, "dev.flyerbase.") {
		typ = "dev.flyerbase." + typ
	}
	if _, ok := s.data[typ]; !ok {
		return fmt.Errorf("%w: %s has no schema", ErrInvalid, typ)
	}
	raw := s.raw[typ]
	var missing []string
	for _, f := range fields {
		if f == "" || !allows(raw, strings.Split(f, ".")) {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s data has no field %s", ErrInvalid, typ, strings.Join(missing, ", "))
	}
	return nil
}

// allows reports whether the schema admits a value at path.
func allows(sc any, path []string) bool {
	m, ok := sc.(map[string]any)
	if !ok {
		return sc == true
	}
	if len(path) == 0 {
		return true
	}
	for _, k := range []string{"oneOf", "anyOf", "allOf"} {
		if l, ok := m[k].([]any); ok {
			for _, b := range l {
				if allows(merge(m, b, k), path) {
					return true
				}
			}
			return false
		}
	}
	seg, rest := path[0], path[1:]
	if seg == "*" {
		if items, ok := m["items"]; ok {
			return allows(items, rest)
		}
		return false
	}
	if props, ok := m["properties"].(map[string]any); ok {
		if p, ok := props[seg]; ok {
			return allows(p, rest)
		}
	}
	switch ap := m["additionalProperties"].(type) {
	case bool:
		return ap
	case map[string]any:
		return allows(ap, rest)
	}
	// No additionalProperties: an object takes any other property.
	return isObject(m)
}

// merge lays a oneOf/anyOf/allOf branch over the schema around it, so a
// branch that only adds "required" still sees the outer properties.
func merge(outer map[string]any, branch any, without string) any {
	b, ok := branch.(map[string]any)
	if !ok {
		return branch
	}
	out := map[string]any{}
	for k, v := range outer {
		if k != without {
			out[k] = v
		}
	}
	for k, v := range b {
		if k == "properties" {
			props := map[string]any{}
			if op, ok := outer["properties"].(map[string]any); ok {
				for pk, pv := range op {
					props[pk] = pv
				}
			}
			for pk, pv := range v.(map[string]any) {
				props[pk] = pv
			}
			out[k] = props
			continue
		}
		out[k] = v
	}
	return out
}

func isObject(m map[string]any) bool {
	switch t := m["type"].(type) {
	case string:
		return t == "object"
	case []any:
		for _, x := range t {
			if x == "object" {
				return true
			}
		}
		return false
	}
	_, hasProps := m["properties"]
	return hasProps
}
