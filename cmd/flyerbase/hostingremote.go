package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/deploytoken"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/hosting"
)

// sites is what the hosting commands need: hosting.Env does it with NATS and the
// object store, hosting.Remote over the deploy API.
type sites interface {
	Upload(ctx context.Context, site string, m *hosting.Manifest, local map[string]string) (string, int, error)
	Compare(ctx context.Context, site, channel string, m *hosting.Manifest) (*hosting.Changes, error)
	CompareStored(ctx context.Context, site, channel, release string) (*hosting.Changes, error)
	Release(ctx context.Context, site, channel, release string, o event.Origin) (*hosting.Pointer, error)
	ReleaseUntil(ctx context.Context, site, channel, release string, expires time.Time, o event.Origin) (*hosting.Pointer, error)
	Rollback(ctx context.Context, site, channel, release string, o event.Origin) (*hosting.Pointer, error)
	Remove(ctx context.Context, site, channel string, o event.Origin) (*hosting.Removed, error)
	Channels(ctx context.Context, site string) ([]hosting.Pointer, error)
	History(ctx context.Context, site, channel string) ([]hosting.Pointer, error)
}

// signInFlags are a command's flags for how a CI job gets a deploy token.
type signInFlags struct {
	authURL, jobTokenFile, audience *string
}

func addSignInFlags(fs *flag.FlagSet, authURL string) signInFlags {
	return signInFlags{
		authURL:      fs.String("auth-url", "", authURL),
		jobTokenFile: fs.String("job-token-file", "", "the file with the CI job's identity token"),
		audience:     fs.String("audience", "", "the audience to ask GitHub for (default fb-{project}-{env})"),
	}
}

// open is the exchange of the job's token at authURL, over client.
func (f signInFlags) open(client *http.Client, authURL, project, env string) (*deploySignIn, error) {
	base, err := apiAddress("Auth API", authURL)
	if err != nil {
		return nil, err
	}
	audience := *f.audience
	if audience == "" {
		audience = fmt.Sprintf("fb-%s-%s", project, env)
	}
	d := &deploySignIn{auth: strings.TrimSuffix(base.String(), "/"), http: client}
	d.job, err = jobToken(client, *f.jobTokenFile, audience)
	return d, err
}

// deployClient sends requests that carry a token. The token is for the address it was
// given for, not for where that points to.
func deployClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// remoteFlags are the flags for a deploy API, of the commands hosting and config.
type remoteFlags struct {
	url *string
	signInFlags
}

func addRemoteFlags(fs *flag.FlagSet) remoteFlags {
	return remoteFlags{
		url:         fs.String("url", "", "the environment's API, to go through it with a deploy token rather than straight to NATS"),
		signInFlags: addSignInFlags(fs, "the Auth API (default {-url}/auth)"),
	}
}

// open is the deploy API that the flags name, and nil without -url.
func (f remoteFlags) open(fs *flag.FlagSet, project, env string) (*deploytoken.Client, error) {
	mine := map[string]bool{"auth-url": true, "job-token-file": true, "audience": true}
	direct := map[string]bool{"nats": true, "replicas": true, "s3-endpoint": true, "s3-bucket": true, "s3-region": true}
	var wrong error
	fs.Visit(func(fl *flag.Flag) {
		if *f.url == "" && mine[fl.Name] {
			wrong = fmt.Errorf("-%s is for the deploy API, and there is no -url", fl.Name)
		}
		if *f.url != "" && direct[fl.Name] {
			wrong = fmt.Errorf("-%s is for going straight to the environment, which -url does without", fl.Name)
		}
	})
	if wrong != nil || *f.url == "" {
		return nil, wrong
	}
	base, err := apiAddress("environment", *f.url)
	if err != nil {
		return nil, err
	}
	authURL := *f.authURL
	if authURL == "" {
		authURL = strings.TrimSuffix(base.String(), "/") + "/auth"
	}
	client := deployClient(5 * time.Minute) // a file of 32 MiB on a slow line
	d, err := f.signInFlags.open(client, authURL, project, env)
	if err != nil {
		return nil, err
	}
	return &deploytoken.Client{URL: strings.TrimSuffix(base.String(), "/"), Token: d.token, HTTP: client}, nil
}

