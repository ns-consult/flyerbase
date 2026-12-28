package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ns-consult/flyerbase/internal/query"
)

// dataChange is a change to one document.
type dataChange struct {
	command, path string
	fields        []byte   // the JSON object that set and update write
	file          string   // where they come from if they weren't given: - is the standard input
	document      *string  // where a whole document comes from that set writes, in the same way
	typed         []string // what -type says of single fields
	ifVersion     string   // the version that the document has to be at, if any
}

// valueTypes are what plain JSON can't say of the values in a document: their types, by the
// paths of their fields as the API spells them.
type valueTypes map[string]string

// flag takes a type as -type has it.
func (t valueTypes) flag(s string) error {
	i := strings.LastIndex(s, "=") // a field's name can have one in it, and a type hasn't
	if i <= 0 || i == len(s)-1 {
		return errors.New("want a field and its type, as in 'startsAt=timestamp'")
	}
	return t.add(s[:i], s[i+1:])
}

// add names the type of a field, which can be spelled in another way than the API does.
func (t valueTypes) add(field, is string) error {
	at, err := query.TypePath(field)
	if err != nil {
		return err
	}
	field = query.FormatTypePath(at)
	if was, ok := t[field]; ok && was != is {
		return fmt.Errorf("%s can't be both a %s and a %s", field, was, is)
	}
	t[field] = is
	return nil
}

var dataMethods = map[string]string{"set": http.MethodPut, "update": http.MethodPatch, "delete": http.MethodDelete}

// read returns what the change writes, and the types of those fields that plain JSON has none
// for: nothing for a delete.
func (ch dataChange) read() (fields []byte, types valueTypes, err error) {
	typed := valueTypes{}
	for _, s := range ch.typed {
		if err := typed.flag(s); err != nil {
			return nil, nil, fmt.Errorf("-type '%s': %w", s, err)
		}
	}
	b, what, from, no := ch.fields, "what stands after the path", ch.file, "no fields"
	want := "isn't a JSON object like '{\"title\": \"Hello\"}'"
	if ch.document != nil {
		from, no, want = *ch.document, "no document", "isn't a document as flyerbase data get -json prints one"
	}
	switch {
	case ch.command == "delete":
		return nil, nil, nil
	case ch.document != nil && from == "":
		return nil, nil, errors.New("-document needs the name of a file, or - for the standard input")
	case b != nil:
	case from == "-":
		if b, err = io.ReadAll(os.Stdin); err != nil {
			return nil, nil, fmt.Errorf("the standard input: %w", err)
		}
		what = "what came on the standard input"
	default:
		if b, err = os.ReadFile(from); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", no, err)
		}
		what = "what is in " + from
	}
	doc := dataDocument{fields: b, types: typed}
	if ch.document == nil {
		_, err = dataObject(b)
	} else if doc, err = readDataDocument(b); err == nil {
		maps.Copy(doc.types, typed) // whoever names a type means it
	}
	switch {
	case errors.Is(err, errNoObject):
		return nil, nil, fmt.Errorf("%s %s", what, want)
	case errors.Is(err, errNoDocument):
		return nil, nil, fmt.Errorf("%s %s: %w. Fields alone go with -file", what, want, err)
	case err != nil:
		return nil, nil, fmt.Errorf("%s %s: %w", what, want, err)
	}
	return doc.fields, doc.types, nil
}

var (
	errNoObject   = errors.New("it isn't a JSON object")
	errNoDocument = errors.New("it has no path, or no object with data")
)

// dataObject reads a JSON object. Its numbers aren't those that are written there: one of 17
// digits comes out as another.
func dataObject(b []byte) (map[string]any, error) {
	if !utf8.Valid(b) {
		return nil, errors.New("it isn't UTF-8")
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, errNoObject
	}
	return o, nil
}

// dataDocument is what there is to write of a document that get -json or list -json printed.
type dataDocument struct {
	path   string
	fields json.RawMessage // as they are written there
	types  valueTypes
}

func readDataDocument(b []byte) (dataDocument, error) {
	doc, err := dataObject(b)
	if err != nil {
		return dataDocument{}, err
	}
	types, err := dataDoc(doc).types()
	if err != nil {
		return dataDocument{}, err
	}
	var as map[string]json.RawMessage
	if err := json.Unmarshal(b, &as); err != nil {
		return dataDocument{}, err
	}
	return dataDocument{path: doc["path"].(string), fields: as["data"], types: types}, nil
}

// types are those of a document's values, if it is one that get -json printed.
func (d dataDoc) types() (valueTypes, error) {
	if !d.valid() {
		return nil, errNoDocument
	}
	types := valueTypes{}
	t, has := d["types"]
	if !has {
		return types, nil
	}
	of, ok := t.(map[string]any)
	if !ok {
		return nil, errors.New("its types aren't an object")
	}
	for field, t := range of {
		is, ok := t.(string)
		if !ok {
			return nil, fmt.Errorf("the type of %s isn't a text", field)
		}
		if err := types.add(field, is); err != nil {
			return nil, fmt.Errorf("its types: %w", err)
		}
	}
	return types, nil
}

