package schemas

import (
	"bytes"
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite asyncapi/events.asyncapi.json")

const asyncAPIFile = "asyncapi/events.asyncapi.json"

func TestAsyncAPI(t *testing.T) {
	got, err := AsyncAPI()
	if err != nil {
		t.Fatal(err)
	}
	if *update {
		if err := os.WriteFile(asyncAPIFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(asyncAPIFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date: go test ./docs/schemas -run TestAsyncAPI -update", asyncAPIFile)
	}
}

func TestCheckSubject(t *testing.T) {
	for _, c := range []struct{ typ, subj, want string }{
		{"dev.flyerbase.document.v1.created", "fb.acme.dev.db.default.doc.posts.p1", ""},
		{"dev.flyerbase.document.v1.updated", "fb.acme.dev.db.default.doc.posts.p1.comments.c1", ""},
		{"dev.flyerbase.document.v1.created", "fb.acme.dev.db.default.doc", "want fb.{project}.{env}.db.{database}.doc.{path}"},
		{"dev.flyerbase.document.v1.created", "fb.acme.dev.auth.user.u1", "on subject"},
		{"dev.flyerbase.task.v1.dispatched", "fb.acme.dev.task.q.emails", ""},
		{"dev.flyerbase.task.v1.dispatched", "fb.acme.dev.task.delay.emails.01J", ""},
		{"dev.flyerbase.task.v1.dispatched", "fb.acme.dev.task.q.emails.extra", "task.q.{queue} or"},
		{"dev.flyerbase.messaging.v1.sendRequested", "fb.acme.dev.messages.send", ""},
		{"dev.flyerbase.decision.v1.made", "fb.system.dev.decisions", ""},
		{"dev.flyerbase.auth.v1.userDeleted", "anything", ""}, // no schema yet
	} {
		err := CheckSubject(c.typ, c.subj)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s on %s: %v", c.typ, c.subj, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s on %s: got %v, want an error about %q", c.typ, c.subj, err, c.want)
		}
	}
}

func TestChannelsCoverEveryType(t *testing.T) {
	on := map[string]bool{}
	for _, c := range Channels {
		for _, typ := range c.Types {
			on[TypePrefix+typ] = true
		}
		if c.Rest != "" && !strings.HasSuffix(c.Address, "{"+c.Rest+"}") {
			t.Errorf("%s: the many-token parameter %s must be last", c.Name, c.Rest)
		}
	}
	for _, typ := range Types() {
		if !on[typ] {
			t.Errorf("%s is on no channel", typ)
		}
	}
}
