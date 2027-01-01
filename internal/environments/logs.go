package environments

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
)

const (
	// logLines and logBytes are how much of a container's log one answer takes, and
	// logLine how much of a line.
	logLines = 300
	logBytes = 1 << 20
	logLine  = 4 << 10
	// logStart is how much of its beginning is looked through for what runs.
	logStart = 64 << 10
	// labelsKey is where firebase-functions says what kind of line it is.
	labelsKey = "logging.googleapis.com/labels"
)

var (
	// runnerFrame is a line of a stack trace in what runs the functions, and appDir where
	// that puts their files.
	runnerFrame = regexp.MustCompile(`(?m)^\s+at .*(?:/src/migrate/firebase-bridge/|node:internal/).*(?:\n|$)`)
	appDir      = regexp.MustCompile(`/tmp/app-[A-Za-z0-9]{6}/`)
)

// own leaves of a stack trace what is the app's, with the names that its files have.
func own(text string) string {
	return appDir.ReplaceAllString(strings.TrimRight(runnerFrame.ReplaceAllString(text, ""), "\n"), "functions/")
}

// LogLine is a line that an app's functions wrote.
type LogLine struct {
	Time     time.Time `json:"time"`
	Severity string    `json:"severity,omitempty"`
	Text     string    `json:"text"`
}

// AppFunctions is how an app's functions are doing.
type AppFunctions struct {
	// Deployed says that the app has some, and Running that they are awake.
	Deployed bool `json:"deployed"`
	Running  bool `json:"running"`
	// Functions are the names that they answer to, and Notes say what doesn't run and why.
	// Functions is null if nobody knows: they say it only when they start.
	Functions []string `json:"functions"`
	Notes     []string `json:"notes"`
	// Lines are the newest that they wrote, the oldest first.
	Lines []LogLine `json:"lines"`
}

// logs serves the newest lines of an app's functions, and what runs:
//
//	GET /v1/environments/{name}/logs    {"deployed", "running", "functions", "notes", "lines": [{"time", "severity", "text"}]}
//
// The caller needs the Kubernetes right to get environments/logs. There are only the
// lines of the pod that is there now: they are gone once the app sleeps. The value of a
// secret of the app is replaced by its name, which helps against a slip and not
// against code that wants it out.
func (e *Exporter) logs(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/environments/{name}/logs", e.forApp("get", "logs", func(w http.ResponseWriter, r *http.Request, env *v1alpha1.Environment) error {
		out, err := e.functions(r.Context(), e.Kube, env)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
		return nil
	}))
}

// Functions says how the functions of an environment's app are doing.
func (m *Mover) Functions(ctx context.Context, kube kubernetes.Interface, env string) (*AppFunctions, error) {
	e, err := m.withApp(ctx, env)
	if err != nil {
		return nil, err
	}
	return m.functions(ctx, kube, e)
}

func (m *Mover) functions(ctx context.Context, kube kubernetes.Interface, env *v1alpha1.Environment) (*AppFunctions, error) {
	out, namespace := &AppFunctions{Deployed: env.Spec.App.Functions != nil, Notes: []string{}, Lines: []LogLine{}}, env.Status.Namespace
	pods, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: AppFunctionsLabel + "=true"})
	if err != nil {
		return nil, err
	}
	secret, err := m.secretsIn(namespace).Read(ctx)
	if err != nil {
		return nil, err
	}
	hide := hider(secret.Data)
	// With a new version the old pod stays for a moment. The newest says what runs.
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	for _, pod := range pods.Items {
		read := func(o corev1.PodLogOptions) ([]LogLine, error) {
			o.Container, o.Timestamps = functionsContainer, true
			rc, err := kube.CoreV1().Pods(namespace).GetLogs(pod.Name, &o).Stream(ctx)
			if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) {
				return nil, nil // it has no container yet, or the one before is gone
			}
			if err != nil {
				return nil, err
			}
			defer func() { _ = rc.Close() }()
			return readLog(rc, hide)
		}
		last := corev1.PodLogOptions{TailLines: ptr.To[int64](logLines), LimitBytes: ptr.To[int64](logBytes)}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name != functionsContainer || s.LastTerminationState.Terminated == nil {
				continue
			}
			before := last
			before.Previous = true
			got, err := read(before)
			if err != nil {
				return nil, err
			}
			out.Lines = append(out.Lines, got...)
			if s.LastTerminationState.Terminated.FinishedAt.IsZero() {
				continue // the node lost it, and nobody knows when
			}
			end := ended(s.LastTerminationState.Terminated)
			// Kubernetes rounds it down to a second, and the last words come before.
			if n := len(out.Lines); n > 0 && out.Lines[n-1].Time.After(end.Time) {
				end.Time = out.Lines[n-1].Time
			}
			out.Lines = append(out.Lines, end)
		}
		got, err := read(last)
		if err != nil {
			return nil, err
		}
		out.Lines = append(out.Lines, got...)
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		out.Running = true
		// Without a number of lines, a limit takes the beginning.
		first, err := read(corev1.PodLogOptions{LimitBytes: ptr.To[int64](logStart)})
		if err != nil {
			return nil, err
		}
		if names, notes, ok := whatRuns(first); ok {
			out.Functions, out.Notes = names, notes
		}
	}
	slices.SortStableFunc(out.Lines, func(a, b LogLine) int { return cmp.Compare(a.Time.UnixNano(), b.Time.UnixNano()) })
	out.Lines = out.Lines[max(0, len(out.Lines)-logLines):]
	return out, nil
}