// jobToken is how to get the CI job's identity token: from a file, from
// $FLYERBASE_JOB_TOKEN, or from GitHub.
func jobToken(client *http.Client, file, audience string) (func(context.Context) (string, error), error) {
	clean := func(s, from string) (string, error) {
		if s = strings.TrimSpace(s); s == "" || strings.ContainsAny(s, " \t\r\n") {
			return "", fmt.Errorf("%s holds no token", from)
		}
		return s, nil
	}
	if file != "" {
		return func(context.Context) (string, error) { // each time, since something may renew it
			b, err := os.ReadFile(file)
			if err != nil {
				return "", err
			}
			return clean(string(b), file)
		}, nil
	}
	if t := os.Getenv("FLYERBASE_JOB_TOKEN"); t != "" {
		t, err := clean(t, "$FLYERBASE_JOB_TOKEN")
		return func(context.Context) (string, error) { return t, nil }, err
	}
	from, with := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if from == "" || with == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			return nil, errors.New("this job may not ask GitHub for its identity token: give it the permission id-token: write")
		}
		return nil, errors.New("this needs the CI job's identity token: use -job-token-file or $FLYERBASE_JOB_TOKEN")
	}
	return func(ctx context.Context) (string, error) {
		u, err := url.Parse(from)
		if err != nil {
			return "", errors.New("$ACTIONS_ID_TOKEN_REQUEST_URL is no address")
		}
		q := u.Query()
		q.Set("audience", audience)
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+with)
		var out struct {
			Value string `json:"value"`
		}
		if err := askJSON(client, req, &out); err != nil {
			return "", fmt.Errorf("the job's identity token from GitHub: %w", err)
		}
		return clean(out.Value, "GitHub's answer")
	}, nil
}

// deploySignIn exchanges a CI job's identity token for a deploy token, and again
// before that one runs out.
type deploySignIn struct {
	auth string
	job  func(context.Context) (string, error)
	http *http.Client

	mu     sync.Mutex
	have   string
	renews time.Time
}

func (d *deploySignIn) token(ctx context.Context) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.have != "" && time.Now().Before(d.renews) {
		return d.have, nil
	}
	job, err := d.job(ctx)
	if err != nil {
		return "", err
	}
	form := url.Values{"grant_type": {auth.GrantTokenExchange}, "subject_token": {job},
		"subject_token_type": {auth.TokenTypeJWT}, "requested_token_type": {auth.TokenTypeDeploy}}
	var out auth.Token
	for wait := time.Second / 2; ; wait *= 2 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.auth+"/v1/token", strings.NewReader(form.Encode()))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		err = askJSON(d.http, req, &out)
		if err == nil {
			break
		}
		// An exchange changes nothing, so it may go out again.
		var refused *statusError
		if errors.As(err, &refused) && refused.status < 500 && refused.status != http.StatusTooManyRequests || wait > 10*time.Second {
			return "", fmt.Errorf("a deploy token from the Auth API: %w", withoutToken(err, job))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
	if out.AccessToken == "" {
		return "", errors.New("a deploy token from the Auth API: the answer has none")
	}
	// Good for half its time is enough for any one request.
	d.have, d.renews = out.AccessToken, time.Now().Add(time.Duration(out.ExpiresIn)*time.Second/2)
	return d.have, nil
}

// statusError is an answer other than 200.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string { return e.msg }

// askJSON sends req and reads the answer, or what its error says.
func askJSON(client *http.Client, req *http.Request, out any) error {
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusOK {
		return json.Unmarshal(raw, out)
	}
	var e struct {
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	msg := fmt.Sprintf("%d %s", res.StatusCode, http.StatusText(res.StatusCode))
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		msg = strings.TrimSpace(e.Error + ": " + e.Description)
	}
	return &statusError{res.StatusCode, msg}
}
