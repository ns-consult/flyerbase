// Package functionlogs reads what functions wrote from the log store of
// deploy/observability/logs (docs/observability.md#function-logs), for the command
// line and for people who have a sign-in but no way into the cluster.
package functionlogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxLines is the most that one ask gives.
	MaxLines = 10000
	// maxAnswer is the most that is read of the store's answer.
	maxAnswer = 64 << 20
)

// Severities are Google Cloud's, from the least to the most severe, which
// Firebase's logger writes too.
var Severities = []string{"DEBUG", "INFO", "NOTICE", "WARNING", "ERROR", "CRITICAL", "ALERT", "EMERGENCY"}

// Ask says which lines of a function to read.
type Ask struct {
	Project, Env, Function string
	Revision               string
	Severity               string   // this one and what is more severe
	Fields                 []string // NAME=VALUE
	Text                   string   // words in the message
	Builds                 bool     // what its builds wrote instead
	Since                  time.Duration
	Limit                  int // the newest
}

// Query is the ask in LogsQL. Whatever a person typed goes in as a quoted text.
func (a Ask) Query() (string, error) {
	if a.Limit < 1 || a.Limit > MaxLines {
		return "", fmt.Errorf("the number of lines is from 1 to %d", MaxLines)
	}
	if a.Since < time.Second {
		return "", errors.New("since is at least 1s")
	}
	q := strconv.Quote
	parts := []string{
		fmt.Sprintf("{project=%s,env=%s,function=%s}", q(a.Project), q(a.Env), q(a.Function)),
		fmt.Sprintf("_time:%ds", int(a.Since.Seconds())),
	}
	if a.Builds {
		parts = append(parts, "build:*")
	} else {
		parts = append(parts, `build:=""`)
	}
	if a.Revision != "" {
		parts = append(parts, "revision:="+q(a.Revision))
	}
	if a.Severity != "" {
		i := slices.Index(Severities, strings.ToUpper(a.Severity))
		if i < 0 {
			return "", fmt.Errorf("severity is one of %s", strings.Join(Severities, ", "))
		}
		parts = append(parts, "severity:in("+strings.Join(Severities[i:], ",")+")")
	}
	for _, f := range a.Fields {
		name, value, ok := strings.Cut(f, "=")
		if !ok || name == "" {
			return "", fmt.Errorf("field %s: want NAME=VALUE", f)
		}
		parts = append(parts, q(name)+":="+q(value))
	}
	if a.Text != "" {
		parts = append(parts, "_msg:"+q(a.Text))
	}
	return fmt.Sprintf("%s | sort by (_time desc) limit %d | delete _stream, _stream_id", strings.Join(parts, " "), a.Limit), nil
}

// Read gives the lines that the query finds, in its order.
func Read(ctx context.Context, store, query string) ([]map[string]string, error) {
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
	dec := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer))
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
