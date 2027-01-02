package dataapi

import (
	"maps"
	"slices"
)

// nestFields is an update's data with its maps, whichever way it came: a value
// inside a map may sit in that map, {"address": {"city": "Oslo"}}, or under
// its field path, {"address.city": "Oslo"}, which is how the SDKs take an
// update. Without this the second kind would look like a field that is in the
// mask but not in the data, and be removed.
//
// A key is a field path only if the mask has it as it is written, and not if
// the mask also names a field that is called that, as a Firestore client can.
func nestFields(data map[string]any, mask []string) map[string]any {
	out, cloned := data, false
	for _, m := range mask {
		v, ok := data[m]
		segs := fieldSegs(m)
		if !ok || slices.Equal(segs, []string{m}) {
			continue
		}
		if _, nested := lookupPath(data, segs); nested {
			continue
		}
		if slices.ContainsFunc(mask, func(f string) bool { return slices.Equal(fieldSegs(f), []string{m}) }) {
			continue
		}
		if !cloned {
			out, cloned = maps.Clone(data), true
		}
		delete(out, m)
		setPath(out, segs, v)
	}
	return out
}
