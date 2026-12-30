package rules

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/cedar-policy/cedar-go/types"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// ErrBadInput wraps errors in request data that does not fit the schema.
var ErrBadInput = errors.New("input does not match the schema")

// ErrUnavailable is the error of a decision that needs a document which
// can't be read right now. Nothing was decided; asking again may help.
var ErrUnavailable = errors.New("rules: a document that the rules need can't be read right now")

// toValue converts a JSON-decoded value into the Cedar value the schema
// expects. This is what lets a Firestore-style document, where an owner is
// just a string id and a timestamp is an RFC 3339 string, become a typed
// Cedar entity without the caller knowing Cedar.
//
// Entity references found along the way are appended to refs, so the engine
// can load them.
func toValue(t resolved.IsType, v any, refs *[]types.EntityUID) (types.Value, error) {
	switch t := t.(type) {
	case resolved.StringType:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("want string, got %T", v)
		}
		return types.String(s), nil
	case resolved.LongType:
		switch n := v.(type) {
		case float64:
			if n != float64(int64(n)) || n >= 1<<63 {
				return nil, fmt.Errorf("want integer, got %v", n)
			}
			return types.Long(int64(n)), nil
		case int:
			return types.Long(n), nil
		case int64:
			return types.Long(n), nil
		}
		return nil, fmt.Errorf("want integer, got %T", v)
	case resolved.BoolType:
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("want bool, got %T", v)
		}
		return types.Boolean(b), nil
	case resolved.EntityType:
		uid, err := toUID(types.EntityType(t), v)
		if err != nil {
			return nil, err
		}
		*refs = append(*refs, uid)
		return uid, nil
	case resolved.SetType:
		list, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("want list, got %T", v)
		}
		out := make([]types.Value, 0, len(list))
		for i, e := range list {
			cv, err := toValue(t.Element, e, refs)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out = append(out, cv)
		}
		return types.NewSet(out...), nil
	case resolved.RecordType:
		if isNumber(t) {
			return numberValue(v)
		}
		if isParts(t) {
			return partsValue(v)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("want object, got %T", v)
		}
		return toRecord(t, m, refs)
	case resolved.ExtensionType:
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("want string for %s, got %T", t, v)
		}
		switch t {
		case "datetime":
			ts, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, err
			}
			return types.NewDatetime(ts), nil
		case "decimal":
			return types.ParseDecimal(s)
		case "ipaddr":
			return types.ParseIPAddr(s)
		case "duration":
			return types.ParseDuration(s)
		}
		return nil, fmt.Errorf("unsupported extension type %s", t)
	}
	return nil, fmt.Errorf("unsupported schema type %T", t)
}

