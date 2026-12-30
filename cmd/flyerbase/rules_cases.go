package main

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// firestoreCase is one line of a file of cases: a request that Firestore and
// imported rules can both be asked about (docs/rules-firestore.md).
type firestoreCase struct {
	id   string
	line int // in its file
	dataapi.FirestoreCase
	known *string // why it's fine that the two don't agree
}

// firestoreAnswer is what Firestore said to a case.
type firestoreAnswer struct {
	allowed bool
	at      time.Time
	failed  bool // there is an error in place of the rest
}

// readFirestoreCases reads a file of cases. No error has what a line says, since
// that can be a claim or somebody's data.
func readFirestoreCases(file string) ([]firestoreCase, error) {
	var out []firestoreCase
	err := eachObject(file, func(id string, n int, line map[string]any) error {
		c, err := asFirestoreCase(id, line)
		c.line = n
		out = append(out, c)
		return err
	})
	if err == nil && len(out) == 0 {
		err = fmt.Errorf("%s has no case", file)
	}
	return out, err
}

func readFirestoreAnswers(file string) (map[string]firestoreAnswer, error) {
	out := map[string]firestoreAnswer{}
	err := eachObject(file, func(id string, _ int, line map[string]any) error {
		a, err := asFirestoreAnswer(line)
		out[id] = a
		return err
	})
	return out, err
}

// eachObject reads a file with a JSON object on each line, each with an id of
// its own. Empty lines and those that begin with # don't matter.
func eachObject(file string, read func(id string, n int, line map[string]any) error) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	first, n := map[string]int{}, 0
	for line := range bytes.Lines(raw) {
		n++
		line = bytes.TrimRight(line, "\r\n")
		if len(bytes.TrimSpace(line)) == 0 || line[0] == '#' {
			continue
		}
		o, err := jsonObject(line)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", file, n, err)
		}
		id, _ := o["id"].(string)
		if id == "" {
			return fmt.Errorf("%s:%d: id has to be a text that isn't empty", file, n)
		}
		if first[id] > 0 {
			return fmt.Errorf("%s:%d: line %d has this id already", file, n, first[id])
		}
		first[id] = n
		if err := read(id, n, o); err != nil {
			return fmt.Errorf("%s:%d: %w", file, n, err)
		}
	}
	return nil
}

func jsonObject(line []byte) (map[string]any, error) {
	// This refuses a name that is there twice too, of which encoding/json
	// would take the last.
	if !jsontext.Value(line).IsValid() {
		return nil, errors.New("this isn't JSON, or has a name twice in one object")
	}
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, errors.New("this can't be read as JSON")
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("this isn't a JSON object")
	}
	return o, nil
}

func asFirestoreCase(id string, line map[string]any) (firestoreCase, error) {
	c := firestoreCase{id: id}
	if !onlyHas(line, "id", "auth", "documents", "get", "writes", "known") {
		return c, errors.New("a case has nothing but id, auth, documents, get, writes and known")
	}
	if v, there := line["known"]; there {
		known, ok := v.(string)
		if !ok {
			return c, errors.New("known has to be a text")
		}
		c.known = &known
	}
	if v, there := line["auth"]; there {
		auth, ok := v.(map[string]any)
		c.UID, _ = auth["uid"].(string)
		if !ok || c.UID == "" || !onlyHas(auth, "uid", "claims") {
			return c, errors.New("auth has to be an object with a uid that isn't empty, and perhaps claims")
		}
		if v, there := auth["claims"]; there {
			if c.Claims, ok = v.(map[string]any); !ok {
				return c, errors.New("claims has to be an object")
			}
			if err := exactNumbers(c.Claims); err != nil {
				return c, fmt.Errorf("claims: %w", err)
			}
		}
	}
	if v, there := line["documents"]; there {
		docs, ok := v.(map[string]any)
		if !ok {
			return c, errors.New("documents has to be an object with documents by their paths")
		}
		c.Documents = make(map[string]map[string]any, len(docs))
		for path, v := range docs {
			doc, ok := v.(map[string]any)
			if !ok {
				return c, fmt.Errorf("documents: %.100q has to be an object", path)
			}
			if err := exactNumbers(doc); err != nil {
				return c, fmt.Errorf("documents: %.100q: %w", path, err)
			}
			c.Documents[path] = doc
		}
	}
	get, isGet := line["get"]
	writes, isWrites := line["writes"]
	if isGet == isWrites {
		return c, errors.New("a case has either get or writes")
	}
	if isGet {
		path, ok := get.(string)
		if !ok {
			return c, errors.New("get has to be a document's path")
		}
		c.Get = path
		return c, nil
	}
	list, _ := writes.([]any)
	if len(list) == 0 {
		return c, errors.New("writes has to be a list with at least one write")
	}
	written := map[string]bool{}
	for i, v := range list {
		w, err := asFirestoreWrite(v)
		if err != nil {
			return c, fmt.Errorf("write %d: %w", i+1, err)
		}
		if written[w.Path] {
			return c, fmt.Errorf("write %d: an earlier one writes this document too", i+1)
		}
		written[w.Path] = true
		c.Writes = append(c.Writes, w)
	}
	return c, nil
}

