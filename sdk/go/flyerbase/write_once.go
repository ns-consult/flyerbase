package flyerbase

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrUnknownOutcome is returned when a write was sent but its outcome stayed
// unknown after retries, when the context ended, or after the retry window.
var ErrUnknownOutcome = errors.New("flyerbase: write outcome unknown")

const (
	idempotencyKeyHeader = "Idempotency-Key"
	writeMaxAttempts     = 3
	writeRetryBudget     = 90 * time.Second
)

var writeRetryDelays = [...]time.Duration{
	100 * time.Millisecond,
	250 * time.Millisecond,
}

// IdempotencyKey supplies the key sent in Idempotency-Key for a write.
// The key must be 1 to 100 ASCII characters from A-Z, a-z, 0-9, '.', '_', ':' and '-'.
func IdempotencyKey(key string) WriteOption {
	return func(h http.Header) { h.Set(idempotencyKeyHeader, key) }
}

func isValidIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > 100 {
		return false
	}
	for i := range len(key) {
		b := key[i]
		ok := ('A' <= b && b <= 'Z') ||
			('a' <= b && b <= 'z') ||
			('0' <= b && b <= '9') ||
			b == '.' || b == '_' || b == ':' || b == '-'
		if !ok {
			return false
		}
	}
	return true
}

func newIdempotencyKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("flyerbase: generate idempotency key: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func isUnknownOutcome(status int, raw []byte) bool {
	if status != http.StatusGatewayTimeout {
		return false
	}
	var body struct {
		Outcome string `json:"outcome"`
	}
	return json.Unmarshal(raw, &body) == nil && body.Outcome == "unknown"
}

// doWrite sends an idempotent write request, retrying up to twice with the same
// key, body and headers when a connection breaks or the API answers 504 with
// {"outcome":"unknown"}.
func (c *Client) doWrite(ctx context.Context, method, path string, body any, hdr http.Header, out any) error {
	reqHeaders := http.Header{}
	for k, v := range hdr {
		reqHeaders[k] = append([]string(nil), v...)
	}
	if vals, ok := hdr[idempotencyKeyHeader]; ok {
		var key string
		if len(vals) > 0 {
			key = vals[0]
		}
		if !isValidIdempotencyKey(key) {
			return errors.New("flyerbase: invalid idempotency key")
		}
		reqHeaders.Set(idempotencyKeyHeader, key)
	} else {
		key, err := newIdempotencyKey()
		if err != nil {
			return err
		}
		reqHeaders.Set(idempotencyKeyHeader, key)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	var rawBody []byte
	if body != nil {
		var err error
		rawBody, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	var (
		started time.Time
		lastErr error
	)
	for attempt := range writeMaxAttempts {
		var rd io.Reader
		if rawBody != nil {
			rd = bytes.NewReader(rawBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.url+path, rd)
		if err != nil {
			if attempt > 0 {
				return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
			return err
		}
		for k, v := range reqHeaders {
			req.Header[k] = append([]string(nil), v...)
		}
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.token != nil {
			tok, err := c.token(ctx)
			if err != nil {
				if attempt > 0 {
					return fmt.Errorf("%w: token: %w", ErrUnknownOutcome, err)
				}
				return fmt.Errorf("flyerbase: token: %w", err)
			}
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
		}

		if attempt == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			started = time.Now()
		} else {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
			}
			if time.Since(started) > writeRetryBudget {
				return fmt.Errorf("%w: %w", ErrUnknownOutcome, lastErr)
			}
		}

		var retryable bool
		retryable, lastErr = c.sendWriteAttempt(req, out)
		if lastErr == nil {
			return nil
		}
		if !retryable {
			return lastErr
		}
		if attempt == writeMaxAttempts-1 {
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, lastErr)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		delay := writeRetryDelays[attempt]
		if time.Since(started)+delay > writeRetryBudget {
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, lastErr)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, ctx.Err())
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, err)
		}
		if time.Since(started) > writeRetryBudget {
			return fmt.Errorf("%w: %w", ErrUnknownOutcome, lastErr)
		}
	}
	return ErrUnknownOutcome
}

// sendWriteAttempt executes one HTTP write attempt. It reports whether an
// error left the write's outcome unknown and is therefore eligible for retry.
func (c *Client) sendWriteAttempt(req *http.Request, out any) (bool, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return true, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return true, err
	}
	if resp.StatusCode >= 300 {
		apiErr := parseAPIError(resp.StatusCode, raw)
		if isUnknownOutcome(resp.StatusCode, raw) {
			return true, apiErr
		}
		return false, apiErr
	}
	if out == nil || len(raw) == 0 {
		return false, nil
	}
	return false, json.Unmarshal(raw, out)
}