// toRecord converts an object, dropping attributes the schema does not
// declare. Firestore documents may carry fields the rules never mention;
// those are not the rules engine's business.
func toRecord(shape resolved.RecordType, m map[string]any, refs *[]types.EntityUID) (types.Record, error) {
	out := types.RecordMap{}
	for name, attr := range shape {
		v, ok := m[string(name)]
		if !ok || v == nil {
			if !attr.Optional {
				return types.Record{}, fmt.Errorf("missing required attribute %q", name)
			}
			continue
		}
		cv, err := toValue(attr.Type, v, refs)
		if err != nil {
			return types.Record{}, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = cv
	}
	return types.NewRecord(out), nil
}

// FittedAttr in the schema of an entity type says that its documents have no
// schema, as with rules imported from Firestore: a loaded value of another type
// than the policies expect is no error. No entity has the attribute.
const FittedAttr = "__fitted__"

// fitted is attrs without the values that don't fit shape, if it has
// FittedAttr. __keys__ then has the names of them all, so that the policies can
// tell a value that is left out from one that isn't there.
func fitted(shape resolved.RecordType, attrs map[string]any) map[string]any {
	return fittedTyped(shape, attrs, nil)
}

func fittedTyped(shape resolved.RecordType, attrs map[string]any, typs map[string]string) map[string]any {
	if _, ok := shape[FittedAttr]; !ok {
		return attrs
	}
	attrs = rewriteTextKinds(shape, attrs, typs, "")
	out := make(map[string]any, len(attrs)+1)
	keys := make([]any, 0, len(attrs))
	for name, v := range attrs {
		keys = append(keys, name)
		if attr, ok := shape[types.String(name)]; ok && v != nil {
			if v, ok := fittedValue(attr.Type, v); ok {
				out[name] = v
			}
		}
	}
	out["__keys__"] = keys
	return out
}

// fittedValue is v as fitted keeps it, false if it doesn't fit t. In a map only
// what doesn't fit is left out.
func fittedValue(t resolved.IsType, v any) (any, bool) {
	rec, ok := t.(resolved.RecordType)
	m, isMap := v.(map[string]any)
	if !ok || !isMap || isNumber(rec) || isParts(rec) {
		var refs []types.EntityUID
		_, err := toValue(t, v, &refs)
		return v, err == nil
	}
	out := make(map[string]any, len(m))
	for name, attr := range rec {
		if e, there := m[string(name)]; there && e != nil {
			if e, ok := fittedValue(attr.Type, e); ok {
				out[string(name)] = e
				continue
			}
		}
		if !attr.Optional {
			return nil, false
		}
	}
	return out, true
}

// rewriteTextKinds is attrs with a timestamp, bytes or a reference, where the
// schema takes a text, as a text that equals no document's text. A field the
// schema takes as a datetime keeps its RFC 3339 text.
func rewriteTextKinds(shape resolved.RecordType, attrs map[string]any, typs map[string]string, prefix string) map[string]any {
	if len(typs) == 0 || attrs == nil {
		return attrs
	}
	out := maps.Clone(attrs)
	for name, attr := range shape {
		if string(name) == FittedAttr || string(name) == "__keys__" || string(name) == "__sizes__" || string(name) == "__distinct__" || string(name) == "__next__" {
			continue
		}
		v, ok := out[string(name)]
		if !ok || v == nil {
			continue
		}
		path := string(name)
		if prefix != "" {
			path = prefix + "." + path
		}
		out[string(name)] = rewriteTextKind(attr.Type, v, typs, path)
	}
	return out
}

func rewriteTextKind(t resolved.IsType, v any, typs map[string]string, path string) any {
	kind := typs[path]
	switch t := t.(type) {
	case resolved.StringType:
		if s, ok := v.(string); ok && (kind == "timestamp" || kind == "bytes" || kind == "reference") {
			return "\x00" + kind + ":" + s
		}
	case resolved.SetType:
		list, ok := v.([]any)
		if !ok {
			return v
		}
		out := make([]any, len(list))
		for i, e := range list {
			out[i] = rewriteTextKind(t.Element, e, typs, path+"."+strconv.Itoa(i))
		}
		return out
	case resolved.RecordType:
		m, ok := v.(map[string]any)
		if !ok || isNumber(t) || isParts(t) {
			return v
		}
		return rewriteTextKinds(t, m, typs, path)
	}
	return v
}

// toUID accepts "id", {"type": T, "id": "id"} or {"id": "id"}.
func toUID(et types.EntityType, v any) (types.EntityUID, error) {
	switch x := v.(type) {
	case string:
		return types.NewEntityUID(et, types.String(x)), nil
	case map[string]any:
		id, _ := x["id"].(string)
		if t, ok := x["type"].(string); ok && t != "" {
			et = types.EntityType(t)
		}
		if id == "" {
			return types.EntityUID{}, fmt.Errorf("entity reference needs an id")
		}
		return types.NewEntityUID(et, types.String(id)), nil
	}
	return types.EntityUID{}, fmt.Errorf("want entity id, got %T", v)
}

// entityFromAttrs builds a typed entity from raw attributes using the schema.
func entityFromAttrs(s *resolved.Schema, uid types.EntityUID, attrs map[string]any, parents []types.EntityUID, refs *[]types.EntityUID) (types.Entity, error) {
	def, ok := s.Entities[uid.Type]
	if !ok {
		if _, isEnum := s.Enums[uid.Type]; isEnum {
			return types.Entity{UID: uid}, nil
		}
		return types.Entity{}, fmt.Errorf("%w: unknown entity type %s", ErrBadInput, uid.Type)
	}
	rec, err := toRecord(def.Shape, attrs, refs)
	if err != nil {
		return types.Entity{}, fmt.Errorf("%w: %s: %w", ErrBadInput, uid, err)
	}
	*refs = append(*refs, parents...)
	return types.Entity{UID: uid, Parents: types.NewEntityUIDSet(parents...), Attributes: rec}, nil
}