// whatRuns reads what the functions' server says when it starts (run-app-main.ts): a line
// for each export that can't run here, and the names of those that do. The two go different
// ways, so a note can come a little later. After that, it is the app that speaks.
func whatRuns(lines []LogLine) (names, notes []string, ok bool) {
	names, notes = []string{}, []string{}
	var said time.Time
	for _, l := range lines {
		if ok && l.Time.Sub(said) > time.Second {
			break
		}
		if note, is := strings.CutPrefix(l.Text, "note: "); is {
			notes = append(notes, note)
		} else if list, is := strings.CutPrefix(l.Text, "functions: "); is && !ok {
			ok, said = true, l.Time
			if list != "none" {
				names = strings.Split(list, ", ")
			}
		}
	}
	return names, notes, ok
}

// ended says why the functions stopped and were started again.
func ended(t *corev1.ContainerStateTerminated) LogLine {
	text := fmt.Sprintf("The functions stopped (exit code %d) and were started again.", t.ExitCode)
	if t.Reason == "OOMKilled" {
		text = "The functions took more memory than they may have. They were stopped and started again."
	}
	return LogLine{Time: t.FinishedAt.Time, Severity: "ERROR", Text: text}
}

// hider puts a secret's name where its value is. A short value isn't looked for: it
// would be found in words that have nothing to do with it.
func hider(secrets map[string][]byte) func(string) string {
	type pair struct{ name, value string }
	var all []pair
	for name, v := range secrets {
		if value := strings.TrimSpace(string(v)); len(value) >= 8 {
			all = append(all, pair{name, value})
			if b, _ := json.Marshal(value); len(b) != len(value)+2 {
				all = append(all, pair{name, string(b[1 : len(b)-1])})
			}
		}
	}
	// The longest first: one value can be the beginning of another.
	slices.SortFunc(all, func(a, b pair) int {
		return cmp.Or(cmp.Compare(len(b.value), len(a.value)), cmp.Compare(a.name, b.name))
	})
	var args []string
	for _, p := range all {
		args = append(args, p.value, "["+p.name+"]")
	}
	return strings.NewReplacer(args...).Replace
}

// readLog reads what Kubernetes gives with timestamps: a time, a space and the line.
// firebase-functions writes JSON with a severity and a message, console.log plain text.
func readLog(r io.Reader, hide func(string) string) ([]LogLine, error) {
	var out []LogLine
	in := bufio.NewReader(io.LimitReader(r, logBytes))
	for {
		line, err := in.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return out, nil // what has no end was cut off, and could be half a secret
		}
		if err != nil {
			return out, err
		}
		stamp, text, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		if at, bad := time.Parse(time.RFC3339Nano, stamp); ok && bad == nil {
			l := LogLine{Time: at, Text: text}
			var entry map[string]any
			if strings.HasPrefix(text, "{") && json.Unmarshal([]byte(text), &entry) == nil && entry["severity"] != nil {
				l.Severity, _ = entry["severity"].(string)
				message, _ := entry["message"].(string)
				l.Text = own(message)
			} else {
				l.Text = own(text)
			}
			labels, _ := entry[labelsKey].(map[string]any)
			if l.Severity != "" {
				for _, name := range []string{"severity", "message", labelsKey} {
					delete(entry, name)
				}
				if rest, err := json.Marshal(entry); err == nil && len(entry) > 0 {
					l.Text = strings.TrimSpace(l.Text + " " + string(rest))
				}
			}
			// firebase-functions says at each call that it looked at the token.
			if l.Text != "" && (labels["firebase-log-type"] != "callable-request-verification" || l.Severity != "DEBUG") {
				l.Text = hide(l.Text)
				if len(l.Text) > logLine {
					l.Text = strings.ToValidUTF8(l.Text[:logLine], "") + "…"
				}
				out = append(out, l)
			}
		}
	}
}
