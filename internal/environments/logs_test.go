package environments

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReadLog(t *testing.T) {
	const at = "2027-01-01T05:00:00.5Z "
	in := at + "plain with sk_live_hunter2 in it\n" +
		at + `{"severity":"ERROR","message":"Error: it broke\n    at pay (/tmp/app-qE09Qk/lib/a.js:2:1)\n    at next (/src/migrate/firebase-bridge/node_modules/router/index.js:3:5)","item":5}` + "\n" +
		at + "    at /src/migrate/firebase-bridge/node_modules/router/index.js:311:9\n" +
		at + "    at /tmp/app-qE09Qk/index.js:2:171\n" +
		at + `{"severity":"DEBUG","message":"Callable request verification passed","logging.googleapis.com/labels":{"firebase-log-type":"callable-request-verification"}}` + "\n" +
		at + `{"just":"json"}` + "\n" +
		at + `{"severity":"INFO","message":"two\nlines \"quoted\""}` + "\n" +
		at + `as JSON: a\"b\"cdefgh` + "\n" +
		at + strings.Repeat("é", logLine) + "\n" +
		"no time\n" +
		at + "the last is cut at sk_live_hun"
	got, err := readLog(strings.NewReader(in), hider(map[string][]byte{"STRIPE": []byte("sk_live_hunter2\n"), "SHORT": []byte("it"), "START": []byte("sk_live_"), "QUOTED": []byte(`a"b"cdefgh`)}))
	if err != nil {
		t.Fatal(err)
	}
	want := []LogLine{{Text: "plain with [STRIPE] in it"}, {Severity: "ERROR", Text: "Error: it broke\n    at pay (functions/lib/a.js:2:1) {\"item\":5}"}, {Text: "    at functions/index.js:2:171"}, {Text: `{"just":"json"}`}, {Severity: "INFO", Text: "two\nlines \"quoted\""},
		{Text: "as JSON: [QUOTED]"}, {Text: strings.Repeat("é", logLine/2) + "…"}}
	if len(got) != len(want) {
		t.Fatalf("%d lines: %+v", len(got), got)
	}
	for i := range want {
		if got[i].Text != want[i].Text || got[i].Severity != want[i].Severity || got[i].Time.Nanosecond() != 5e8 {
			t.Errorf("line %d: %.200v", i, got[i])
		}
	}
}

func TestEnded(t *testing.T) {
	now := metav1.NewTime(time.Unix(5, 0))
	if l := ended(&corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137, FinishedAt: now}); !strings.Contains(l.Text, "memory") || !l.Time.Equal(now.Time) {
		t.Error(l)
	}
	if l := ended(&corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 3}); !strings.Contains(l.Text, "exit code 3") {
		t.Error(l)
	}
}

func TestWhatRuns(t *testing.T) {
	at := "2027-01-01T05:00:00Z "
	lines, err := readLog(strings.NewReader(at+"the app's own\n"+at+"note: nightly isn't made with onCall or onRequest, and only those run here\n"+at+"functions: admin-cleanUp, pay\n"+at+"note: late stderr\n2027-01-01T05:00:09Z note: the app's\n2027-01-01T05:00:09Z functions: no\n"), hider(nil))
	if err != nil {
		t.Fatal(err)
	}
	names, notes, ok := whatRuns(lines)
	if !ok || !slices.Equal(names, []string{"admin-cleanUp", "pay"}) || len(notes) != 2 || !strings.HasPrefix(notes[0], "nightly isn't") {
		t.Errorf("%q, %q, %v", names, notes, ok)
	}
	if names, _, ok := whatRuns([]LogLine{{Text: "functions: none"}}); !ok || names == nil || len(names) != 0 {
		t.Errorf("%q, %v", names, ok)
	}
	if _, _, ok := whatRuns(lines[:1]); ok {
		t.Error("it is known before they said it")
	}
}
