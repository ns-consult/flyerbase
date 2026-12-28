package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

const messagesUsage = `usage: flyerbase messages send [flags] -to-user <uid> | -to-topic <topic> | -to-device <id>
       flyerbase messages show [flags] <id>

  send    send a push message and print its id. It needs one of the three -to-
          flags, and a title, a body or both
  show    print what became of a message: whether it is finished, how many
          devices got it, and for each of the others its id, a tab and why not

These ask the Messaging API as whoever the token belongs to, so the rules decide
(docs/messaging.md#from-a-terminal), as in
  flyerbase messages send -to-user alice -title "Hello" -body "It works" -wait

flags of send:
  -to-user UID      send it to every device of this user
  -to-topic TOPIC   send it to every device in this topic
  -to-device ID     send it to the device with this id
  -title TEXT       the message's title
  -body TEXT        its text
  -wait             stay until the message is finished, and print what show does.
                    It is an error if a device didn't get it
  -timeout TIME     with -wait: how long the command may take, such as 10s
                    (default 1m, a minute)

flags of both:
  -json             print one JSON object: id, finished, devices, delivered and
                    failed, without what isn't known
  -url URL          the Messaging API (default $FLYERBASE_MESSAGING_URL, else
                    http://localhost:8080)
  -token-file FILE  the file with your token (default: the token in
                    $FLYERBASE_TOKEN; without one you aren't signed in)
  -refresh-token-file FILE   the file with your refresh token instead: the command
                    gets its tokens with it, and writes a new refresh token to
                    the file
  -auth-url URL     the Auth API that gives them (default $FLYERBASE_AUTH_URL)`

var errMessagesUsage = errors.New("missing or wrong arguments")

// messagesFlagsOfSend are the flags that show doesn't take.
var messagesFlagsOfSend = []string{"to-user", "to-topic", "to-device", "title", "body", "wait", "timeout"}

const (
	// messagesTime is how long a command may take.
	messagesTime = time.Minute
	// A look that gets no answer is given up after messagesLook.
	messagesLook = 10 * time.Second
	// Nobody is at an address that takes longer than messagesDial to reach.
	messagesDial = 10 * time.Second
	// How long send waits before it looks again: a little at first.
	messagesFirstPause = 100 * time.Millisecond
	messagesMostPause  = 900 * time.Millisecond
)

// messageAsked is what send sends, as the API has it.
type messageAsked struct {
	UID          string `json:"uid,omitempty"`
	Topic        string `json:"topic,omitempty"`
	TokenID      string `json:"tokenId,omitempty"`
	Notification struct {
		Title string `json:"title,omitempty"`
		Body  string `json:"body,omitempty"`
	} `json:"notification"`
}

