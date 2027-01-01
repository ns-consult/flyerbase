package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/fnsecrets"
)

// Secrets of a hosted app. The folder's key is also what the AI tools have that work on the
// app, so it can list names and ask, no more: somebody of the app's team says yes in the
// browser before a value is set or deleted.

// cloudPlaces are where a hosted app runs, as -env names them.
var cloudPlaces = map[string]string{"": "", "beta": "beta", "prod": "app", "app": "app"}

type cloudSecrets struct {
	*cloudDeploy
	poll time.Duration
}

func (c *cloudSecrets) call(ctx context.Context, method, at string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.url, "/")+"/api/app/secrets"+at, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		var no struct{ Error string }
		_ = json.Unmarshal(raw, &no)
		return errors.New(onOneLine(cmp.Or(no.Error, "it answers with "+res.Status)))
	}
	return json.Unmarshal(raw, out)
}

func (c *cloudSecrets) list(ctx context.Context, name string) error {
	var got struct {
		App, Beta []string
		Settings  string
	}
	if err := c.call(ctx, http.MethodGet, "", nil, &got); err != nil {
		return err
	}
	found := false
	show := func(place string, names []string) {
		for _, n := range names {
			if name == "" || n == name {
				found = true
				c.say("%-5s %s", place, onOneLine(n))
			}
		}
	}
	show("beta", got.Beta)
	show("app", got.App)
	if name != "" && !found {
		return fmt.Errorf("the app has no secret %s", name)
	}
	if !found {
		c.say("the app has no secrets")
	}
	return nil
}

// ask has somebody of the team say yes to a new value, or to deleting one.
func (c *cloudSecrets) ask(ctx context.Context, name, place string, value []byte) error {
	in := map[string]any{"name": name}
	if place != "" {
		in["in"] = []string{place}
	}
	if value == nil {
		in["delete"] = true
	} else {
		in["value"] = string(value)
	}
	var got struct {
		Code, Check, URL string
		Seconds          int
	}
	if err := c.call(ctx, http.MethodPost, "", in, &got); err != nil {
		return err
	}
	// Somebody is about to open it, so it has to be where the key went.
	if !strings.HasPrefix(got.URL, strings.TrimSuffix(c.url, "/")+"/") || got.Code == "" {
		return errors.New("the answer names no page to confirm this on")
	}
	c.say("Open this page and say yes if it shows the number %s:\n\n  %s\n\nWaiting for it. Nothing is changed before.", onOneLine(got.Check), onOneLine(got.URL))
	ctx, cancel := context.WithTimeout(ctx, time.Duration(min(max(got.Seconds, 60), 3600))*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return errors.New("nobody said yes, so nothing was changed")
		case <-time.After(c.poll):
		}
		var is struct{ State string }
		if err := c.call(ctx, http.MethodGet, "/"+url.PathEscape(got.Code), nil, &is); err != nil {
			if ctx.Err() != nil {
				continue
			}
			return err
		}
		switch is.State {
		case "done":
			if value == nil {
				c.say("%s: deleted", name)
			} else {
				c.say("%s: set. The app's functions start again with it", name)
			}
			return nil
		case "refused":
			return errors.New("the answer was no, so nothing was changed")
		case "gone":
			return errors.New("the page isn't there any more; look at the names with: flyerbase functions secrets get")
		}
	}
}

// run is flyerbase functions secrets for a hosted app. value reads the new one.
func (c *cloudSecrets) run(ctx context.Context, cmd, name, env string, value func() ([]byte, error)) error {
	place, ok := cloudPlaces[env]
	if !ok {
		return fmt.Errorf("-env %s: a hosted app has beta and prod", env)
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := c.signIn(root); err != nil {
		return err
	}
	switch cmd {
	case "get":
		return c.list(ctx, name)
	case "destroy":
		return c.ask(ctx, name, place, nil)
	case "set":
		if err := fnsecrets.CheckName(name); err != nil { // before it asks for the value
			return err
		}
		v, err := value()
		if err != nil {
			return err
		}
		return c.ask(ctx, name, place, v)
	case "access":
		return errors.New("nobody can read a hosted app's secrets back, only set them again")
	}
	return fmt.Errorf("%s isn't there for a hosted app", cmd)
}
