package rules

import (
	"errors"
	"fmt"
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

// toRecordLoaded is toRecord for a document the engine looked up. The
// stored value can be of another type than the rules expect: that field is
// left out, so a rule that reads it fails closed instead of refusing the
// request.
func toRecordLoaded(shape resolved.RecordType, m map[string]any, refs *[]types.EntityUID) (types.Record, error) {
	out := types.RecordMap{}
	for name, attr := range shape {
		v, ok := m[string(name)]
		if !ok || v == nil {
			if !attr.Optional {
				return types.Record{}, fmt.Errorf("missing required attribute %q", name)
			}
			continue
		}
		cv, err := toValueLoaded(attr.Type, v, refs)
		if err != nil {
			if attr.Optional {
				continue
			}
			return types.Record{}, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = cv
	}
	return types.NewRecord(out), nil
}

func toValueLoaded(t resolved.IsType, v any, refs *[]types.EntityUID) (types.Value, error) {
	if rec, ok := t.(resolved.RecordType); ok && !isNumber(rec) && !isParts(rec) {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("want object, got %T", v)
		}
		return toRecordLoaded(rec, m, refs)
	}
	return toValue(t, v, refs)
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

func entityFromLoaded(s *resolved.Schema, uid types.EntityUID, attrs map[string]any, parents []types.EntityUID, refs *[]types.EntityUID) (types.Entity, error) {
	def, ok := s.Entities[uid.Type]
	if !ok {
		if _, isEnum := s.Enums[uid.Type]; isEnum {
			return types.Entity{UID: uid}, nil
		}
		return types.Entity{}, fmt.Errorf("%w: unknown entity type %s", ErrBadInput, uid.Type)
	}
	convert := toRecord
	if _, imported := def.Shape["__keys__"]; imported {
		// Imported Firestore documents are stored without a schema. A field
		// of another type than the rules expect is left out, so a rule that
		// reads it fails closed instead of refusing the request.
		convert = toRecordLoaded
	}
	rec, err := convert(def.Shape, attrs, refs)
	if err != nil {
		return types.Entity{}, fmt.Errorf("%w: %s: %w", ErrBadInput, uid, err)
	}
	*refs = append(*refs, parents...)
	return types.Entity{UID: uid, Parents: types.NewEntityUIDSet(parents...), Attributes: rec}, nil
}
