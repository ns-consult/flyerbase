// Command pushsink is a fake Web Push service for the e2e test (hack/e2e.sh).
//
// It plays both the push service and the browser: it makes one push
// subscription at start, serves it at GET /subscription, takes pushes at
// POST /push the way a push service does (VAPID header, aes128gcm body),
// decrypts each with the subscription's keys and lists the payloads at
// GET /messages. It also takes Alertmanager's webhook at POST /alerts, and
// lists what came at GET /alerts.
package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/messaging"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	base := flag.String("url", "http://pushsink:8080", "base URL the messaging service reaches this at")
	flag.Parse()

	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		log.Fatal(err)
	}
	var sub messaging.Subscription
	sub.Endpoint = strings.TrimSuffix(*base, "/") + "/push"
	sub.Keys.P256dh = base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(auth)

	var mu sync.Mutex
	got := []json.RawMessage{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /subscription", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sub)
	})
	mux.HandleFunc("POST /push", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "vapid t=") || r.Header.Get("TTL") == "" {
			http.Error(w, "missing VAPID or TTL", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Content-Encoding") != "aes128gcm" {
			http.Error(w, "want aes128gcm", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if err != nil {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		plain, err := messaging.DecryptWebPush(key, auth, body)
		if err != nil || !json.Valid(plain) {
			log.Printf("push: %v", err)
			http.Error(w, "can't decrypt", http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, plain)
		mu.Unlock()
		log.Printf("push: %s", plain)
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("GET /messages", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(got)
	})
	alerts := []json.RawMessage{}
	mux.HandleFunc("POST /alerts", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || !json.Valid(body) {
			http.Error(w, "want JSON", http.StatusBadRequest)
			return
		}
		mu.Lock()
		alerts = append(alerts, body)
		mu.Unlock()
		log.Printf("alerts: %s", body)
	})
	mux.HandleFunc("GET /alerts", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(alerts)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s, endpoint %s", *addr, sub.Endpoint)
	log.Fatal(srv.ListenAndServe())
}
