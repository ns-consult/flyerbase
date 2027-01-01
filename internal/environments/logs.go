package environments

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/fnsecrets"
)

const (
	// logLines and logBytes are how much of a container's log one answer takes, and
	// logLine how much of a line.
	logLines = 300
	logBytes = 1 << 20
	logLine  = 4 << 10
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

// logs serves the newest lines of an app's functions, oldest first:
//
//	GET /v1/environments/{name}/logs    {"running": true, "lines": [{"time", "severity", "text"}]}
//
// The caller needs the Kubernetes right to get environments/logs. There are only the
// lines of the pod that is there now: they are gone once the app sleeps. The value of a
// secret of the app is replaced by its name, which helps against a slip and not
// against code that wants it out.
func (e *Exporter) logs(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/environments/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		ctx, name := r.Context(), r.PathValue("name")
		w.Header().Set("Cache-Control", "no-store")
		broken := func(err error) {
			slog.ErrorContext(ctx, "logs", "environment", name, "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok, err := e.allowed(ctx, token, "get", "logs", name); err != nil {
			broken(err)
			return
		} else if !ok {
			http.Error(w, "this takes the right to get environments/logs", http.StatusForbidden)
			return
		}
		var env v1alpha1.Environment
		err := e.Get(ctx, client.ObjectKey{Name: name}, &env)
		switch {
		case apierrors.IsNotFound(err):
			http.Error(w, "no such environment", http.StatusNotFound)
			return
		case err != nil:
			broken(err)
			return
		case env.Spec.App == nil:
			http.Error(w, ErrNoApp.Error(), http.StatusConflict)
			return
		case env.Status.Namespace == "":
			http.Error(w, "the environment isn't ready yet", http.StatusConflict)
			return
		}
		running, lines, err := e.functionLogs(ctx, env.Status.Namespace)
		if err != nil {
			broken(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"running": running, "lines": lines})
	})
}

func (e *Exporter) functionLogs(ctx context.Context, namespace string) (bool, []LogLine, error) {
	pods, err := e.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: AppFunctionsLabel + "=true"})
	if err != nil {
		return false, nil, err
	}
	store := &fnsecrets.Store{Client: e.Client, Namespace: namespace, Codebase: AppCodebase}
	secret, err := store.Read(ctx)
	if err != nil {
		return false, nil, err
	}
	hide := hider(secret.Data)
	running, lines := false, []LogLine{}
	for _, pod := range pods.Items {
		running = running || pod.Status.Phase == corev1.PodRunning
		read := func(previous bool) error {
			rc, err := e.Kube.CoreV1().Pods(namespace).GetLogs(pod.Name, &corev1.PodLogOptions{Container: functionsContainer, Previous: previous,
				Timestamps: true, TailLines: ptr.To[int64](logLines), LimitBytes: ptr.To[int64](logBytes)}).Stream(ctx)
			if apierrors.IsNotFound(err) || apierrors.IsBadRequest(err) {
				return nil // it has no container yet, or the one before is gone
			}
			if err != nil {
				return err
			}
			defer func() { _ = rc.Close() }()
			got, err := readLog(rc, hide)
			lines = append(lines, got...)
			return err
		}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name != functionsContainer || s.LastTerminationState.Terminated == nil {
				continue
			}
			if err := read(true); err != nil {
				return false, nil, err
			}
			end := ended(s.LastTerminationState.Terminated)
			// Kubernetes rounds it down to a second, and the last words come before.
			if n := len(lines); n > 0 && lines[n-1].Time.After(end.Time) {
				end.Time = lines[n-1].Time
			}
			lines = append(lines, end)
		}
		if err := read(false); err != nil {
			return false, nil, err
		}
	}
	slices.SortStableFunc(lines, func(a, b LogLine) int { return cmp.Compare(a.Time.UnixNano(), b.Time.UnixNano()) })
	return running, lines[max(0, len(lines)-logLines):], nil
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