// dataOneLine is an error in one line that a terminal only shows. The names of a document's
// fields can have anything in them, and the API's words can have those names.
func dataOneLine(err error) error {
	if err == nil {
		return nil
	}
	said := err.Error()
	one := strings.NewReplacer("\u2028", `\u2028`, "\u2029", `\u2029`).Replace(onOneLine(said))
	if one == said {
		return err
	}
	return errors.New(one)
}

// dataWrite is a write in the body of POST /v1/batch.
type dataWrite struct {
	Op        string          `json:"op"`
	Path      string          `json:"path"`
	Data      json.RawMessage `json:"data"`
	Types     valueTypes      `json:"types"`
	IfVersion json.RawMessage `json:"ifVersion,omitempty"`
}

// ask is the request for a change to the document at a path that writes these fields.
func (ch dataChange) ask(path string, at []string, fields []byte, types valueTypes) (dataAsk, error) {
	if len(types) == 0 {
		return dataAsk{method: dataMethods[ch.command], path: at, ifVersion: ch.ifVersion, body: fields}, nil
	}
	if !utf8.ValidString(path) {
		return dataAsk{}, fmt.Errorf("%q isn't the path of a document: it isn't UTF-8", path) // as JSON it would be another one
	}
	// Only a batch says what types its values have. This one has a single write.
	w := dataWrite{Op: ch.command, Path: path, Data: fields, Types: types, IfVersion: json.RawMessage(ch.ifVersion)}
	body, err := json.Marshal(map[string][]dataWrite{"writes": {w}})
	return dataAsk{method: http.MethodPost, path: []string{"v1", "batch"}, body: body}, err
}

// dataAnswer reads what the API says became of a change: of one in a batch, too, what it says of
// one alone.
func dataAnswer(b []byte, batch bool) (map[string]any, bool) {
	var d map[string]any
	if batch {
		var all struct {
			Writes []map[string]any `json:"writes"`
		}
		if dataDecode(b, &all) != nil || len(all.Writes) != 1 {
			return nil, false
		}
		d = all.Writes[0]
	} else if dataDecode(b, &d) != nil {
		return nil, false
	}
	return d, dataChanged(d)
}

// change sends a change, once, and says what became of it.
func (c dataClient) change(ctx context.Context, w io.Writer, ch dataChange, whole bool) (err error) {
	if ch.document != nil || len(ch.typed) > 0 {
		defer func() { err = dataOneLine(err) }()
	}
	path, at, err := dataPath(ch.path)
	if err != nil {
		return err
	}
	fields, types, err := ch.read()
	if err != nil {
		return err
	}
	ask, err := ch.ask(path, at, fields, types)
	if err != nil {
		return err
	}
	b, err := c.ask(ctx, ask)
	if refused := (*dataRefused)(nil); errors.As(err, &refused) {
		switch {
		case refused.status == http.StatusNotFound:
			return fmt.Errorf("%s does not exist: %w", path, err)
		case refused.status == http.StatusForbidden:
			return fmt.Errorf("you may not change %s: %w", path, err)
		case refused.status == http.StatusConflict && ch.ifVersion != "":
			return fmt.Errorf("%s, so nothing has changed: %w", c.now(ctx, path, at, refused), err)
		}
		return err
	}
	var d map[string]any
	if err == nil {
		var ok bool
		if d, ok = dataAnswer(b, len(types) > 0); !ok {
			err = fmt.Errorf("the answer from %s isn't one to a change. Is that the Data API's address?", c.base.Redacted())
		}
	}
	if op := (*net.OpError)(nil); errors.As(err, &op) && op.Op == "dial" || errors.As(err, &dataNotAsked{}) {
		return err // nothing was sent
	}
	if err != nil {
		return fmt.Errorf("%w. The document may have changed all the same: see flyerbase data get %s", err, path)
	}
	switch {
	case whole:
		return dataPrint(w, d, "")
	case ch.command == "delete":
		_, err = fmt.Fprintf(w, "%s is deleted\n", onOneLine(path))
	default:
		_, err = fmt.Fprintf(w, "%s is at version %s\n", onOneLine(path), d["version"])
	}
	return err
}

// dataChanged says whether this is what the API answers to a change.
func dataChanged(d map[string]any) bool {
	path, _ := d["path"].(string)
	return path != "" && dataVersion(d["version"]) != ""
}

// dataVersion is a version in an answer of the API as it is written there, or
// "" if this isn't one.
func dataVersion(v any) string {
	n, _ := v.(json.Number)
	if _, err := strconv.ParseUint(n.String(), 10, 64); err != nil {
		return ""
	}
	return n.String()
}

// now says where a document is that wasn't at the version asked for. A refusal
// has a version for one that was deleted too, that of its delete, so it takes a
// read to tell. That waits for every write until now: others can lag behind.
func (c dataClient) now(ctx context.Context, path string, at []string, refused *dataRefused) string {
	b, err := c.ask(ctx, dataAsk{method: http.MethodGet, path: at, strong: true})
	if read := (*dataRefused)(nil); errors.As(err, &read) && read.status == http.StatusNotFound {
		return path + " is gone"
	}
	var d dataDoc
	if err == nil && dataDecode(b, &d) == nil && d.valid() && dataChanged(d) {
		return fmt.Sprintf("%s is at version %s now", path, d["version"])
	}
	if refused.version != "" {
		return fmt.Sprintf("%s has moved on to version %s", path, refused.version)
	}
	return path + " has moved on"
}
