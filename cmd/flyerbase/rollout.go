package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

const rolloutUsage = `usage: flyerbase rollout [-server URL] <command>

  start -f spec.json      start a rollout (spec as in docs/rollouts.md)
  list                    list rollouts
  status <id>             show one rollout
  resume <id>             continue a paused step
  abort <id> [reason]     roll back now

-server defaults to $FLYERBASE_ROLLOUTS_URL, then http://localhost:8282.`

func rolloutCmd(args []string) error {
	fs := flag.NewFlagSet("rollout", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, rolloutUsage) }
	def := os.Getenv("FLYERBASE_ROLLOUTS_URL")
	if def == "" {
		def = "http://localhost:8282"
	}
	server := fs.String("server", def, "rollouts API URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c := &apiClient{base: strings.TrimSuffix(*server, "/"), http: &http.Client{Timeout: 30 * time.Second}}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return errors.New("missing command")
	}
	id := func() (string, error) {
		if len(rest) < 2 {
			return "", fmt.Errorf("%s needs a rollout id", rest[0])
		}
		return url.PathEscape(rest[1]), nil
	}
	switch rest[0] {
	case "start":
		sf := flag.NewFlagSet("start", flag.ContinueOnError)
		file := sf.String("f", "", "spec file ('-' for stdin)")
		if err := sf.Parse(rest[1:]); err != nil {
			return err
		}
		var body []byte
		var err error
		switch *file {
		case "":
			return errors.New("start needs -f spec.json")
		case "-":
			body, err = io.ReadAll(os.Stdin)
		default:
			body, err = os.ReadFile(*file)
		}
		if err != nil {
			return err
		}
		return c.show(c.do(http.MethodPost, "/v1/rollouts", body))
	case "list":
		var out struct{ Rollouts []rolloutView }
		if err := c.decode(c.do(http.MethodGet, "/v1/rollouts", nil), &out); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tKIND\tTARGET\tCANDIDATE\tPHASE\tWAVE\tSTEP\tWEIGHT\tMESSAGE")
		for _, r := range out.Rollouts {
			if r.Kind == "release" {
				r.Target, r.Candidate = fmt.Sprintf("%d members", len(r.Members)), "-"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d/%d\t%d%%\t%s\n", r.ID, r.Kind, r.Target, r.Candidate,
				r.Status.Phase, r.Status.Wave+1, r.Status.Step+1, r.Steps, r.Status.Weight, r.Status.Message)
		}
		return tw.Flush()
	case "status":
		i, err := id()
		if err != nil {
			return err
		}
		return c.show(c.do(http.MethodGet, "/v1/rollouts/"+i, nil))
	case "resume":
		i, err := id()
		if err != nil {
			return err
		}
		return c.show(c.do(http.MethodPost, "/v1/rollouts/"+i+"/resume", nil))
	case "abort":
		i, err := id()
		if err != nil {
			return err
		}
		b, _ := json.Marshal(map[string]string{"reason": strings.Join(rest[2:], " ")})
		return c.show(c.do(http.MethodPost, "/v1/rollouts/"+i+"/abort", b))
	}
	fs.Usage()
	return fmt.Errorf("unknown command %q", rest[0])
}

type rolloutView struct {
	ID, Kind, Target, Stable, Candidate string
	Steps                               int
	Members                             []struct{ Kind, Target, Stable, Candidate string }
	Status                              struct {
		Phase   string
		Wave    int
		Step    int
		Weight  int
		Mirror  bool
		Message string
	}
}

type apiClient struct {
	base string
	http *http.Client
}

type result struct {
	body []byte
	err  error
}

func (c *apiClient) do(method, path string, body []byte) result {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return result{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return result{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return result{err: err}
	}
	if resp.StatusCode/100 != 2 {
		var e struct{ Error string }
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return result{err: fmt.Errorf("%s: %s", resp.Status, e.Error)}
		}
		return result{err: fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(b))}
	}
	return result{body: b}
}

func (c *apiClient) decode(r result, v any) error {
	if r.err != nil {
		return r.err
	}
	return json.Unmarshal(r.body, v)
}

func (c *apiClient) show(r result) error {
	if r.err != nil {
		return r.err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, r.body, "", "  "); err != nil {
		_, err = os.Stdout.Write(r.body)
		return err
	}
	_, err := buf.WriteTo(os.Stdout)
	return err
}
