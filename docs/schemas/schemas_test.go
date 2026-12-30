package schemas_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/docs/schemas"
)

// The golden events are kept forever: an event written today must still
// validate after any later schema change inside its version.
func goldens(t *testing.T) map[string][]byte {
	t.Helper()
	files, _ := filepath.Glob("../../internal/event/testdata/*.json")
	out := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(f)] = b
	}
	if len(out) == 0 {
		t.Fatal("no golden events")
	}
	return out
}

func TestGoldenEventsValidate(t *testing.T) {
	for name, b := range goldens(t) {
		if err := schemas.Validate(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestEveryTypeHasAGoldenEvent(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range goldens(t) {
		var e struct{ Type string }
		_ = json.Unmarshal(b, &e)
		seen[e.Type] = true
	}
	if len(schemas.Types()) < 5 {
		t.Fatalf("types: %v", schemas.Types())
	}
	for _, typ := range schemas.Types() {
		if !seen[typ] {
			t.Errorf("%s has a schema but no golden event in internal/event/testdata", typ)
		}
		if want := schemas.Base + "events/" + strings.TrimPrefix(typ, "dev.flyerbase.") + ".schema.json"; schemas.DataSchema(typ) != want {
			t.Errorf("%s: $id %s, want %s", typ, schemas.DataSchema(typ), want)
		}
	}
}

func TestValidateRefuses(t *testing.T) {
	ok := `"specversion":"1.0","id":"x","source":"//s","time":"2026-12-17T11:40:02Z","authtype":"system","correlationid":"x","hops":0`
	for name, c := range map[string]string{
		"unknown envelope field": `{` + ok + `,"type":"dev.flyerbase.document.v1.created","bogus":1,"data":{"new":{}}}`,
		"missing data":           `{` + ok + `,"type":"dev.flyerbase.document.v1.created"}`,
		"created without new":    `{` + ok + `,"type":"dev.flyerbase.document.v1.created","data":{"old":{}}}`,
		"unknown data field":     `{` + ok + `,"type":"dev.flyerbase.document.v1.created","data":{"new":{},"extra":1}}`,
		"size as string":         `{` + ok + `,"type":"dev.flyerbase.object.v1.finalized","data":{"bucket":"b","name":"n","size":"1","contentType":"x"}}`,
		"wrong dataschema":       `{` + ok + `,"type":"dev.flyerbase.object.v1.deleted","dataschema":"https://flyerbase.dev/schemas/events/object.v1.finalized.schema.json","data":{"bucket":"b","name":"n","size":1,"contentType":"x"}}`,
		"send with two targets":  `{` + ok + `,"type":"dev.flyerbase.messaging.v1.sendRequested","data":{"topic":"t","uid":"u"}}`,
		"send with no target":    `{` + ok + `,"type":"dev.flyerbase.messaging.v1.sendRequested","data":{"priority":"high"}}`,
		"failed without error":   `{` + ok + `,"type":"dev.flyerbase.messaging.v1.failed","data":{"messageId":"m","tokenId":"t","attempts":1}}`,
		"granted as denied":      `{` + ok + `,"type":"dev.flyerbase.approval.v1.granted","data":{"new":{"decision":"denied"}}}`,
		"dataschema without one": `{` + ok + `,"type":"dev.flyerbase.test.v1.unschemaed","dataschema":"https://example.com/s.json","data":{}}`,
	} {
		if err := schemas.Validate([]byte(c)); !errors.Is(err, schemas.ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// A type without a schema yet passes on its envelope alone.
	if err := schemas.Validate([]byte(`{` + ok + `,"type":"dev.flyerbase.test.v1.unschemaed","data":{"any":1}}`)); err != nil {
		t.Error(err)
	}
}

func TestValidateAnswer(t *testing.T) {
	const typ = "dev.flyerbase.function.v1.dryrun"
	ok := `{"writes": [{"method": "PATCH", "path": "summaries/e1", "updateMask": "seen,title", "body": {"seen": true, "title": "Jazz night"}}]}`
	if err := schemas.ValidateAnswer(typ, []byte(ok)); err != nil {
		t.Fatal(err)
	}
	if err := schemas.ValidateAnswer(typ, []byte(`{"writes": []}`)); err != nil {
		t.Fatal(err)
	}
	if err := schemas.ValidateAnswer(typ, []byte(`{"writes": [], "calls": [{"method": "POST", "address": "https://ledger.example/entries", "body": {"cents": 1250}}]}`)); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]string{
		"no writes":       `{}`,
		"no address":      `{"writes": [], "calls": [{"method": "POST"}]}`,
		"GET is no write": `{"writes": [{"method": "GET", "path": "a/b"}]}`,
		"not JSON":        `{"writes":`,
	} {
		if err := schemas.ValidateAnswer(typ, []byte(c)); !errors.Is(err, schemas.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := schemas.ValidateAnswer("dev.flyerbase.nothing.v1.here", []byte(`{}`)); !errors.Is(err, schemas.ErrInvalid) {
		t.Errorf("unknown answer type: %v", err)
	}
}

func TestCheckReads(t *testing.T) {
	for _, c := range []struct {
		typ    string
		fields []string
	}{
		{"document.v1.updated", []string{"new.status", "old.status", "updateMask"}}, // document fields are free-form
		{"dev.flyerbase.approval.v1.granted", []string{"new.decision", "new.event"}},
		{"object.v1.finalized", []string{"bucket", "name", "size"}},
		{"messaging.v1.sendRequested", []string{"topic", "notification.title", "data.flyerId"}},
		{"agent.v1.step", []string{"content.*.text", "usage.inputTokens"}},
		{"messaging.v1.tokenRegistered", []string{"id", "tokenId"}}, // one oneOf branch each
		{"task.v1.dispatched", nil},
	} {
		if err := schemas.CheckReads(c.typ, c.fields); err != nil {
			t.Errorf("%s %v: %v", c.typ, c.fields, err)
		}
	}
	for _, c := range []struct {
		typ    string
		fields []string
		want   string
	}{
		{"document.v1.create", nil, "has no schema"},
		{"object.v1.finalized", []string{"bucket", "owner"}, "no field owner"},
		{"messaging.v1.sendRequested", []string{"notification.subtitle"}, "no field notification.subtitle"},
		{"agent.v1.step", []string{"usage.cachedTokens"}, "no field usage.cachedTokens"},
		{"config.v1.updated", []string{""}, "no field"},
	} {
		err := schemas.CheckReads(c.typ, c.fields)
		if !errors.Is(err, schemas.ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: %v, want %q", c.typ, c.fields, err, c.want)
		}
	}
}
