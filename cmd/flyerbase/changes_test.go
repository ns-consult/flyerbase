package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

func TestChangesNameWhoMadeThem(t *testing.T) {
	nc, js := testenv.NATS(t)
	ctx := context.Background()
	where := []string{"-nats", nc.ConnectedUrl(), "-project", "acme", "-env", "prod"}
	run := func(what string, f func() error) {
		t.Helper()
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	changes := func(args ...string) []string {
		t.Helper()
		var out bytes.Buffer
		run("changes", func() error { return changesCmd(append(args, where...), &out) })
		return strings.Split(strings.TrimSpace(out.String()), "\n")
	}
	var out bytes.Buffer
	if err := changesCmd(where, &out); err == nil || !strings.Contains(err.Error(), "no environment prod") {
		t.Fatalf("changes of no environment: %q, %v", out.String(), err)
	}

	dir := &auth.Directory{JS: js, Project: "acme", Env: "prod", Source: "//auth/acme/prod"}
	run("ensure", func() error { return dir.Ensure(ctx, 1) })
	// Somebody signs up by themselves: that isn't a change by an operator.
	u := &auth.User{UID: "u1", Email: "ann@example.com"}
	err := dir.Create(ctx, u, event.Origin{AuthType: event.AuthUser, AuthID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := changes(); len(got) != 1 || !strings.HasPrefix(got[0], "no changes since ") {
		t.Fatalf("before any change: %q", got)
	}

	t.Setenv("FLYERBASE_OPERATOR", "ann")
	run("disable", func() error { return usersCmd(append([]string{"disable", u.UID}, where...), nil, &out) })
	t.Setenv("FLYERBASE_OPERATOR", "")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_ACTOR", "ben")
	t.Setenv("GITHUB_REPOSITORY", "acme/app")
	t.Setenv("GITHUB_RUN_ID", "42")
	flags := filepath.Join(t.TempDir(), "flags.json")
	if err := os.WriteFile(flags, []byte(`{"flags":{"a":{"state":"ENABLED","variants":{"on":true},"defaultVariant":"on"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("publish", func() error { return configCmd(append([]string{"publish", "app", flags}, where...), nil, &out) })
	t.Setenv("FLYERBASE_OPERATOR", "eve\x1b[2J")
	se := schedule.Env{JS: js, Project: "acme", Env: "prod", Replicas: 1}
	run("schedules", func() error { return se.Ensure(ctx) })
	run("schedule", func() error {
		return se.Apply(ctx, []schedule.Spec{{Name: "nightly", Cron: "0 0 3 * * *"}})
	})
	run("run", func() error { return schedulesCmd(append([]string{"run", "nightly"}, where...), &out) })
	run("erase", func() error { return eraseCmd(append([]string{"user", u.UID, "-by", "cleo"}, where...), &out) })

	got := changes()
	want := [][]string{
		{"ann", "auth.v1.userUpdated", "users/" + u.UID},
		{"github:ben@acme/app/actions/runs/42", "config.v1.updated", "config/app"},
		{`eve\u001b[2J`, "schedule.v1.fired", "schedules/nightly"},
		{"cleo", "erasure.v1.requested", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("changes: %q", got)
	}
	for i, w := range want {
		f := strings.Split(got[i], "\t")
		if len(f) != 4 || f[1] != w[0] || f[2] != w[1] || w[2] != "" && f[3] != w[2] {
			t.Errorf("change %d is %q, want %q", i, f, w)
		}
	}
	if got := changes("-by", "ANN"); len(got) != 1 || !strings.Contains(got[0], "\tann\t") {
		t.Errorf("by ann: %q", got)
	}
	if got := changes("-since", time.Now().Add(time.Hour).Format(time.RFC3339)); !strings.HasPrefix(got[0], "no changes") {
		t.Errorf("since later: %q", got)
	}
	for _, line := range changes("-json") {
		var ev event.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Sequence == "" {
			t.Fatalf("%q: %v", line, err)
		}
		eventtest.Check(t, &ev)
	}
}

func TestOperatorName(t *testing.T) {
	for _, k := range []string{"FLYERBASE_OPERATOR", "GITHUB_ACTIONS", "GITHUB_ACTOR"} {
		t.Setenv(k, "")
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if got := operatorName(); !strings.HasSuffix(got, "@"+host) || strings.HasPrefix(got, "@") {
		t.Errorf("on a machine: %q", got)
	}
	t.Setenv("FLYERBASE_OPERATOR", strings.Repeat("é", 300))
	if got := operatorName(); got != strings.Repeat("é", maxOperator) {
		t.Errorf("a long name: %q", got)
	}
}

func TestChangesSince(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for s, want := range map[string]time.Time{
		"12h": now.Add(-12 * time.Hour), "30d": now.AddDate(0, 0, -30), "2026-12-01T00:00:00Z": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		"": {}, "d": {}, "-1h": {}, "0d": {}, "-3d": {}, "999999999d": {}, "yesterday": {},
	} {
		if got, err := sinceTime(s, now); !got.Equal(want) || (err != nil) != want.IsZero() {
			t.Errorf("%q: %v, %v", s, got, err)
		}
	}
}
