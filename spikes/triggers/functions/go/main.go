// A Go event function: a plain HTTP server that receives CloudEvents through
// the CloudEvents SDK. It knows nothing about NATS, Knative or the dispatcher.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	cloudevents "github.com/cloudevents/sdk-go/v2"
	cehttp "github.com/cloudevents/sdk-go/v2/protocol/http"
)

var (
	mu       sync.Mutex
	attempts = map[string]int{}
)

func handle(ctx context.Context, e cloudevents.Event) cloudevents.Result {
	var data struct {
		New map[string]any `json:"new"`
	}
	_ = e.DataAs(&data)
	mode, _ := data.New["mode"].(string)
	if os.Getenv("SINK") == "1" { // dead-letter sink: accept everything
		mode = "ok"
	}
	mu.Lock()
	attempts[e.ID()]++
	n := attempts[e.ID()]
	mu.Unlock()

	status := http.StatusOK
	switch mode {
	case "5xx":
		status = http.StatusInternalServerError
	case "4xx":
		status = http.StatusUnprocessableEntity
	case "flaky":
		if n <= 2 {
			status = http.StatusServiceUnavailable
		}
	case "slow":
		time.Sleep(2 * time.Second)
	}
	line, _ := json.Marshal(map[string]any{
		"fn": "go", "svc": os.Getenv("K_SERVICE"), "id": e.ID(), "type": e.Type(),
		"subject": e.Subject(), "lat_ms": float64(time.Since(e.Time()).Microseconds()) / 1000,
		"status": status, "seen": n,
	})
	log.Println(string(line))
	if status >= 300 {
		return cehttp.NewResult(status, "mode %s", mode)
	}
	return cloudevents.ResultACK
}

func main() {
	log.SetFlags(0)
	c, err := cloudevents.NewClientHTTP()
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(c.StartReceiver(context.Background(), handle))
}