// messagesCmd sends push messages through the Messaging API, and says what
// became of them.
func messagesCmd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("messages", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, messagesUsage) }
	var m messageAsked
	var to []string // the -to- flags that were given
	target := func(name string, value *string) {
		fs.Func(name, "", func(s string) error {
			if s == "" {
				return errors.New("it is empty")
			}
			to, *value = append(to, "-"+name), s
			return nil
		})
	}
	target("to-user", &m.UID)
	target("to-topic", &m.Topic)
	target("to-device", &m.TokenID)
	fs.StringVar(&m.Notification.Title, "title", "", "")
	fs.StringVar(&m.Notification.Body, "body", "", "")
	wait := fs.Bool("wait", false, "")
	timeout := messagesTime
	fs.Func("timeout", "", func(s string) (err error) {
		if timeout, err = time.ParseDuration(s); err != nil || timeout <= 0 {
			return errors.New("want a time that is longer than nothing, such as 10s")
		}
		return nil
	})
	asJSON := fs.Bool("json", false, "")
	addr := fs.String("url", envOr("FLYERBASE_MESSAGING_URL", "http://localhost:8080"), "")
	tokenFile := fs.String("token-file", "", "")
	refreshFile := fs.String("refresh-token-file", "", "")
	authAddr := fs.String("auth-url", os.Getenv("FLYERBASE_AUTH_URL"), "")
	var pos []string
	for {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return nil
		} else if err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if len(pos) == 0 || pos[0] != "send" && pos[0] != "show" {
		fs.Usage()
		if len(pos) > 0 {
			return fmt.Errorf("%w: there is no command %q", errMessagesUsage, pos[0])
		}
		return errMessagesUsage
	}
	if pos[0] == "show" {
		for _, name := range messagesFlagsOfSend {
			if given[name] {
				return fmt.Errorf("-%s is for send, and show doesn't take it", name)
			}
		}
		if len(pos) != 2 || pos[1] == "" {
			return fmt.Errorf("show takes the id of one message, and there are %d", max(0, len(pos)-1))
		}
	} else if err := messagesSendArgs(pos[1:], to, m, given["timeout"] && !*wait); err != nil {
		return err
	}

	// An address that swallows everything is given up long before the command's
	// own time is over: nothing was sent then, and the error can say so.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: messagesDial, KeepAlive: 30 * time.Second}).DialContext
	defer transport.CloseIdleConnections()
	c := messagesClient{out: stdout, asJSON: *asJSON, http: &http.Client{
		Transport: transport,
		// The token is for the address that it was given for, not for where
		// that one points to.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var err error
	if c.base, err = apiAddress("Messaging API", *addr); err != nil {
		return err
	}
	switch {
	case given["refresh-token-file"] && given["token-file"]:
		return errors.New("-refresh-token-file and -token-file don't go together: give one of them")
	case given["refresh-token-file"]:
		c.signIn, err = newDataSignIn(*refreshFile, *authAddr, given["auth-url"])
	case given["auth-url"]:
		return errors.New("-auth-url goes with -refresh-token-file only")
	case given["token-file"]:
		c.token, err = apiToken(tokenFile)
	default:
		c.token, err = apiToken(nil)
	}
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("the time is over, after %s", timeout))
	defer cancel()
	if pos[0] == "show" {
		err = c.show(ctx, pos[1])
	} else {
		err = c.send(ctx, m, *wait)
	}
	if err != nil {
		return errors.New(onOneLine(c.hide(err.Error())))
	}
	return nil
}

// messagesSendArgs refuses what send can't mean.
func messagesSendArgs(more, to []string, m messageAsked, idle bool) error {
	n := m.Notification
	switch {
	case len(more) > 0:
		return fmt.Errorf("send doesn't take %q. A text with a space in it goes in quotes, behind -title or -body", more[0])
	case len(to) == 0:
		return errors.New("say who gets the message, with -to-user, -to-topic or -to-device")
	case len(to) > 1:
		return fmt.Errorf("a message goes to one of -to-user, -to-topic and -to-device, once, and there are %s", strings.Join(to, " and "))
	case n.Title == "" && n.Body == "":
		return errors.New("a message needs a -title, a -body or both")
	case idle:
		return errors.New("-timeout goes with -wait only")
	}
	for name, text := range map[string]string{to[0]: m.UID + m.Topic + m.TokenID, "-title": n.Title, "-body": n.Body} {
		if !utf8.ValidString(text) {
			return fmt.Errorf("%s isn't UTF-8, and would arrive as something else", name)
		}
	}
	return nil
}

// messagesClient asks a Messaging API.
type messagesClient struct {
	base    *url.URL
	token   string
	signIn  *dataSignIn  // where the tokens come from instead
	session *dataSession // while send waits
	http    *http.Client
	out     io.Writer
	asJSON  bool
}

// hide takes the tokens out of a text.
func (c *messagesClient) hide(text string) string {
	if c.signIn != nil {
		return c.signIn.hide(text)
	}
	return withoutTokens(text, []string{c.token})
}

// messagesRefused is an answer that isn't the one that was asked for.
type messagesRefused struct {
	status int
	words  string
}

func (e *messagesRefused) Error() string { return e.words }

// errNotWhole is an answer that broke off or isn't the API's.
var errNotWhole = errors.New("the answer isn't a whole one of the Messaging API. Is that its address?")

