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
		{"document erasures", v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}", On: []v1alpha1.DocumentOp{"deleted", "erased"}}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_DB_DEFAULT", Filter: "fb.demo.dev.db.default.doc.events.*",
				Types: []string{event.DocumentDeleted, event.DocumentErased}}},
		{"document, other database, recursive", v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Database: "audit", Path: "users/{uid}/{rest=**}"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_DB_AUDIT", Filter: "fb.demo.dev.db.audit.doc.users.*.>"}},
		{"document, any depth", v1alpha1.FunctionTrigger{Document: &v1alpha1.DocumentTrigger{Path: "{path=**}/comments/{id}"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_DB_DEFAULT", Filter: "fb.demo.dev.db.default.doc.>", Path: "**/comments/*"}},
		{"storage prefix", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "users/"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.users.>", Types: []string{event.ObjectFinalized}}},
		{"storage, escaped prefix", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "flyers.2026"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.flyers~2E2026.>", Types: []string{event.ObjectFinalized}}},
		{"storage deletes", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", Prefix: "users", On: []v1alpha1.ObjectOp{"deleted"}}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.users.>", Types: []string{event.ObjectDeleted}}},
		{"storage uploads and deletes", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads", On: []v1alpha1.ObjectOp{"finalized", "deleted"}}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.>", Types: []string{event.ObjectFinalized, event.ObjectDeleted}}},
		{"schedule", v1alpha1.FunctionTrigger{Schedule: &v1alpha1.ScheduleTrigger{Cron: "0 0 9 * * MON-FRI", TimeZone: "America/New_York"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_SCHEDULES", Filter: "fb.demo.dev.schedule.fired.fn-f", Types: []string{event.ScheduleFired}}},
		{"task queue named after the function", v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_TASKS", Filter: "fb.demo.dev.task.q.f", Types: []string{event.TaskDispatched}}},
		{"task queue", v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{Queue: "thumbnails"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_TASKS", Filter: "fb.demo.dev.task.q.thumbnails", Types: []string{event.TaskDispatched}}},
		{"config set", v1alpha1.FunctionTrigger{Config: &v1alpha1.ConfigTrigger{Set: "web"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_CONFIG", Filter: "fb.demo.dev.config.web", Types: []string{event.ConfigUpdated}}},
		{"every config set", v1alpha1.FunctionTrigger{Config: &v1alpha1.ConfigTrigger{}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_CONFIG", Filter: "fb.demo.dev.config.*", Types: []string{event.ConfigUpdated}}},
		{"topic", v1alpha1.FunctionTrigger{Topic: &v1alpha1.TopicTrigger{Name: "user.signed-up"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_TOPICS", Filter: "fb.demo.dev.topic.user~2Esigned-up", Types: []string{event.TopicPublished}}},
		{"job", v1alpha1.FunctionTrigger{Job: &v1alpha1.JobTrigger{Name: "export"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_JOBS", Filter: "fb.demo.dev.job.export", Types: []string{event.JobFinished}}},
		{"users", v1alpha1.FunctionTrigger{User: &v1alpha1.UserTrigger{}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_AUTH", Filter: "fb.demo.dev.auth.user.>", Types: []string{event.UserCreated, event.UserDeleted}}},
		{"new users", v1alpha1.FunctionTrigger{User: &v1alpha1.UserTrigger{On: []v1alpha1.UserOp{"created"}}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_AUTH", Filter: "fb.demo.dev.auth.user.>", Types: []string{event.UserCreated}}},
		{"whole bucket", v1alpha1.FunctionTrigger{Storage: &v1alpha1.StorageTrigger{Bucket: "uploads"}},
			v1alpha1.CompiledTrigger{Stream: "FB_DEMO_DEV_STORAGE", Filter: "fb.demo.dev.bucket.uploads.obj.>", Types: []string{event.ObjectFinalized}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Compile("demo", "dev", "f", &c.trigger)
			if err != nil {
				t.Fatal(err)
			}
			if got.Stream != c.want.Stream || got.Filter != c.want.Filter || got.Path != c.want.Path || !slices.Equal(got.Types, c.want.Types) {
				t.Fatalf("got %+v, want %+v", *got, c.want)
			}
		})
	}
	for _, bad := range []v1alpha1.FunctionTrigger{
		{},
		{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}},
		{Storage: &v1alpha1.StorageTrigger{Bucket: "Bad_Bucket"}},
		{Storage: &v1alpha1.StorageTrigger{Bucket: "b", Prefix: "a/../b"}},
		{Storage: &v1alpha1.StorageTrigger{Bucket: "b", On: []v1alpha1.ObjectOp{"created"}}},
		{Document: &v1alpha1.DocumentTrigger{Path: "events/{id}", On: []v1alpha1.DocumentOp{"renamed"}}},
		{Document: &v1alpha1.DocumentTrigger{Path: "{a=**}/events/{b=**}"}},
		{Schedule: &v1alpha1.ScheduleTrigger{Every: "100ms"}},
		{Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily", TimeZone: "Nowhere/Land"}},
		{Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily"}, Storage: &v1alpha1.StorageTrigger{Bucket: "b"}},
		{Task: &v1alpha1.TaskTrigger{Queue: "Bad.Queue"}},
		{Task: &v1alpha1.TaskTrigger{}, Schedule: &v1alpha1.ScheduleTrigger{Cron: "@daily"}},
		{Config: &v1alpha1.ConfigTrigger{Set: "Web!"}},
		{Topic: &v1alpha1.TopicTrigger{}},
		{Job: &v1alpha1.JobTrigger{Name: "Export"}},
		{Job: &v1alpha1.JobTrigger{Name: "export"}, Task: &v1alpha1.TaskTrigger{}},
		{Topic: &v1alpha1.TopicTrigger{Name: "a topic"}},
		{Topic: &v1alpha1.TopicTrigger{Name: "orders"}, Task: &v1alpha1.TaskTrigger{}},
		{User: &v1alpha1.UserTrigger{On: []v1alpha1.UserOp{"updated"}}},
		{User: &v1alpha1.UserTrigger{}, Topic: &v1alpha1.TopicTrigger{Name: "orders"}},
		{Config: &v1alpha1.ConfigTrigger{}, Task: &v1alpha1.TaskTrigger{}},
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

func TestFileTriggerCarriesQueueAndRate(t *testing.T) {
	f := &v1alpha1.Function{}
	f.Name = "resize"
	f.Spec.Delivery.RateLimit = "30/m"
	ct, err := Compile("demo", "dev", f.Name, &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}})
	if err != nil {
		t.Fatal(err)
	}
	f.Status.Trigger, f.Status.URL = ct, "http://resize.ns.svc.cluster.local"
	ft := FileTrigger(f)
	if ft.Queue != "resize" || ft.RateLimit != 0.5 || ft.Filter != "fb.demo.dev.task.q.resize" {
		t.Fatalf("file trigger %+v", ft)
	}
}

func TestParseRate(t *testing.T) {
	for in, want := range map[string]float64{"": 0, "5/s": 5, "30/m": 0.5, "0.5/s": 0.5, "36/h": 0.01} {
		if got, err := ParseRate(in); err != nil || got != want {
			t.Errorf("%q: %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"5", "0/s", "5/d", "x/s", "-1/s"} {
		if _, err := ParseRate(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
