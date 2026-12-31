// The function of the local stack's test. It says in a document which event it
// got, under the identity that the stack gave it.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func main() {
	http.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		if err := seen(r); err != nil {
			log.Print(err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	log.Print("listening")
	log.Fatal(http.ListenAndServe("127.0.0.1:"+os.Getenv("PORT"), nil)) //nolint:gosec // a test's
}

func seen(r *http.Request) error {
	name := os.Getenv("FLYERBASE_FUNCTION")
	subject := r.Header.Get("Ce-Subject")
	id := name + "-" + subject[strings.LastIndex(subject, "/")+1:]
	if name == "send-email" {
		var task struct {
			To string `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
			return err
		}
		id = name + "-" + task.To
	}
	token, err := token()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"by": name, "event": r.Header.Get("Ce-Type")})
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, os.Getenv("FLYERBASE_DATA_URL")+"/v1/documents/seen/"+id, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return do(req, nil)
}

// token is the function's own, as docs/auth-api.md has it.
func token() (string, error) {
	mine, err := os.ReadFile(os.Getenv("FLYERBASE_SA_TOKEN_FILE"))
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type":         {"urn:ietf:params:oauth:grant-type:token-exchange"},
		"subject_token":      {string(mine)},
		"subject_token_type": {"urn:ietf:params:oauth:token-type:jwt"},
	}
	req, err := http.NewRequest(http.MethodPost, os.Getenv("FLYERBASE_AUTH_URL")+"/v1/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		Token string `json:"access_token"`
	}
	err = do(req, &out)
	return out.Token, err
}

func do(req *http.Request, out any) error {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s %s", req.Method, req.URL.Path, resp.Status, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
