package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"unicode/utf8"
)

// dataChange is a change to one document.
type dataChange struct {
	command, path string
	fields        []byte // the JSON object that set and update write
	file          string // where they come from if they weren't given: - is the standard input
	ifVersion     string // the version that the document has to be at, if any
}

var dataMethods = map[string]string{"set": http.MethodPut, "update": http.MethodPatch, "delete": http.MethodDelete}

// read returns what the change writes: nothing for a delete.
func (ch dataChange) read() ([]byte, error) {
	b, what := ch.fields, "what stands after the path"
	switch {
	case ch.command == "delete":
		return nil, nil
	case b != nil:
	case ch.file == "-":
		var err error
		if b, err = io.ReadAll(os.Stdin); err != nil {
			return nil, fmt.Errorf("the standard input: %w", err)
		}
		what = "what came on the standard input"
	default:
		var err error
		if b, err = os.ReadFile(ch.file); err != nil {
			return nil, fmt.Errorf("no fields: %w", err)
		}
		what = "what is in " + ch.file
	}
	const want = "isn't a JSON object like '{\"title\": \"Hello\"}'"
	if !utf8.Valid(b) {
		return nil, fmt.Errorf("%s %s: it isn't UTF-8", what, want)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("%s %s: %w", what, want, err)
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, fmt.Errorf("%s %s", what, want)
	}
	return b, nil
}

// change sends a change, once, and says what became of it.
func (c dataClient) change(ctx context.Context, w io.Writer, ch dataChange, whole bool) error {
	path, at, err := dataPath(ch.path)
	if err != nil {
		return err
	}
	fields, err := ch.read()
	if err != nil {
		return err
	}
	b, err := c.ask(ctx, dataAsk{method: dataMethods[ch.command], path: at, ifVersion: ch.ifVersion, body: fields})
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
	if err == nil && (dataDecode(b, &d) != nil || !dataChanged(d)) {
		err = fmt.Errorf("the answer from %s isn't one to a change. Is that the Data API's address?", c.base.Redacted())
	}
	if op := (*net.OpError)(nil); errors.As(err, &op) && op.Op == "dial" {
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