// ask sends one request and reads the answer into v. sent is whether the API can have
// got it.
func (c *messagesClient) ask(ctx context.Context, token, method string, body, v any, path ...string) (sent bool, err error) {
	// JoinPath takes escaped parts.
	for i := range path {
		path[i] = url.PathEscape(path[i])
	}
	var raw []byte
	if body != nil {
		if raw, err = json.Marshal(body); err != nil {
			return false, err
		}
	}
	var wrote atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	req, err := http.NewRequestWithContext(traced, method, c.base.JoinPath(append([]string{"v1", "messaging", "messages"}, path...)...).String(), bytes.NewReader(raw))
	if err != nil {
		return false, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if e := (*url.Error)(nil); errors.As(err, &e) {
			err = e.Err
		}
		return wrote.Load(), fmt.Errorf("no answer from the Messaging API at %s: %w", c.base.Redacted(), messagesCause(ctx, err))
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		e := &messagesRefused{res.StatusCode, fmt.Sprintf("the Messaging API at %s answered %d %s", c.base.Redacted(), res.StatusCode, http.StatusText(res.StatusCode))}
		var said struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &said) == nil && said.Error != "" {
			e.words += ": " + said.Error
		}
		return true, e
	}
	if err != nil {
		return true, fmt.Errorf("%w: %w", errNotWhole, messagesCause(ctx, err))
	}
	if json.Unmarshal(b, v) != nil {
		return true, errNotWhole
	}
	return true, nil
}

// messagesCause is why ctx ended, if it did, and else err.
func messagesCause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

// messageState is what is known of a message.
type messageState struct {
	ID        string           `json:"id"`
	Finished  *bool            `json:"finished,omitempty"`
	Devices   *int             `json:"devices,omitempty"`
	Delivered *int             `json:"delivered,omitempty"`
	Failed    *[]messageFailed `json:"failed,omitempty"`
}

// messageFailed is a device that didn't get it.
type messageFailed struct {
	Device string `json:"device"`
	Error  string `json:"error"`
}

// look asks what became of the message.
func (c *messagesClient) look(ctx context.Context, token, id string) (*messageState, error) {
	var said struct {
		Finished *bool `json:"finished"`
		Receipts *[]struct {
			TokenID string `json:"tokenId"`
			Error   string `json:"error"`
		} `json:"receipts"`
	}
	if _, err := c.ask(ctx, token, http.MethodGet, nil, &said, id, "receipts"); err != nil {
		return nil, err
	}
	if said.Receipts == nil {
		return nil, errNotWhole
	}
	// A device can have several receipts, and has the message if one says so.
	why, devices := map[string]string{}, []string{}
	for _, r := range *said.Receipts {
		if was, ok := why[r.TokenID]; !ok {
			devices = append(devices, r.TokenID)
		} else if was == "" {
			continue
		}
		why[r.TokenID] = r.Error
	}
	n, failed := len(devices), []messageFailed{}
	for _, d := range devices {
		if why[d] != "" {
			failed = append(failed, messageFailed{c.hide(d), c.hide(why[d])})
		}
	}
	got := n - len(failed)
	return &messageState{ID: c.hide(id), Finished: said.Finished, Devices: &n, Delivered: &got, Failed: &failed}, nil
}

// print prints a state, as JSON or in words.
func (c *messagesClient) print(s *messageState) error {
	if c.asJSON {
		var line strings.Builder
		enc := json.NewEncoder(&line)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(s); err != nil {
			return err
		}
		_, err := io.WriteString(c.out, spelled(line.String(), "\n"))
		return err
	}
	begin, end := "unknown whether it is finished: ", " so far"
	if s.Finished != nil && *s.Finished {
		begin, end = "finished: ", ""
	} else if s.Finished != nil {
		begin = "not finished: "
	}
	text := fmt.Sprintf("%s%d of %d devices got it%s\n", begin, *s.Delivered, *s.Devices, end)
	if end == "" && *s.Devices == 0 {
		text = "finished: there was nobody to send it to\n"
	}
	for _, f := range *s.Failed {
		text += onOneLine(f.Device) + "\t" + onOneLine(f.Error) + "\n"
	}
	_, err := io.WriteString(c.out, text)
	return err
}

// first is the token that a command begins with.
func (c *messagesClient) first(ctx context.Context) (dataToken, error) {
	if c.signIn == nil {
		return dataToken{text: c.token}, nil
	}
	t, err := c.signIn.token(ctx)
	if err != nil {
		err = messagesCause(ctx, err)
	}
	return t, err
}

func (c *messagesClient) show(ctx context.Context, id string) error {
	none := fmt.Errorf("there is no message with the id %q", id)
	if id == "." || id == ".." {
		return none // as a part of an address it would lead elsewhere
	}
	t, err := c.first(ctx)
	if err != nil {
		return err
	}
	s, err := c.look(ctx, t.text, id)
	if err != nil {
		return err
	}
	if s.Finished == nil && *s.Devices == 0 {
		return none
	}
	return c.print(s)
}

