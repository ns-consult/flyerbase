package dataapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/query"
)

// maxDocumentSize is the most that a document may take, counted as Firestore
// counts it: https://firebase.google.com/docs/firestore/storage-size.
const maxDocumentSize = 1 << 20

// maxBody is the largest body that a write may have. JSON can spell a document
// several times larger than it counts.
const maxBody = 10 << 20

// maxCommitBody is the largest body that a batch or transaction may have. The
// Firestore endpoint sends a commit of up to 18 MiB on, and its writes can be
// several times larger as this API's JSON.
const maxCommitBody = 64 << 20

// checkDocumentSize fails if a document is too large to store.
func checkDocumentSize(docPath string, doc map[string]any, types map[string]string) error {
	if n := documentSize(docPath, doc, types); n > maxDocumentSize {
		return fmt.Errorf("%w: document %s cannot be written because its size (%d bytes) exceeds the maximum allowed size of %d bytes", ErrBadInput, docPath, n, maxDocumentSize)
	}
	return nil
}

func documentSize(docPath string, doc map[string]any, types map[string]string) int {
	n := nameSize(docPath) + 32 + valueSize(doc)
	for k, t := range types {
		segs, err := query.TypePath(k)
		if err != nil {
			continue
		}
		v := at(doc, segs)
		// What the value counts as instead of its spelling.
		_, point := v.(map[string]any)
		switch s, text := v.(string); {
		case t == "geopoint" && point:
			n += 16 - valueSize(v)
		case !text:
		case t == "timestamp", t == "double":
			n += 8 - valueSize(v)
		case t == "bytes":
			n += base64.StdEncoding.DecodedLen(len(s)) - strings.Count(s, "=") - valueSize(v)
		case t == "reference":
			n += nameSize(s) - valueSize(v)
		}
	}
	return n
}

// nameSize is the size of a document's name.
func nameSize(docPath string) int {
	return len(docPath) + 1 + 16 // each segment and 1 byte, for the slashes and one more
}

func valueSize(v any) int {
	switch v := v.(type) {
	case nil, bool:
		return 1
	case string:
		return len(v) + 1
	case []any:
		n := 0
		for _, e := range v {
			n += valueSize(e)
		}
		return n
	case map[string]any:
		n := 0
		for k, e := range v {
			n += len(k) + 1 + valueSize(e)
		}
		return n
	}
	return 8 // a number
}

// at is the value at a path of a type entry, nil if there is none.
func at(v any, segs []string) any {
	for _, s := range segs {
		switch x := v.(type) {
		case map[string]any:
			v = x[s]
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}

// decodeBody reads a request's JSON body of at most limit bytes into v.
func decodeBody(w http.ResponseWriter, r *http.Request, limit int64, strict bool, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if strict {
		dec.DisallowUnknownFields()
	}
	err := event.Decode(dec, v)
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		return fmt.Errorf("%w: the request's body is above the limit of %d bytes", ErrBadInput, limit)
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: the request has no body", ErrBadInput)
		}
		return fmt.Errorf("%w: %w", ErrBadInput, err)
	}
	return nil
}
