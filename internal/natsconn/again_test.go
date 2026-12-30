package natsconn

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/nats-io/nats.go"
)

func TestAskAgain(t *testing.T) {
	refused := errors.New("refused")
	lost := fmt.Errorf("create: %w", context.DeadlineExceeded)
	for name, c := range map[string]struct {
		answers []error // the last one repeats
		want    error
		asked   int
	}{
		"answered":             {[]error{nil}, nil, 1},
		"two answers lost":     {[]error{lost, nats.ErrTimeout, nil}, nil, 3},
		"no":                   {[]error{refused}, refused, 1},
		"no after a lost one":  {[]error{lost, refused}, refused, 2},
		"never an answer":      {[]error{lost}, context.DeadlineExceeded, askTimes},
		"nobody there to hear": {[]error{nats.ErrNoResponders}, nats.ErrNoResponders, 1},
	} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			err := AskAgain(t.Context(), "it", func(context.Context) error {
				asked++
				return c.answers[min(asked, len(c.answers))-1]
			})
			if !errors.Is(err, c.want) || asked != c.asked {
				t.Errorf("%v after %d, want %v after %d", err, asked, c.want, c.asked)
			}
		})
	}
	// Somebody who stops the service isn't kept waiting.
	ctx, cancel := context.WithCancel(t.Context())
	asked := 0
	if err := AskAgain(ctx, "it", func(context.Context) error { asked++; cancel(); return lost }); err == nil || asked != 1 {
		t.Errorf("%v after %d", err, asked)
	}
}