func (c *messagesClient) send(ctx context.Context, m messageAsked, wait bool) error {
	t, err := c.first(ctx)
	if err != nil {
		return fmt.Errorf("the message wasn't sent: %w", err)
	}
	var said struct {
		ID string `json:"id"`
	}
	reached, err := c.ask(ctx, t.text, http.MethodPost, m, &said)
	if err == nil && said.ID == "" {
		err = errNotWhole
	}
	if refused := (*messagesRefused)(nil); err != nil && (!reached || errors.As(err, &refused) && refused.status >= 400 && refused.status < 500) {
		return fmt.Errorf("the message wasn't sent: %w", err)
	} else if err != nil {
		return fmt.Errorf("the message may have been sent: %w", err)
	}
	last := &messageState{ID: c.hide(said.ID)}
	if !c.asJSON {
		_, err = fmt.Fprintln(c.out, onOneLine(last.ID))
	}
	if wait && err == nil {
		var s *messageState
		if s, err = c.wait(ctx, t, said.ID); s != nil {
			last = s
		}
		if last.Failed != nil && len(*last.Failed) > 0 && err == nil {
			err = fmt.Errorf("%d of %d devices didn't get it", len(*last.Failed), *last.Devices)
		}
	}
	if c.asJSON || last.Devices != nil {
		if printed := c.print(last); printed != nil {
			err = cmp.Or(err, printed)
		}
	}
	if err != nil {
		return fmt.Errorf("the message %s was sent, but %w", last.ID, err)
	}
	return nil
}

// wait looks again and again until the message is finished. With an error it gives
// what it saw last, if it saw anything.
func (c *messagesClient) wait(ctx context.Context, first dataToken, id string) (last *messageState, err error) {
	if c.signIn != nil {
		c.session = newDataSession(c.signIn, first)
		renewing, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.session.run(renewing)
		}()
		// An answer that is under way can have the only good refresh token.
		defer func() { stop(); <-done }()
	}
	var trouble error // of the last look
	over := func() error {
		err := fmt.Errorf("it isn't finished: %w", context.Cause(ctx))
		if trouble != nil {
			err = fmt.Errorf("%w. The last answer: %w", err, trouble)
		}
		return err
	}
	renewed := ""
	for pause := messagesFirstPause; ; pause = min(pause*3/2, messagesMostPause) {
		token, err := c.good(ctx, first.text)
		if ctx.Err() != nil {
			return last, over()
		}
		if err != nil {
			return last, err
		}
		looking, stop := context.WithTimeoutCause(ctx, messagesLook, fmt.Errorf("nothing came for %s", messagesLook))
		s, err := c.look(looking, token, id)
		stop()
		refused := (*messagesRefused)(nil)
		switch {
		case err == nil:
			last, trouble, renewed = s, nil, ""
			if s.Finished != nil && *s.Finished {
				return last, nil
			}
		case ctx.Err() != nil:
			return last, over()
		case errors.As(err, &refused) && refused.status == http.StatusUnauthorized && c.session != nil && renewed != token:
			// Once with another token, and at once.
			if _, none := c.session.another(ctx, token); ctx.Err() != nil {
				return last, over()
			} else if none != nil {
				return last, fmt.Errorf("%w, and there is no other token: %w", err, none)
			}
			if renewed, err = c.good(ctx, first.text); err != nil {
				return last, messagesCause(ctx, err)
			}
			pause = messagesFirstPause
		case refused != nil && refused.status != http.StatusTooManyRequests && refused.status < 500:
			return last, fmt.Errorf("nobody can say what became of it: %w", err)
		default:
			trouble = err
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return last, over()
		}
	}
}

// good is a token for the next look. One that hasn't run out is good also if there
// won't be another one.
func (c *messagesClient) good(ctx context.Context, first string) (string, error) {
	if c.session == nil {
		return first, nil
	}
	token, err := c.session.good(ctx)
	if err != nil {
		c.session.mu.Lock()
		defer c.session.mu.Unlock()
		if !c.session.now.over() {
			return c.session.now.text, nil
		}
	}
	return token, err
}
