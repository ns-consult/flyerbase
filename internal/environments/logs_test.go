package environments

import (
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
