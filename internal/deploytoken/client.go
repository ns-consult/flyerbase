package deploytoken

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// attempts is how often a Client sends a request that can safely go out again.
const attempts = 6

// Client sends requests to an API that takes deploy tokens.
type Client struct {
	// URL is where the API is, without /v1.
	URL string
	// Token gives a deploy token that is still good for a while.
	Token func(context.Context) (string, error)
	// HTTP sends the requests. It must not follow redirects: the token is for URL.
	HTTP *http.Client
	// Wait is the first pause before a request goes out again. Default half a second.
	Wait time.Duration
}

// remoteError is a refusal by the API that is also an error its client knows.
type remoteError struct {
	msg string
	is  error
}

func (e *remoteError) Error() string { return e.msg }
func (e *remoteError) Unwrap() error { return e.is }

// Call sends one request and reads the answer into out. again says that the API may
// get it twice. A refusal whose code is in is wraps that error.
func (r Client) Call(ctx context.Context, again bool, method, path string, body []byte, out any, is map[string]error) error {
	wait := r.Wait
	if wait == 0 {
		wait = time.Second / 2
	}
	for i := 1; ; i++ {
		status, raw, err := r.send(ctx, method, path, body)
		if err == nil && status == http.StatusOK {
			return json.Unmarshal(raw, out)
		}
		if err == nil {
			err = refusal(method+" "+r.URL+path, status, raw, is)
		}
		// 429 comes from the limits in front of the API, so nothing has happened.
		retry := status == http.StatusTooManyRequests
		if again {
			retry = retry || status == 0 || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
		}
		var noToken *tokenError
		if !retry || i == attempts || ctx.Err() != nil || errors.As(err, &noToken) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait << (i - 1)):
		}
	}
}

// tokenError is a deploy token that couldn't be had.
type tokenError struct{ error }

func (e *tokenError) Unwrap() error { return e.error }

func (r Client) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	token, err := r.Token(ctx)
	if err != nil {
		return 0, nil, &tokenError{err}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(r.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := r.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return 0, nil, err
	}
	return res.StatusCode, raw, nil
}

// refusal is the error for an answer other than 200.
func refusal(request string, status int, raw []byte, known map[string]error) error {
	var e struct{ Error, Message string }
	if json.Unmarshal(raw, &e) != nil || e.Message == "" {
		return fmt.Errorf("%s: %d %s", request, status, http.StatusText(status))
	}
	is := known[e.Error]
	if is == nil {
		return fmt.Errorf("%s: %s", request, e.Message)
	}
	return &remoteError{e.Message, is}
}
