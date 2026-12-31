// Command batch is a job for the e2e test (hack/e2e.sh). It reads its own run
// from the Data API with its own identity, waits for as long as the run's data
// asks, and ends with the status that it asks for.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	log.SetFlags(0)
	var data struct {
		Sleep string `json:"sleep"`
		Exit  int    `json:"exit"`
	}
	given := os.Getenv("FLYERBASE_RUN_DATA")
	if err := json.Unmarshal([]byte(given), &data); err != nil {
		log.Fatal("data: ", err)
	}
	state, err := ownState()
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("run %s is %s with %s", os.Getenv("FLYERBASE_RUN"), state, given)
	if d, err := time.ParseDuration(data.Sleep); err == nil {
		time.Sleep(d)
	}
	os.Exit(data.Exit)
}

// ownState waits until the Data API says that this run is running.
func ownState() (state string, err error) {
	token, err := os.ReadFile(os.Getenv("FLYERBASE_SA_TOKEN_FILE"))
	if err != nil {
		return "", err
	}
	resp, err := http.PostForm(os.Getenv("AUTH_URL")+"/v1/token", url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
		"subject_token":      {strings.TrimSpace(string(token))},
	})
	if err != nil {
		return "", err
	}
	var access struct {
		Token string `json:"access_token"`
	}
	if err := answer(resp, &access); err != nil {
		return "", fmt.Errorf("sign in: %w", err)
	}
	for range 30 {
		req, err := http.NewRequest(http.MethodGet, os.Getenv("DATA_URL")+"/v1/jobs/"+os.Getenv("FLYERBASE_JOB")+"/runs/"+os.Getenv("FLYERBASE_RUN"), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+access.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", err
		}
		var run struct {
			State string `json:"state"`
		}
		if err := answer(resp, &run); err != nil {
			return "", fmt.Errorf("read the run: %w", err)
		}
		if state = run.State; state == "running" {
			break
		}
		time.Sleep(time.Second)
	}
	return state, nil
}

func answer(resp *http.Response, into any) error {
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, b)
	}
	return json.Unmarshal(b, into)
}
