package main

import (
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/messaging"
)

// pusher sends people's alerts, once there is a key for it. The key's file may come while
// the desk runs, as an optional Secret's does, so the desk looks for it until it has it. It
// never takes another one after that: each browser takes alerts for one key only.
type pusher struct {
	file, subject string

	mu   sync.Mutex
	push *messaging.WebPushProvider
	said string // what was wrong with the file when that was last logged
}

func (p *pusher) provider() *messaging.WebPushProvider {
	if p.file == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.push != nil {
		return p.push
	}
	raw, err := os.ReadFile(p.file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		key, perr := messaging.ParseVAPIDKey(string(raw))
		if err = perr; err == nil {
			// A push service answers itself. One that sends the desk elsewhere isn't followed.
			p.push = &messaging.WebPushProvider{Key: key, Subject: p.subject, Client: &http.Client{Timeout: 30 * time.Second,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
			slog.Info("alerts go out from now on")
			return p.push
		}
	}
	if err.Error() != p.said {
		p.said = err.Error()
		slog.Warn("no alerts: the key for them can't be read", "file", p.file, "err", err)
	}
	return nil
}

// sender is what the desk sends alerts with, or nil without a key.
func (p *pusher) sender() desk.AlertSender {
	if push := p.provider(); push != nil {
		return push
	}
	return nil
}

// publicKey is what the pages turn alerts on with, or "" without a key.
func (p *pusher) publicKey() string {
	if push := p.provider(); push != nil {
		return push.PublicKey()
	}
	return ""
}

// byKey serves what handler makes for the public key that there is now.
func (p *pusher) byKey(handler func(key string) http.Handler) http.Handler {
	var mu sync.Mutex
	key, h := "", handler("")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := p.publicKey()
		mu.Lock()
		if now != key {
			key, h = now, handler(now)
		}
		serve := h
		mu.Unlock()
		serve.ServeHTTP(w, r)
	})
}
