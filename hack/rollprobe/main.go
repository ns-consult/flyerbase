// Command rollprobe sends requests to a project env's services without a
// pause until it is told to stop, and fails if one of them wasn't answered.
// hack/upgrade.sh runs it in the cluster, through the Services as other
// programs do, while every service restarts. With -raise it lets requests fail, counts
// for how long, and checks that no acknowledged write is lost (hack/raise.sh).
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/drain"
)

func main() {
	uid := flag.String("uid", "", "user the token in $TOKEN is for, who owns the documents written")
	doc := flag.String("doc", "", "path of a document the user may read")
	object := flag.String("object", "", "path of a stored object the user may read, as bucket/objects/name")
	data := flag.String("data", "http://flyerbase-data:8080", "address of the Data API for -raise")
	raising := flag.Bool("raise", false, "write, read and query; then read every acknowledged write back")
	flag.Parse()
	ctx, stop := drain.Signals()
	p := &probe{token: os.Getenv("TOKEN")}
	run := fmt.Sprintf("roll-%d", time.Now().Unix())
	if *raising {
		lost := (&raise{probe: p, data: *data, uid: *uid, run: run, patience: 30}).watch(ctx)
		stop()
		if lost > 0 {
			os.Exit(1)
		}
		return
	}
	var n int
	loops := map[string]func() error{
		"sign-in keys": func() error { return p.get("http://flyerbase-auth:8080/.well-known/jwks.json") },
		"read":         func() error { return p.get("http://flyerbase-data:8080/v1/documents/" + *doc) },
		"write": func() error {
			n++
			return p.do(http.MethodPost, fmt.Sprintf("http://flyerbase-data:8080/v1/documents/events/%s-%d", run, n),
				fmt.Sprintf(`{"owner": %q, "status": "pending", "title": "Roll %d"}`, *uid, n))
		},
		"flags": func() error {
			return p.do(http.MethodPost, "http://flyerbase-config:8080/ofrep/v1/evaluate/flags", `{"context": {"targetingKey": "roll"}}`)
		},
		"object":   func() error { return p.get("http://flyerbase-storage:8080/v1/buckets/" + *object + "?alt=url") },
		"listen":   func() error { return p.listen(*doc, false) },
		"listener": func() error { return p.listen(*doc, true) },
	}
	var (
		mu     sync.Mutex
		failed int
		all    sync.WaitGroup
	)
	fmt.Println("started")
	for name, once := range loops {
		all.Go(func() {
			var sent, bad int
			var slowest time.Duration
			for ctx.Err() == nil {
				start := time.Now()
				err := once()
				if name != "listener" {
					slowest = max(slowest, time.Since(start))
				}
				if ctx.Err() != nil {
					break // the listener is open when the probe is stopped
				}
				sent++
				if err != nil {
					bad++
					fmt.Printf("%s %s: %v\n", start.UTC().Format(time.StampMilli), name, err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			failed += bad
			fmt.Printf("%s: %d sent, %d failed, slowest %s\n", name, sent, bad, slowest.Round(time.Millisecond))
		})
	}
	<-ctx.Done()
	stop()
	p.stop()
	all.Wait()
	fmt.Printf("result: %d failed\n", failed)
	if failed > 0 {
		os.Exit(1)
	}
}

type probe struct {
	token string
	mu    sync.Mutex
	open  context.CancelFunc
	over  bool
}

// stop ends the open listener, and any later one.
func (p *probe) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	if p.open != nil {
		p.open()
	}
}

func (p *probe) get(url string) error { return p.do(http.MethodGet, url, "") }

func (p *probe) do(method, url, body string) error {
	_, err := p.answer(method, url, body)
	return err
}

func (p *probe) answer(method, url, body string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := p.send(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode >= 300 {
		err = fmt.Errorf("%s: %s", res.Status, b)
	}
	return b, err
}

func (p *probe) send(ctx context.Context, method, url, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader([]byte(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return http.DefaultClient.Do(req)
}

// listen opens a listener on doc and waits for its snapshot. With stay, it
// waits on until the gateway ends the stream, and tells an end that was
// announced from one that was cut off.
func (p *probe) listen(doc string, stay bool) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stay {
		p.mu.Lock()
		p.open = cancel
		if p.over {
			cancel()
		}
		p.mu.Unlock()
	} else {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, 20*time.Second)
		defer stop()
	}
	res, err := p.send(ctx, http.MethodGet, "http://flyerbase-realtime:8080/v1/listen?doc="+doc, "")
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%s: %s", res.Status, b)
	}
	last := "nothing"
	lines := bufio.NewScanner(res.Body)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		kind, ok := strings.CutPrefix(lines.Text(), "event: ")
		if !ok {
			continue
		}
		last = kind
		if kind == "snapshot" && !stay {
			return nil
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("cut off after %s: %w", last, err)
	}
	if last != "expired" {
		return errors.New("the stream ended after " + last)
	}
	return nil
}
