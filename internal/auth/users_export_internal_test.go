package auth

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Whoever changes or is deleted while an export goes on.
func TestExportWritesChangesMeanwhile(t *testing.T) {
	var b bytes.Buffer
	e := exporter{out: bufio.NewWriter(&b), written: map[string]bool{}}
	if err := e.line(exportHead{Version: exportVersion}); err != nil {
		t.Fatal(err)
	}
	add := func(typ, uid string, data any) {
		t.Helper()
		ev, err := event.New(typ, "users/"+uid, event.Origin{Source: "//t", AuthType: event.AuthSystem}, data)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		if err := e.add(raw); err != nil {
			t.Fatal(err)
		}
	}
	add(event.UserCreated, "a", User{UID: "a", Email: "a@old.example"})
	add(event.UserCreated, "b", User{UID: "b"})
	add(event.UserUpdated, "a", User{UID: "a", Email: "a@new.example"})
	add(event.UserDeleted, "b", map[string]string{"uid": "b"})
	add(event.UserDeleted, "never", map[string]string{"uid": "never"})
	if err := e.end(); err != nil {
		t.Fatal(err)
	}
	if e.lines != 4 || len(e.written) != 1 || bytes.Contains(b.Bytes(), []byte("never")) {
		t.Errorf("%d lines and %d users:\n%s", e.lines, len(e.written), &b)
	}
	users, err := ParseExport(&b)
	if err != nil || len(users) != 1 || users[0].Email != "a@new.example" {
		t.Errorf("read back: %+v, %v", users, err)
	}
	if err := e.add([]byte(`{"type":"` + event.UserCreated + `","data":{"uid":"c","shape":1}}`)); err == nil {
		t.Error("a field that would be lost was taken")
	}
}
