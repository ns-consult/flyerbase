// Command loadgen commits document events to the commit log with the real
// internal/commitlog writer, so both trigger paths read exactly what the Data
// API would append.
//
//	loadgen -n 200 -rate 50 -mode ok
//	loadgen -n 1 -mode 5xx            # function always fails -> retries -> DLQ
//	loadgen -n 1 -mode 4xx            # rejected -> DLQ without retries
//	loadgen -n 1 -mode flaky          # fails twice, then succeeds
//	loadgen -n 1 -comments            # also writes posts/{id}/comments/{cid}
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

func main() {
	url := flag.String("nats", "nats://nats.nats-io:4222", "NATS URL")
	n := flag.Int("n", 10, "events to commit")
	rate := flag.Float64("rate", 20, "events per second")
	mode := flag.String("mode", "ok", "behaviour the functions apply: ok, 5xx, 4xx, flaky, slow")
	comments := flag.Bool("comments", false, "also write a comment under each post (must not match posts/{id})")
	prefix := flag.String("prefix", fmt.Sprintf("p%d", time.Now().Unix()), "document id prefix")
	replicas := flag.Int("replicas", 3, "commit log replicas")
	flag.Parse()

	nc, err := nats.Connect(*url, nats.MaxReconnects(-1))
	if err != nil {
		log.Fatal(err)
	}
	defer nc.Drain()
	js, _ := jetstream.New(nc)
	l := &commitlog.Log{JS: js, Scope: subject.Scope{Project: "acme", Env: "prod", Database: "default"}}
	ctx := context.Background()
	if err := l.Ensure(ctx, *replicas); err != nil {
		log.Fatal(err)
	}
	origin := event.Origin{Source: "//flyerbase/projects/acme/envs/prod/databases/default",
		AuthType: event.AuthUser, AuthID: "alice"}

	tick := time.NewTicker(time.Duration(float64(time.Second) / *rate))
	defer tick.Stop()
	for i := range *n {
		<-tick.C
		id := fmt.Sprintf("%s-%d", *prefix, i)
		path := "posts/" + id
		ev, err := event.New(event.DocumentCreated, "documents/"+path, origin,
			event.DocumentData{New: map[string]any{"title": "hello", "mode": *mode}})
		if err != nil {
			log.Fatal(err)
		}
		ev.PartitionKey = path
		seq, err := l.Append(ctx, path, 0, ev)
		if err != nil {
			log.Fatal(err)
		}
		if *comments {
			cpath := path + "/comments/c1"
			cev, _ := event.New(event.DocumentCreated, "documents/"+cpath, origin,
				event.DocumentData{New: map[string]any{"text": "first", "mode": *mode}})
			if _, err := l.Append(ctx, cpath, 0, cev); err != nil {
				log.Fatal(err)
			}
		}
		if *n <= 5 {
			log.Printf("committed %s id=%s seq=%d", path, ev.ID, seq)
		}
	}
	log.Printf("committed %d events", *n)
}
