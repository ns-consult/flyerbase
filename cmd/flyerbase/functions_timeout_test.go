package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/localfn"
)

func TestFailedSaysTimedOut(t *testing.T) {
	x := dispatch.Failure{ID: "7-03fa", Trigger: "fn-export", Reason: dispatch.ReasonRetriesExhausted, Attempts: 5, Timeout: 9 * time.Minute}
	if got := failureLines([]dispatch.Failure{x}); !strings.Contains(got, "  timed out after 9m0s  5 attempts") {
		t.Errorf("line %q", got)
	}
	if raw, _ := json.Marshal(failureJSON(x)); !strings.Contains(string(raw), `"timedOut":"9m0s"`) {
		t.Errorf("JSON %s", raw)
	}
	x.Timeout = 0
	if raw, _ := json.Marshal(failureJSON(x)); strings.Contains(string(raw), "timedOut") || !strings.Contains(failureLines([]dispatch.Failure{x}), "no status") {
		t.Errorf("without a timeout: %s", raw)
	}
}

func TestLocalTriggerTakesTheFunctionsTimeout(t *testing.T) {
	fn := &v1alpha1.Function{ObjectMeta: metav1.ObjectMeta{Name: "export"}, Spec: v1alpha1.FunctionSpec{
		Timeout: &metav1.Duration{Duration: 9 * time.Minute}, Trigger: &v1alpha1.FunctionTrigger{Task: &v1alpha1.TaskTrigger{}}}}
	if tr, err := localfn.Trigger("demo", "dev", fn, "http://127.0.0.1:8080"); err != nil || tr.Timeout != "9m0s" {
		t.Errorf("%+v %v", tr, err)
	}
	fn.Spec.Delivery.Timeout = &metav1.Duration{Duration: time.Minute}
	if _, err := localfn.Trigger("demo", "dev", fn, "http://127.0.0.1:8080"); err == nil {
		t.Error("two different timeouts accepted")
	}
}
