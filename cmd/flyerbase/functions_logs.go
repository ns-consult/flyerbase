package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/ns-consult/flyerbase/internal/functionlogs"
)

const (
	// logStorePod keeps the lines of deploy/observability/logs.
	logStorePod  = "victoria-logs-0"
	logStorePort = 9428
)

func functionsLogsCmd(args []string, usage func(), stdout io.Writer) error {
	fs := flag.NewFlagSet("functions logs", flag.ContinueOnError)
	fs.Usage = usage
	var a functionlogs.Ask
	fs.StringVar(&a.Project, "project", "", "")
	fs.StringVar(&a.Env, "env", "", "")
	fs.StringVar(&a.Revision, "revision", "", "")
	fs.StringVar(&a.Severity, "severity", "", "")
	fs.Func("field", "", func(s string) error { a.Fields = append(a.Fields, s); return nil })
	fs.StringVar(&a.Text, "text", "", "")
	fs.BoolVar(&a.Builds, "builds", false, "")
	fs.DurationVar(&a.Since, "since", time.Hour, "")
	fs.IntVar(&a.Limit, "n", 100, "")
	store := fs.String("logs-url", "", "")
	kubeContext := fs.String("context", "", "")
	api := fs.String("url", "", "")
	tokenFile := fs.String("token-file", "", "")
	refreshFile := fs.String("refresh-token-file", "", "")
	authURL := fs.String("auth-url", os.Getenv("FLYERBASE_AUTH_URL"), "")
	asJSON := fs.Bool("json", false, "")
	for {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if a.Function != "" {
			return errors.New("want one function")
		}
		a.Function, args = fs.Arg(0), fs.Args()[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if a.Function == "" || *api == "" && (a.Project == "" || a.Env == "") {
		fs.Usage()
		return errors.New("want a function, and -url or -project and -env")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var lines []map[string]string
	var err error
	if *api != "" {
		for _, f := range []string{"project", "env", "logs-url", "context"} {
			if given[f] {
				return fmt.Errorf("-%s is for going straight to the log store, which -url does without", f)
			}
		}
		lines, err = logsOverAPI(ctx, *api, a, given, *tokenFile, *refreshFile, *authURL)
	} else {
		for _, f := range []string{"token-file", "refresh-token-file", "auth-url"} {
			if given[f] {
				return fmt.Errorf("-%s goes with -url", f)
			}
		}
		lines, err = logsFromStore(ctx, *store, *kubeContext, a)
	}
	if err != nil {
		return err
	}
	if len(lines) == a.Limit {
		_, _ = fmt.Fprintf(os.Stderr, "the newest %d lines; -n gives more\n", a.Limit)
	}
	for _, l := range slices.Backward(lines) {
		if err := printLogLine(stdout, l, *asJSON); err != nil {
			return err
		}
	}
	return nil
}

// logsFromStore asks the log store itself, through the cluster unless its address is given.
func logsFromStore(ctx context.Context, store, kubeContext string, a functionlogs.Ask) ([]map[string]string, error) {
	query, err := a.Query()
	if err != nil {
		return nil, err
	}
	if store == "" {
		cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
		if err != nil {
			return nil, err
		}
		port, err := forwardPod(ctx, cfg, "observability", logStorePod, logStorePort)
		if err != nil {
			return nil, fmt.Errorf("the log store %s in the namespace observability: %w (docs/observability.md#function-logs says how to install it)", logStorePod, err)
		}
		store = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	return functionlogs.Read(ctx, store, query)
}

// logsOverAPI asks the environment's API as the person whose token it has.
func logsOverAPI(ctx context.Context, addr string, a functionlogs.Ask, given map[string]bool, tokenFile, refreshFile, authURL string) ([]map[string]string, error) {
	base, err := apiAddress("environment", addr)
	if err != nil {
		return nil, err
	}
	var token string
	var signIn *dataSignIn
	switch {
	case given["refresh-token-file"] && given["token-file"]:
		return nil, errors.New("-refresh-token-file and -token-file don't go together: give one of them")
	case given["auth-url"] && !given["refresh-token-file"]:
		return nil, errors.New("-auth-url goes with -refresh-token-file only")
	case given["refresh-token-file"]:
		if signIn, err = newDataSignIn(refreshFile, authURL, given["auth-url"]); err != nil {
			return nil, err
		}
		t, err := signIn.token(ctx)
		if err != nil {
			return nil, signIn.clean(err)
		}
		token = t.text
	case given["token-file"]:
		token, err = apiToken(&tokenFile)
	default:
		token, err = apiToken(nil)
	}
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("-url needs your token, in $FLYERBASE_TOKEN, -token-file or -refresh-token-file")
	}
	client := &http.Client{Timeout: time.Minute,
		// The token is for this address, not for where it points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	lines, err := functionlogs.ReadAPI(ctx, client, base, token, a)
	return lines, withoutToken(err, token)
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
