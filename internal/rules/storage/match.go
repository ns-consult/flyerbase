package storage

import (
	"strings"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// Fits reports whether a match path covers a file path. A {name} is one
// segment, a word is that word, and {name=**} is any number of segments,
// including none, at the end or before other parts.
func Fits(path []firestore.Seg, file []string) bool {
	return fitAt(path, file)
}

func fitAt(path []firestore.Seg, file []string) bool {
	if len(path) == 0 {
		return len(file) == 0
	}
	s := path[0]
	if s.Recursive {
		for n := len(file); n >= 0; n-- {
			if fitAt(path[1:], file[n:]) {
				return true
			}
		}
		return false
	}
	if len(file) == 0 {
		return false
	}
	if s.Var == "" && s.Lit != file[0] {
		return false
	}
	return fitAt(path[1:], file[1:])
}

// FilePath is the Firebase Storage path of one file: b/{bucket}/o/{name}.
func FilePath(bucket, name string) []string {
	segs := []string{"b", bucket, "o"}
	if name != "" {
		segs = append(segs, strings.Split(name, "/")...)
	}
	return segs
}

// underBucketObjects reports a match whose whole path is under /b/{bucket}/o
// or /b/name/o. A statement outside that prefix lets nobody in.
func underBucketObjects(path []firestore.Seg) bool {
	if len(path) < 3 {
		return false
	}
	if path[0].Var != "" || path[0].Recursive || path[0].Lit != "b" {
		return false
	}
	if path[1].Recursive || (path[1].Var == "" && path[1].Lit == "") {
		return false
	}
	if path[2].Var != "" || path[2].Recursive || path[2].Lit != "o" {
		return false
	}
	return true
}
