// A Flyerbase event function in Go: a plain HTTP server that receives
// CloudEvents. Replace handle with your logic. See docs/functions.md.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	cehttp "github.com/cloudevents/sdk-go/v2/protocol/http"
)

// documentData is the data of dev.flyerbase.document.v1.* events.
type documentData struct {
	Old        map[string]any `json:"old,omitempty"`
	New        map[string]any `json:"new,omitempty"`
	UpdateMask []string       `json:"updateMask,omitempty"`
}

// handle runs once per delivery. Delivery is at least once, so make it safe
// to repeat for the same e.ID(). Return nil (2xx) when done, a retryable
// result (5xx) to try again later, or a 4xx to dead-letter the event.
//
// Write back through db: its writes carry e as their cause, and when e is a
// dry run (a rollout mirroring events to a candidate) they are recorded,
// not sent. Before a call that changes something elsewhere, such as a
// payment, ask db.Outside and skip the call if it says true.
func handle(ctx context.Context, e cloudevents.Event, db *Data) cloudevents.Result {
	var data documentData
	if err := e.DataAs(&data); err != nil {
		return cehttp.NewResult(http.StatusBadRequest, "data: %v", err)
	}
	ext := e.Extensions()
	slog.InfoContext(ctx, "event",
		"id", e.ID(), "type", e.Type(), "subject", e.Subject(),
		"by", ext["authid"], "hops", ext["hops"], "dryRun", db.DryRun(), "new", data.New)
	return cloudevents.ResultACK
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)).With(
		"project", os.Getenv("FLYERBASE_PROJECT"), "env", os.Getenv("FLYERBASE_ENV"),
		"function", os.Getenv("FLYERBASE_FUNCTION")))
	port := 8080
	if p, err := strconv.Atoi(os.Getenv("PORT")); err == nil {
		port = p
	}
	// The SDK does not read $PORT itself; Knative sets it.
	c, err := cloudevents.NewClientHTTP(cehttp.WithPort(port))
	if err != nil {
		slog.Error("client", "err", err)
		os.Exit(1)
	}
	if err := c.StartReceiver(context.Background(), receiver(dataFromEnv(), handle)); err != nil {
		slog.Error("receiver", "err", err)
		os.Exit(1)
	}
}
