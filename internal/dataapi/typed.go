package dataapi

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
)

// TypesHelp tells a model how to name the types of values in a write.
const TypesHelp = `the values that are not plain JSON, by field path, such as {"startsAt": "timestamp", "log.0.at": "timestamp"}. ` +
	`timestamp: an RFC 3339 time with its zone. reference: a document path. bytes: base64. geopoint: {"latitude": n, "longitude": n}. ` +
	`Without it a time is stored as plain text, and apps no longer read it as a time. A document's own types come with it when you read it.`

// TypedWrite is the body of a batch with one write, for a caller that names the types
// of its values: only a batch takes those. A time may be in any form of RFC 3339; it
// is sent as documents hold it. mask is for an update. It doesn't change data.
func TypedWrite(op, path string, data map[string]any, types map[string]string, mask []string) map[string]any {
	for k, t := range types {
		if t != TypeTimestamp {
			continue
		}
		segs, err := query.TypePath(k)
		if err != nil {
			continue // the Data API says what is wrong with it
		}
		if _, ok := data[k]; ok && op == "update" {
			segs = []string{k} // the field's path is its name here
		}
		data, _ = inUTC(data, segs).(map[string]any)
	}
	w := map[string]any{"op": op, "path": path, "data": data, "types": types}
	if op == "update" {
		w["updateMask"] = mask
	}
	return map[string]any{"writes": []any{w}}
}

// inUTC is v with the time at segs in the form of a timestamp. What isn't a time stays
// as it is.
func inUTC(v any, segs []string) any {
	if len(segs) == 0 {
		if s, ok := v.(string); ok {
			if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s)); err == nil {
				return at.UTC().Format(timestampLayout)
			}
		}
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		if in, ok := x[segs[0]]; ok {
			x = maps.Clone(x)
			x[segs[0]] = inUTC(in, segs[1:])
		}
		return x
	case []any:
		if i, err := strconv.Atoi(segs[0]); err == nil && i >= 0 && i < len(x) {
			x = slices.Clone(x)
			x[i] = inUTC(x[i], segs[1:])
		}
		return x
	}
	return v
}
