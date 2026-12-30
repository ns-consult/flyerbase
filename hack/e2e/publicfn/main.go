// Command publicfn is a public Function for the e2e test (hack/e2e.sh). It
// says what reached it, after waiting for as long as ?wait= asks. With
// REJECT_EVENTS it rejects every CloudEvent.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	srv := &http.Server{Addr: ":" + os.Getenv("PORT"), ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if os.Getenv("REJECT_EVENTS") != "" && r.Header.Get("Ce-Id") != "" {
				http.Error(w, "no events here", http.StatusUnprocessableEntity)
				return
			}
			sum := sha256.New()
			n, err := io.Copy(sum, r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if d, err := time.ParseDuration(r.URL.Query().Get("wait")); err == nil {
				time.Sleep(d)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"method": r.Method, "uri": r.RequestURI, "bytes": n,
				"sha256": hex.EncodeToString(sum.Sum(nil)), "authorization": r.Header.Get("Authorization"),
				"host": r.Header.Get("X-Forwarded-Host")})
		})}
	log.Fatal(srv.ListenAndServe())
}
