package natsconn

import (
	"context"
	"errors"
	"log/slog"

	"github.com/nats-io/nats.go"
)

// askTimes is how often AskAgain asks in all.
const askTimes = 5

// AskAgain calls ask, and calls it again if no answer came. A cluster that has
// only just elected its leader can do what it was asked and lose the answer. So
// ask must be safe to repeat, such as creating a stream that may be there. What
// says no is not asked again.
func AskAgain(ctx context.Context, what string, ask func(context.Context) error) error {
	for n := 1; ; n++ {
		err := ask(ctx)
		unanswered := errors.Is(err, context.DeadlineExceeded) || errors.Is(err, nats.ErrTimeout)
		if !unanswered || ctx.Err() != nil || n == askTimes {
			return err
		}
		slog.WarnContext(ctx, "NATS didn't answer, asking again", "what", what, "attempt", n)
	}
}
