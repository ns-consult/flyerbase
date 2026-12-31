package functionlogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/permission"
)

const (
	// maxAPILines is the most that a person gets at once over the API.
	maxAPILines = 1000
	// maxSince is how far back a person can look; the store keeps two weeks.
	maxSince = 31 * 24 * time.Hour
	// askTime is how long the store may take.
	askTime = 20 * time.Second
	// maxFields is how many -field an ask may have.
	maxFields = 10
)

var functionName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// API answers GET /v1/functions/{name}/logs with what one function of one
// environment wrote, to signed-in people with the permission logs:read.
type API struct {
	Auth         caller.Authenticator
	Store        string // the log store's address
	Project, Env string
}

// Answer is what the API says: the lines, the newest first.
type Answer struct {
	Lines []map[string]string `json:"lines"`
}

// Register adds the route.
func (a *API) Register(mux *http.ServeMux) { mux.HandleFunc("GET /v1/functions/{name}/logs", a.serve) }

func (a *API) serve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	p, err := a.Auth.Principal(r)
	if err != nil || p.AuthType == event.AuthUnauthenticated {
		refuse(w, http.StatusUnauthorized, "sign in to read logs")
		return
	}
	name := r.PathValue("name")
	// Only people: an agent, a function or somebody of another environment has no say
	// here, whatever roles its token has.
	if p.AuthType != event.AuthUser || p.Shared != nil || !permission.Has(p.Roles, permission.LogsRead) {
		slog.WarnContext(ctx, "function logs refused", "function", name, "by", p.ID)
		refuse(w, http.StatusForbidden, "your account needs the permission "+permission.LogsRead+", which the role "+permission.Admin+" has")
		return
	}
	ask, err := askOf(r.URL.Query())
	if err == nil && !functionName.MatchString(name) {
		err = errors.New("that is no function's name")
	}
	ask.Project, ask.Env, ask.Function = a.Project, a.Env, name
	var query string
	if err == nil {
		query, err = ask.Query()
	}
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	// Lines can be about people, so who read them is on record.
	slog.InfoContext(ctx, "function logs read", "function", name, "by", p.ID)
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	lines, err := Read(ctx, a.Store, query)
	if err != nil {
		slog.ErrorContext(ctx, "log store", "err", err)
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, "the log store doesn't answer")
		return
	}
	if lines == nil {
		lines = []map[string]string{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Answer{Lines: lines})
}

func refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// askOf reads the parameters. One that it doesn't know is an error, since the answer
// would have more lines than asked for.
func askOf(q url.Values) (Ask, error) {
	a := Ask{Since: time.Hour, Limit: 100}
	for name, values := range q {
		v := values[0]
		if name != "field" && len(values) > 1 {
			return a, fmt.Errorf("%s is there more than once", name)
		}
		var err error
		switch name {
		case "since":
			a.Since, err = time.ParseDuration(v)
			if err == nil && a.Since > maxSince {
				err = fmt.Errorf("at most %s", maxSince)
			}
		case "limit":
			a.Limit, err = strconv.Atoi(v)
			if err == nil && a.Limit > maxAPILines {
				err = fmt.Errorf("at most %d", maxAPILines)
			}
		case "builds":
			a.Builds, err = strconv.ParseBool(v)
		case "revision":
			a.Revision = v
		case "severity":
			a.Severity = v
		case "text":
			a.Text = v
		case "field":
			if a.Fields = values; len(values) > maxFields {
				err = fmt.Errorf("at most %d", maxFields)
			}
		default:
			return a, fmt.Errorf("there is no parameter %q", name)
		}
		if err != nil {
			return a, fmt.Errorf("%s: %w", name, err)
		}
	}
	return a, nil
}

// ReadAPI asks an environment's API with a person's token. The ask's project and
// env don't count: it is the API's own.
func ReadAPI(ctx context.Context, client *http.Client, base *url.URL, token string, a Ask) ([]map[string]string, error) {
	q := url.Values{"since": {a.Since.String()}, "limit": {strconv.Itoa(a.Limit)}}
	for name, v := range map[string]string{"revision": a.Revision, "severity": a.Severity, "text": a.Text} {
		if v != "" {
			q.Set(name, v)
		}
	}
	if a.Builds {
		q.Set("builds", "true")
	}
	if len(a.Fields) > 0 {
		q["field"] = a.Fields
	}
	u := base.JoinPath("v1", "functions", url.PathEscape(a.Function), "logs")
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
		var said struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &said) != nil || said.Error == "" {
			said.Error = strings.TrimSpace(string(raw))
		}
		if resp.StatusCode == http.StatusNotFound {
			said.Error = "this environment doesn't give out logs (data.functionLogs in the chart)"
		}
		return nil, fmt.Errorf("%s: %s", resp.Status, said.Error)
	}
	var out Answer
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&out); err != nil {
		return nil, fmt.Errorf("the answer: %w", err)
	}
	return out.Lines, nil
}
