package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/statebackup"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// TestStateRestore loses the accounts, flags, schedules and tasks of an
// environment and brings them back with the command.
func TestStateRestore(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	nc, js := testenv.NATS(t)
	ctx := context.Background()
	bucket := fmt.Sprintf("fb-state-%d", time.Now().UnixNano())
	if err := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret}).EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	t.Setenv("S3_ACCESS_KEY_ID", key)
	t.Setenv("S3_SECRET_ACCESS_KEY", secret)
	state := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := stateCmd(slices.Concat(args[:1], []string{"-project", "acme", "-env", "prod", "-nats", nc.ConnectedUrl(),
			"-s3-endpoint", endpoint, "-s3-bucket", bucket}, args[1:]), &out)
		return out.String(), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := state(args...)
		if err != nil {
			t.Fatalf("state %v: %v", args, err)
		}
		return out
	}
	if _, err := state("restore"); err == nil || !strings.Contains(err.Error(), "no copies") {
		t.Fatalf("a restore without copies: %v", err)
	}

	by := event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"}
	users := &auth.Directory{JS: js, Project: "acme", Env: "prod", Source: "//test"}
	flags := config.Env{JS: js, Project: "acme", Env: "prod"}
	plans := schedule.Env{JS: js, Project: "acme", Env: "prod"}
	queue := tasks.Env{JS: js, Project: "acme", Env: "prod"}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(users.Ensure(ctx, 1))
	check(flags.Ensure(ctx))
	check(plans.Ensure(ctx))
	check(queue.Ensure(ctx))
	link := auth.ProviderLink{Issuer: "https://id.example.com", Subject: "s1"}
	check(users.Create(ctx, &auth.User{UID: "ann", Email: "ann@example.com", CreatedAt: time.Now()}, by))
	_, err := users.Link(ctx, "ann", link, "ann@example.com", by)
	check(err)
	_, err = users.SetClaims(ctx, "ann", []string{"editor"}, nil, by)
	check(err)
	check(users.Create(ctx, &auth.User{UID: "bob", CreatedAt: time.Now()}, by))
	_, err = users.SetDisabled(ctx, "bob", true, by)
	check(err)
	flagSet := `{"flags":{"dark":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}}}`
	_, err = flags.Publish(ctx, "app", []byte(flagSet), by)
	check(err)
	check(plans.Apply(ctx, []schedule.Spec{{Name: "nightly", Cron: "0 0 3 * * *"}}))
	_, err = queue.Enqueue(ctx, "mail", tasks.Task{ID: "now", Data: 1}, by)
	check(err)
	_, err = queue.Enqueue(ctx, "mail", tasks.Task{ID: "later", Data: 2, Delay: time.Hour}, by)
	check(err)

	if out := must("backup"); out != "copied 5 streams that had changed\n" {
		t.Errorf("backup: %q", out)
	}
	if out := must("backup"); out != "copied 0 streams that had changed\n" {
		t.Errorf("a second backup: %q", out)
	}
	var copies []statebackup.Manifest
	check(json.Unmarshal([]byte(must("list", "-json")), &copies))
	if len(copies) != 5 {
		t.Errorf("list: %d copies", len(copies))
	}
	if out := must("list", users.Stream()); !strings.HasPrefix(out, users.Stream()+": ") || strings.Count(out, "\n") != 1 {
		t.Errorf("list of one: %q", out)
	}
	if _, err := state("list", "FB_NOBODY"); err == nil {
		t.Error("a stream without a copy was listed")
	}
	if _, err := state("list", "-at", "2020-01-01T00:00:00Z"); err == nil {
		t.Error("copies from before there were any were listed")
	}

	streams := js.StreamNames(ctx)
	for name := range streams.Name() {
		check(js.DeleteStream(ctx, name))
	}
	check(streams.Err())
	must("restore")
	must("restore") // again, as after one that was cut short

	u, err := users.ByProvider(ctx, link)
	check(err)
	if u.UID != "ann" || !slices.Equal(u.Roles, []string{"editor"}) {
		t.Errorf("ann came back as %+v", u)
	}
	u, err = users.Get(ctx, "bob")
	check(err)
	if !u.Disabled {
		t.Error("bob is no longer disabled")
	}
	r, err := flags.Current(ctx, "app")
	check(err)
	if r == nil || r.Sequence != 1 {
		t.Errorf("the flags came back as %+v", r)
	}
	s, err := js.Stream(ctx, plans.Stream())
	check(err)
	if _, err := s.GetLastMsgForSubject(ctx, "fb.acme.prod.schedule.def.nightly"); err != nil {
		t.Errorf("the schedule: %v", err)
	}
	look, err := queue.Look(ctx)
	check(err)
	qs, err := look.Queues(ctx)
	check(err)
	if len(qs) != 1 || qs[0].Waiting != 1 || qs[0].Planned != 1 {
		t.Errorf("the tasks came back as %+v", qs)
	}

	// Somebody who signed up since isn't lost to a restore by accident.
	check(users.Create(ctx, &auth.User{UID: "cat", CreatedAt: time.Now()}, by))
	if _, err := state("restore"); err == nil || !strings.Contains(err.Error(), "-replace") {
		t.Errorf("a restore over new events: %v", err)
	}
	if _, err := users.Get(ctx, "cat"); err != nil {
		t.Errorf("cat: %v", err)
	}
	must("restore", "-replace", users.Stream())
	if _, err := users.Get(ctx, "cat"); err == nil {
		t.Error("-replace kept a newer event")
	}
	if _, err := js.Stream(ctx, plans.Stream()); err != nil {
		t.Error(err)
	}
}
