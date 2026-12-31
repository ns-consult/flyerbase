package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/tools/clientcmd"
)

const (
	// logStorePod keeps the lines of deploy/observability/logs.
	logStorePod  = "victoria-logs-0"
	logStorePort = 9428
	maxLogLines  = 10000
)

// logSeverities are Google Cloud's, from the least to the most severe, which
// Firebase's logger writes too.
var logSeverities = []string{"DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}

// logAsk says which lines of a function to read.
type logAsk struct {
	project, env, function string
	revision               string
	severity               string // this one and what is more severe
	fields                 []string
	text                   string
	builds                 bool
	since                  time.Duration
	limit                  int
}

// query is the ask in LogsQL. Whatever a person typed goes in as a quoted text.
func (a logAsk) query() (string, error) {
	q := strconv.Quote
	parts := []string{
		fmt.Sprintf("{project=%s,env=%s,function=%s}", q(a.project), q(a.env), q(a.function)),
		fmt.Sprintf("_time:%ds", int(a.since.Seconds())),
	}
	if a.builds {
		parts = append(parts, "build:*")
	} else {
		parts = append(parts, `build:=""`)
	}
	if a.revision != "" {
		parts = append(parts, "revision:="+q(a.revision))
	}
	if a.severity != "" {
		i := slices.Index(logSeverities, strings.ToUpper(a.severity))
		if i < 0 {
			return "", fmt.Errorf("-severity is one of %s", strings.Join(logSeverities, ", "))
		}
		parts = append(parts, "severity:in("+strings.Join(logSeverities[i:], ",")+")")
	}
	for _, f := range a.fields {
		name, value, ok := strings.Cut(f, "=")
		if !ok || name == "" {
			return "", fmt.Errorf("-field %s: want NAME=VALUE", f)
		}
		parts = append(parts, q(name)+":="+q(value))
	}
	if a.text != "" {
		parts = append(parts, "_msg:"+q(a.text))
	}
	return fmt.Sprintf("%s | sort by (_time desc) limit %d | delete _stream, _stream_id", strings.Join(parts, " "), a.limit), nil
}

func functionsLogsCmd(args []string, usage func(), stdout io.Writer) error {
	fs := flag.NewFlagSet("functions logs", flag.ContinueOnError)
	fs.Usage = usage
	var a logAsk
	fs.StringVar(&a.project, "project", "", "")
	fs.StringVar(&a.env, "env", "", "")
	fs.StringVar(&a.revision, "revision", "", "")
	fs.StringVar(&a.severity, "severity", "", "")
	fs.Func("field", "", func(s string) error { a.fields = append(a.fields, s); return nil })
	fs.StringVar(&a.text, "text", "", "")
	fs.BoolVar(&a.builds, "builds", false, "")
	fs.DurationVar(&a.since, "since", time.Hour, "")
	fs.IntVar(&a.limit, "n", 100, "")
	store := fs.String("logs-url", "", "")
	kubeContext := fs.String("context", "", "")
	asJSON := fs.Bool("json", false, "")
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if a.function != "" {
			return errors.New("want one function")
		}
		a.function, args = fs.Arg(0), fs.Args()[1:]
	}
	if a.function == "" || a.project == "" || a.env == "" {
		fs.Usage()
		return errors.New("want a function, -project and -env")
	}
	if a.limit < 1 || a.limit > maxLogLines {
		return fmt.Errorf("-n is from 1 to %d", maxLogLines)
	}
	if a.since < time.Second {
		return errors.New("-since is at least 1s")
	}
	query, err := a.query()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if *store == "" {
		cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{CurrentContext: *kubeContext}).ClientConfig()
		if err != nil {
			return err
		}
		port, err := forwardPod(ctx, cfg, "observability", logStorePod, logStorePort)
		if err != nil {
			return fmt.Errorf("the log store %s in the namespace observability: %w (docs/observability.md#function-logs says how to install it)", logStorePod, err)
		}
		*store = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	lines, err := readLogs(ctx, *store, query)
	if err != nil {
		return err
	}
	if len(lines) == a.limit {
		_, _ = fmt.Fprintf(os.Stderr, "the newest %d lines; -n gives more\n", a.limit)
	}
	for _, l := range slices.Backward(lines) {
		if err := printLogLine(stdout, l, *asJSON); err != nil {
			return err
		}
	}
	return nil
}

// readLogs gives the lines that the query finds, in its order.
func readLogs(ctx context.Context, store, query string) ([]map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(store, "/")+"/select/logsql/query",
		strings.NewReader(url.Values{"query": {query}}.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		return nil, fmt.Errorf("the log store answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var lines []map[string]string
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var l map[string]string
		if err := dec.Decode(&l); errors.Is(err, io.EOF) {
			return lines, nil
		} else if err != nil {
			return nil, fmt.Errorf("the log store's answer: %w", err)
		}
		lines = append(lines, l)
	}
}

// printLogLine prints a line's time, severity, revision (or build), message and its own fields.
func printLogLine(w io.Writer, l map[string]string, asJSON bool) error {
	if asJSON {
		raw, err := json.Marshal(l)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", raw)
		return err
	}
	from, severity := l["revision"], l["severity"]
	if l["build"] != "" {
		from = l["build"]
	}
	if severity == "" {
		severity = "-"
	}
	var own strings.Builder
	for _, k := range slices.Sorted(maps.Keys(l)) {
		switch k {
		case "_time", "_msg", "severity", "revision", "build", "project", "env", "function", "namespace", "pod", "container", "stream":
			continue
		}
		v := l[k]
		if v == "" || strings.ContainsAny(v, " \"=") || strconv.Quote(v) != `"`+v+`"` {
			v = strconv.Quote(v)
		}
		own.WriteString("  " + k + "=" + v)
	}
	// What a program wrote must not steer the terminal.
	msg := strings.Map(func(r rune) rune {
		if r != '\t' && (r < ' ' || r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, l["_msg"])
	_, err := fmt.Fprintf(w, "%s %-7s %s  %s%s\n", l["_time"], severity, from, msg, own.String())
	return err
}
