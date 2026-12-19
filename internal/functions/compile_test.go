package functions

import (
	"slices"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/event"
)

func TestCompile(t *testing.T) {
	cases := []struct {
		name    string
		trigger v1alpha1.FunctionTrigger
		want    v1alpha1.CompiledTrigger
	}{
		{"document", v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}", On: []v1alpha1.DocumentOp{"created", "updated"}}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_DB_DEFAULT", Filter: "fb.demo.dev.db.default.doc.events.*",
				Types: []string{event.DocumentCreated, event.DocumentUpdated}}},
		{"document, other database, recursive", v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Database: "audit", Path: "users/{uid}/{rest=**}"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_DB_AUDIT", Filter: "fb.demo.dev.db.audit.doc.users.*.>"}},
		{"storage prefix", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "users/"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.users.>", Types: []string{event.ObjectFinalized}}},
		{"storage, escaped prefix", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "flyers.2026"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.flyers~2E2026.>", Types: []string{event.ObjectFinalized}}},
		{"schedule", v1alpha1.FunctionTrigger{Schedule: &v1alpha1.ScheduleTrigger{Cron: "0 0 9 * * MON-FRI", TimeZone: "America/New_York"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_SCHEDULES", Filter: "fb.demo.dev.schedule.fired.fn-f", Types: []string{event.ScheduleFired}}},
		{"whole bucket", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.>", Types: []string{event.ObjectFinalized}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Compile("demo", "dev", "f", &c.trigger)
			if err != nil {
				t.Fatal(err)
			}
			if got.Stream != c.want.Stream || got.Filter != c.want.Filter || !slices.Equal(got.Types, c.want.Types) {
				t.Fatalf("got %+v, want %+v", *got, c.want)
			}
		})
	}
	for _, bad := range []v1alpha1.FunctionTrigger{
		{},
		{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}},
		{Storage: &v1alpha1.StorageTrigger{Bucket: "Bad_Bucket"}},
		{Storage: &v1alpha1.StorageTrigger{Bucket: "b", Prefix: "a/../b"}},
		{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}", On: []v1alpha1.DocumentOp{"renamed"}}},
		{Schedule: &v1alpha1.ScheduleTrigger{Every: "100ms"}},
		{Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily", TimeZone: "Nowhere/Land"}},
		{Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}},
	} {
		if _, err := Compile("demo", "dev", "f", &bad); err == nil {
			t.Errorf("%+v compiled", bad)
		}
	}
}

func TestFileTriggerCarriesSchedule(t *testing.T) {
	f := &v1alpha1.Function{}
	f.Name = "digest"
	ct, err := Compile("demo", "dev", f.Name, &v1alpha1.FunctionTrigger{Schedule: &v1alpha1.ScheduleTrigger{Every: "15m"}})
	if err != nil {
		t.Fatal(err)
	}
	f.Status.Trigger, f.Status.URL = ct, "http://digest.ns.svc.cluster.local"
	ft := FileTrigger(f)
	if ft.Name != "fn-digest" || ft.Schedule == nil || ft.Schedule.Every != "15m" || ft.Stream != "FB_DEMO_DEV_SCHEDULES" {
		t.Fatalf("file trigger %+v", ft)
	}
}
