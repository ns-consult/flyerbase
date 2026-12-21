// Package schemas holds the JSON Schemas of Flyerbase's event contracts:
// the envelope (event-v1.schema.json) and the data of each event type
// (events/, listed in events/index.json). The files are the contract and
// are reviewed like code; this package embeds them so Go code can set
// dataschema and tests can validate every event they emit (issue #151).
package schemas

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

//go:embed event-v1.schema.json events/*.json answers/*.json
var files embed.FS

// Base is the URI prefix of the schemas' $id values.
const Base = "https://flyerbase.dev/schemas/"

// ErrInvalid wraps every validation failure.
var ErrInvalid = errors.New("event does not match its schema")

// Set is a loaded set of schemas: the envelope and the data schema of
// each event type in events/index.json.
type Set struct {
	envelope *jsonschema.Resolved
	answers  map[string]*jsonschema.Resolved // answer type -> data schema
	data     map[string]*jsonschema.Resolved // event type -> data schema
	uris     map[string]string               // event type -> $id
	raw      map[string]any                  // event type -> decoded data schema
}

var load = sync.OnceValues(func() (*Set, error) { return Load(files) })

// Load reads a schema set laid out like this directory: event-v1.schema.json
// and events/index.json with the files it names. flyerbase schema diff uses
// it to check events against a set other than the embedded one.
func Load(fsys fs.FS) (*Set, error) {
	s := &Set{data: map[string]*jsonschema.Resolved{}, uris: map[string]string{}, answers: map[string]*jsonschema.Resolved{}, raw: map[string]any{}}
	env, _, err := compile(fsys, "event-v1.schema.json")
	if err != nil {
		return nil, err
	}
	s.envelope = env
	idx, err := readIndex(fsys)
	if err != nil {
		return nil, err
	}
	for typ, file := range idx {
		r, id, err := compile(fsys, file)
		if err != nil {
			return nil, err
		}
		s.data[typ], s.uris[typ] = r, id
		if s.raw[typ], err = readJSON(fsys, file); err != nil {
			return nil, err
		}
	}
	answers, err := fs.Glob(fsys, "answers/*.schema.json")
	if err != nil {
		return nil, err
	}
	for _, file := range answers {
		r, _, err := compile(fsys, file)
		if err != nil {
			return nil, err
		}
		s.answers[answerType(file)] = r
	}
	return s, nil
}

// answerType is the CloudEvents type an answers/ file describes:
// answers/function.v1.dryrun.schema.json is dev.flyerbase.function.v1.dryrun.
func answerType(file string) string {
	return "dev.flyerbase." + strings.TrimSuffix(path.Base(file), ".schema.json")
}

// readIndex returns events/index.json's map of event type to file.
func readIndex(fsys fs.FS) (map[string]string, error) {
	var idx struct {
		Types map[string]string `json:"types"`
	}
	b, err := fs.ReadFile(fsys, "events/index.json")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &idx); err != nil {
		return nil, fmt.Errorf("events/index.json: %w", err)
	}
	return idx.Types, nil
}

func compile(fsys fs.FS, name string) (*jsonschema.Resolved, string, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, "", err
	}
	var sc jsonschema.Schema
	if err := json.Unmarshal(b, &sc); err != nil {
		return nil, "", fmt.Errorf("%s: %w", name, err)
	}
	r, err := sc.Resolve(nil)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", name, err)
	}
	return r, sc.ID, nil
}

func mustLoad() *Set {
	s, err := load()
	if err != nil {
		panic("schemas: embedded schemas do not load: " + err.Error())
	}
	return s
}

// DataSchema is the URI of the schema of typ's data, or "" when typ has
// none yet. event.New sets it as the dataschema attribute.
func DataSchema(typ string) string { return mustLoad().DataSchema(typ) }

// DataSchema is the URI of the schema of typ's data in the set, or "".
func (s *Set) DataSchema(typ string) string { return s.uris[typ] }

// Types lists the event types that have a data schema, sorted.
func Types() []string { return mustLoad().Types() }

// Types lists the event types in the set that have a data schema, sorted.
func (s *Set) Types() []string {
	out := make([]string, 0, len(s.uris))
	for t := range s.uris {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ValidateAnswer checks the data of an answer a function sends back to
// the dispatcher, such as dev.flyerbase.function.v1.dryrun. Answers are
// not log events and have no envelope schema.
func ValidateAnswer(typ string, data []byte) error { return mustLoad().ValidateAnswer(typ, data) }

// ValidateAnswer checks an answer's data against the set.
func (s *Set) ValidateAnswer(typ string, data []byte) error {
	r, ok := s.answers[typ]
	if !ok {
		return fmt.Errorf("%w: no answer schema for %s", ErrInvalid, typ)
	}
	var inst any
	if err := json.Unmarshal(data, &inst); err != nil {
		return fmt.Errorf("%w: %s data is not JSON: %w", ErrInvalid, typ, err)
	}
	if err := r.Validate(inst); err != nil {
		return fmt.Errorf("%w: %s data: %w", ErrInvalid, typ, err)
	}
	return nil
}

// Validate checks a structured-mode JSON event against the envelope schema
// and, when its type has one, its data against the data schema. It also
// checks that dataschema, when set, names the type's schema.
func Validate(raw []byte) error { return mustLoad().Validate(raw) }

// Validate checks a structured-mode JSON event against the set, as the
// package's Validate does against the embedded schemas.
func (s *Set) Validate(raw []byte) error {
	var inst map[string]any
	if err := json.Unmarshal(raw, &inst); err != nil {
		return fmt.Errorf("%w: not a JSON object: %w", ErrInvalid, err)
	}
	if err := s.envelope.Validate(inst); err != nil {
		return fmt.Errorf("%w: envelope: %w", ErrInvalid, err)
	}
	typ, _ := inst["type"].(string)
	ds, _ := inst["dataschema"].(string)
	r, ok := s.data[typ]
	if !ok {
		if ds != "" {
			return fmt.Errorf("%w: %s has no schema but dataschema is %s", ErrInvalid, typ, ds)
		}
		return nil
	}
	if ds != "" && ds != s.uris[typ] {
		return fmt.Errorf("%w: dataschema %s, want %s", ErrInvalid, ds, s.uris[typ])
	}
	// An event without data is checked as null, so a schema says whether
	// data may be left out.
	if err := r.Validate(inst["data"]); err != nil {
		return fmt.Errorf("%w: %s data: %w", ErrInvalid, typ, err)
	}
	return nil
}