func asFirestoreWrite(v any) (dataapi.FirestoreWrite, error) {
	var w dataapi.FirestoreWrite
	o, ok := v.(map[string]any)
	if !ok {
		return w, errors.New("this isn't an object")
	}
	for _, op := range []string{"create", "set", "update", "delete"} {
		if _, there := o[op]; there && w.Op == "" {
			w.Op = op
		}
	}
	// Without the first condition a write under an empty name would be one.
	if w.Path, ok = o[w.Op].(string); w.Op == "" || !ok || !onlyHas(o, w.Op, "data", "serverTimestamps") {
		return w, errors.New("a write has one of create, set, update and delete with a document's path, data, and perhaps serverTimestamps")
	}
	data, there := o["data"]
	times, isTimes := o["serverTimestamps"]
	if w.Op == "delete" {
		if isTimes {
			return w, errors.New("a delete has no serverTimestamps")
		}
		if there {
			return w, errors.New("a delete has no data")
		}
		return w, nil
	}
	if w.Data, ok = data.(map[string]any); !ok {
		return w, fmt.Errorf("the data of a write with %s has to be an object", w.Op)
	}
	if isTimes {
		list, ok := times.([]any)
		if !ok {
			return w, errors.New("serverTimestamps has to be a list of names of fields")
		}
		for _, v := range list {
			name, _ := v.(string)
			if name == "" {
				return w, errors.New("serverTimestamps has to be a list of names of fields")
			}
			if _, both := w.Data[name]; both || slices.Contains(w.ServerTimestamps, name) {
				return w, fmt.Errorf("the field %.100q is there twice, in data or serverTimestamps", name)
			}
			w.ServerTimestamps = append(w.ServerTimestamps, name)
		}
	}
	if w.Op == "update" && len(w.Data)+len(w.ServerTimestamps) == 0 {
		return w, errors.New("an update names at least one field")
	}
	return w, exactNumbers(w.Data)
}

func asFirestoreAnswer(line map[string]any) (firestoreAnswer, error) {
	if v, there := line["error"]; there {
		if _, ok := v.(string); !ok {
			return firestoreAnswer{}, errors.New("error has to be a text")
		}
		return firestoreAnswer{failed: true}, nil
	}
	allowed, ok := line["allowed"].(bool)
	if !ok {
		return firestoreAnswer{}, errors.New("allowed has to be true or false, unless there is an error")
	}
	text, _ := line["at"].(string)
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return firestoreAnswer{}, errors.New("at has to be a time such as 2026-12-28T15:00:00Z")
	}
	return firestoreAnswer{allowed: allowed, at: at}, nil
}

func onlyHas(o map[string]any, names ...string) bool {
	for name := range o {
		if !slices.Contains(names, name) {
			return false
		}
	}
	return true
}

// exactNumbers makes the numbers in v what they are in Firestore: an integer
// if they are written as one, and else a double.
func exactNumbers(v any) error {
	switch v := v.(type) {
	case map[string]any:
		for name, x := range v {
			n, err := exactNumber(x)
			if err != nil {
				return err
			}
			v[name] = n
		}
	case []any:
		for i, x := range v {
			n, err := exactNumber(x)
			if err != nil {
				return err
			}
			v[i] = n
		}
	}
	return nil
}

func exactNumber(v any) (any, error) {
	n, ok := v.(json.Number)
	if !ok {
		return v, exactNumbers(v)
	}
	if !strings.ContainsAny(n.String(), ".eE") {
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
	}
	f, err := n.Float64()
	if err != nil {
		return nil, errors.New("a number is too large")
	}
	return f, nil
}
