// Package nulchar finds and replaces the NUL character in JSON values.
//
// Postgres can't store it, in text or in jsonb, so a document that holds one
// can be logged but never projected. The Data API refuses it, and the
// materializer replaces it in events logged before the Data API did.
package nulchar

import "strings"

// In reports whether v, a value as encoding/json decodes it, holds a NUL
// in a string or a key.
func In(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.ContainsRune(x, 0)
	case []any:
		for _, e := range x {
			if In(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range x {
			if In(k) || In(e) {
				return true
			}
		}
	}
	return false
}

// Clean returns s with every NUL replaced by U+FFFD, the replacement
// character.
func Clean(s string) string { return strings.ReplaceAll(s, "\x00", "\uFFFD") }

// CleanValue returns v with every NUL in it replaced, as by Clean. It
// shares no map or slice with v.
func CleanValue(v any) any {
	switch x := v.(type) {
	case string:
		return Clean(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = CleanValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[Clean(k)] = CleanValue(e)
		}
		return out
	}
	return v
}
