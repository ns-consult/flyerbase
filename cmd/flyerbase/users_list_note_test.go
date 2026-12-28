package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

// With a second page, the only indication that the list is incomplete is
// the message on standard error. Losing that message must fail the command.
func TestUsersListMissingPageNotice(t *testing.T) {
	p := newLookAfterPeople(t)
	for _, u := range usersListMakeUp(2, []string{"admin"}) {
		p.put(event.UserCreated, u.record())
	}
	args := []string{"list", "-limit", "1", "-nats", p.url, "-project", p.project, "-env", p.env}
	var out bytes.Buffer
	notes := lookAfterQuietly(t, func() {
		if err := usersCmd(args, strings.NewReader(""), &out); err != nil {
			t.Errorf("with writable outputs: %v", err)
		}
	})
	if !strings.Contains(notes, "-after") || out.Len() == 0 {
		t.Fatalf("expected the first page and a continuation: %q %q", out.String(), notes)
	}
	readOnly, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnly.Close() }()
	saved := os.Stderr
	os.Stderr = readOnly
	defer func() { os.Stderr = saved }()
	out.Reset()
	if err := usersCmd(args, strings.NewReader(""), &out); err == nil {
		t.Error("users list succeeded even though the continuation notice could not be written")
	}
}
