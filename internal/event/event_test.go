package event

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestGoldenFilesRoundTripAndValidate(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.json")
	if len(files) == 0 {
		t.Fatal("no golden files")
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var e Event
			if err := json.Unmarshal(raw, &e); err != nil {
				t.Fatal(err)
			}
			if err := e.Validate(); err != nil {
				t.Fatalf("golden event invalid: %v", err)
			}
			// Round trip: every attribute in the file survives.
			out, _ := json.Marshal(&e)
			var a, b map[string]any
			_ = json.Unmarshal(raw, &a)
			_ = json.Unmarshal(out, &b)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("round trip changed the event\n in: %v\nout: %v", a, b)
			}
		})
	}
}

func valid() *Event {
	e, _ := New(DocumentCreated, "documents/posts/p1",
		Origin{Source: "//flyerbase/projects/acme/envs/dev/databases/default", AuthType: AuthUser, AuthID: "alice"},
		DocumentData{New: map[string]any{"title": "hi"}})
	return e
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(e *Event){
		"wrong specversion":          func(e *Event) { e.SpecVersion = "0.3" },
		"missing id":                 func(e *Event) { e.ID = "" },
		"foreign type":               func(e *Event) { e.Type = "com.example.thing" },
		"missing time":               func(e *Event) { e.Time = time.Time{} },
		"missing authtype":           func(e *Event) { e.AuthType = "" },
		"unknown authtype":           func(e *Event) { e.AuthType = "root" },
		"user without authid":        func(e *Event) { e.AuthID = "" },
		"agent without revision":     func(e *Event) { e.AuthType = AuthAgent },
		"onbehalfof on a user event": func(e *Event) { e.OnBehalfOf = "bob" },
		"missing correlationid":      func(e *Event) { e.CorrelationID = "" },
		"hops without causation":     func(e *Event) { e.Hops = 2; e.CausationID = "" },
		"negative hops":              func(e *Event) { e.Hops = -1 },
		"unknown sensitivity":        func(e *Event) { e.Sensitivity = "secret" },
		"bad traceparent":            func(e *Event) { e.TraceParent = "00-xyz-01" },
		"all-zero trace id":          func(e *Event) { e.TraceParent = "00-00000000000000000000000000000000-00f067aa0ba902b7-01" },
		"data that is not JSON":      func(e *Event) { e.Data = []byte("{nope") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := valid()
			mutate(e)
			if err := e.Validate(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("baseline should be valid: %v", err)
	}
}

func TestCausedByCarriesCausality(t *testing.T) {
	root := valid()
	root.TraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	root.Sensitivity = Confidential
	root.Taint = "untrusted-image"

	child, err := CausedBy(root, DocumentUpdated, "documents/events/e1",
		Origin{Source: root.Source, AuthType: AuthAgent, AuthID: "checker", OnBehalfOf: "alice",
			AgentRevision: "checker-r1", Sensitivity: Internal}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if child.CorrelationID != root.CorrelationID || child.CausationID != root.ID || child.Hops != 1 {
		t.Fatalf("causality not carried: %+v", child)
	}
	if child.TraceParent != root.TraceParent {
		t.Fatal("trace not continued")
	}
	if child.Sensitivity != Confidential {
		t.Fatalf("sensitivity must not drop below the parent's, got %s", child.Sensitivity)
	}
	if child.Taint != "untrusted-image" {
		t.Fatalf("taint must propagate, got %q", child.Taint)
	}
	if err := child.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestHopLimitStopsRunawayChains(t *testing.T) {
	e := valid()
	o := Origin{Source: e.Source, AuthType: AuthWorkload, AuthID: "fn"}
	var err error
	for i := 0; i < MaxHops+5 && err == nil; i++ {
		e, err = CausedBy(e, DocumentUpdated, "documents/x/y", o, nil)
	}
	if !errors.Is(err, ErrTooDeep) {
		t.Fatalf("want ErrTooDeep, got %v", err)
	}
}

func TestNewIDIsSortableULID(t *testing.T) {
	a := newIDAt(time.UnixMilli(1_700_000_000_000))
	b := newIDAt(time.UnixMilli(1_700_000_000_001))
	if len(a) != 26 || a >= b {
		t.Fatalf("ids not 26 chars or not time ordered: %s %s", a, b)
	}
	if strings.ContainsAny(a+b, "ILOU") {
		t.Fatal("not Crockford base32")
	}
	// Known value: timestamp 0 and zero entropy.
	if got := encode([16]byte{}); got != strings.Repeat("0", 26) {
		t.Fatal(got)
	}
}

func TestNewSetsDataSchema(t *testing.T) {
	o := Origin{Source: "//s", AuthType: AuthSystem}
	e, err := New(ObjectFinalized, "objects/b/n", o, ObjectData{Bucket: "b", Name: "n", ContentType: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if e.DataSchema != "https://flyerbase.dev/schemas/events/object.v1.finalized.schema.json" {
		t.Errorf("dataschema %q", e.DataSchema)
	}
	c, err := CausedBy(e, TypePrefix+"test.v1.unschemaed", "users/x", o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.DataSchema != "" {
		t.Errorf("a type without a schema got dataschema %q", c.DataSchema)
	}
}
