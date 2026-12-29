package statebackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
)

// JetStream's snapshot protocol, which nats.go has no calls for. The server
// sends a stream as a compressed archive in chunks, with its messages at their
// sequences and its consumers where they stand, and takes it back the same way.

const (
	apiTimeout = 10 * time.Second
	chunkSize  = 128 << 10
	// The server gives up on a snapshot whose reader doesn't take a chunk for
	// 5 s, and sends no more than this ahead.
	windowSize = 8 << 20
)

type apiError struct {
	Code        int    `json:"code"`
	Description string `json:"description"`
}

type apiResponse struct {
	Error *apiError `json:"error"`
	// Raw, so that what this program doesn't know of comes back too.
	Config         json.RawMessage `json:"config"`
	State          json.RawMessage `json:"state"`
	DeliverSubject string          `json:"deliver_subject"`
}

func (r *apiResponse) read(b []byte) error {
	if err := json.Unmarshal(b, r); err != nil {
		return err
	}
	if r.Error != nil {
		return fmt.Errorf("%s (%d)", r.Error.Description, r.Error.Code)
	}
	return nil
}

func call(ctx context.Context, nc *nats.Conn, subj string, req any) (apiResponse, error) {
	var res apiResponse
	b, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	m, err := nc.RequestWithContext(ctx, subj, b)
	if err != nil {
		return res, err
	}
	return res, res.read(m.Data)
}

// snapshot passes the stream's archive to write, chunk by chunk, and returns
// its config and state.
func snapshot(ctx context.Context, nc *nats.Conn, stream string, write func([]byte) error) (config, state json.RawMessage, err error) {
	sub, err := nc.SubscribeSync(nc.NewInbox())
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err := sub.SetPendingLimits(-1, 4*windowSize); err != nil {
		return nil, nil, err
	}
	res, err := call(ctx, nc, "$JS.API.STREAM.SNAPSHOT."+stream, map[string]any{
		"deliver_subject": sub.Subject, "chunk_size": chunkSize, "window_size": windowSize, "jsck": true})
	if err != nil {
		return nil, nil, err
	}
	next := 1
	for {
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		m, err := sub.NextMsgWithContext(mctx)
		cancel()
		if err != nil {
			return nil, nil, fmt.Errorf("wait for chunk %d: %w", next, err)
		}
		if len(m.Data) == 0 {
			// The end. Anything but 204 is the reason why there isn't more.
			if s := m.Header.Get("Status"); s != "" && s != "204" {
				return nil, nil, fmt.Errorf("the server stopped: %s %s", s, m.Header.Get("Description"))
			}
			break
		}
		// Every chunk but a last, shorter one is numbered.
		if m.Reply != "" {
			if i := strings.LastIndexByte(m.Reply, '.'); m.Reply[i+1:] != strconv.Itoa(next) {
				return nil, nil, fmt.Errorf("chunk %s came, want %d", m.Reply[i+1:], next)
			}
			next++
		}
		if err := write(m.Data); err != nil {
			return nil, nil, err
		}
		if m.Reply != "" {
			if err := m.Respond(nil); err != nil {
				return nil, nil, err
			}
		}
	}
	if n, err := sub.Dropped(); err != nil || n > 0 {
		return nil, nil, fmt.Errorf("%d chunks were dropped: %w", n, errors.Join(err, nats.ErrSlowConsumer))
	}
	return res.Config, res.State, nil
}

// restore makes a stream from its archive, which read returns piece by piece,
// and nothing at its end. The stream must not exist.
func restore(ctx context.Context, nc *nats.Conn, stream string, config, state json.RawMessage, read func() ([]byte, error)) error {
	res, err := call(ctx, nc, "$JS.API.STREAM.RESTORE."+stream, map[string]any{"config": config, "state": state})
	if err != nil {
		return err
	}
	send := func(chunk []byte, wait time.Duration) (*nats.Msg, error) {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		for {
			m, err := nc.RequestWithContext(ctx, res.DeliverSubject, chunk)
			// In a cluster it takes a moment until every server knows who takes
			// the chunks. This one reached nobody, so it can go again.
			if !errors.Is(err, nats.ErrNoResponders) {
				return m, err
			}
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	for {
		b, err := read()
		if err != nil {
			return err
		}
		if len(b) == 0 {
			break
		}
		for len(b) > 0 {
			n := min(len(b), chunkSize)
			m, err := send(b[:n], apiTimeout)
			if err != nil {
				return err
			}
			// An answer with something in it says what is wrong.
			if len(m.Data) > 0 {
				var r apiResponse
				if err := r.read(m.Data); err != nil {
					return err
				}
			}
			b = b[n:]
		}
	}
	m, err := send(nil, 2*time.Minute)
	if err != nil {
		return err
	}
	var done apiResponse
	return done.read(m.Data)
}
