package auth

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"strings"
	"time"
)

// MailConfig is how links reach people: over SMTP, or through a hook that the
// app serves and that sends the mail itself.
type MailConfig struct {
	SMTP *SMTPConfig `json:"smtp,omitempty"`
	// Hook is a URL that gets each link as a LinkMail.
	Hook string `json:"hook,omitempty"`
	// Subject and Text are what the SMTP mail says. {link} and {minutes} stand
	// for the link and how long it is good.
	Subject string `json:"subject,omitempty"`
	Text    string `json:"text,omitempty"`
	// ResetSubject and ResetText are the same for a new password.
	ResetSubject string `json:"resetSubject,omitempty"`
	ResetText    string `json:"resetText,omitempty"`
}

// SMTPConfig is the mail server that the operator brings.
type SMTPConfig struct {
	Addr string `json:"addr"` // host:port
	// TLS is "starttls" (the default), "tls" from the start (port 465), or
	// "none", which is for a server without a sign-in, inside the cluster.
	TLS          string `json:"tls,omitempty"`
	Username     string `json:"username,omitempty"`
	PasswordFile string `json:"passwordFile,omitempty"`
	From         string `json:"from"` // "App <noreply@app.example>"
}

// LinkMail is the body that the hook gets. Kind is signIn or resetPassword.
// The link lets in whoever opens it, so the hook must send it to Email and nowhere else.
type LinkMail struct {
	Kind      string    `json:"kind"`
	Email     string    `json:"email"`
	Link      string    `json:"link"`
	ExpiresAt time.Time `json:"expiresAt"`
}

const (
	defaultLinkSubject = "Your sign-in link"
	defaultLinkText    = "Open this link to sign in. It works once, for {minutes} minutes:\n\n{link}\n\nIf you didn't ask for it, you can ignore this mail.\n"

	defaultResetSubject = "Set a new password"
	defaultResetText    = "Open this link to set a new password. It works once, for {minutes} minutes:\n\n{link}\n\nIf you didn't ask for it, you can ignore this mail. Your password stays as it is.\n"

	// mailTimeout bounds one try to hand a mail over.
	mailTimeout = 15 * time.Second
)

func (c *MailConfig) check() error {
	if (c.SMTP == nil) == (c.Hook == "") {
		return errors.New("mail: set either smtp or hook")
	}
	if c.Hook != "" {
		if u, err := url.Parse(c.Hook); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("mail: hook %q is not an http(s) URL", c.Hook)
		}
		if c.Subject != "" || c.Text != "" || c.ResetSubject != "" || c.ResetText != "" {
			return errors.New("mail: the hook writes the mail, so subjects and texts count for nothing")
		}
		return nil
	}
	for _, t := range []string{c.Text, c.ResetText} {
		if t != "" && !strings.Contains(t, "{link}") {
			return errors.New("mail: a text has no {link}")
		}
	}
	if strings.ContainsAny(c.Subject+c.ResetSubject, "\r\n") {
		return errors.New("mail: subject has a line break")
	}
	s := c.SMTP
	if _, port, err := net.SplitHostPort(s.Addr); err != nil || port == "" {
		return fmt.Errorf("mail: smtp.addr %q is not host:port", s.Addr)
	}
	if _, err := mail.ParseAddress(s.From); err != nil {
		return fmt.Errorf("mail: smtp.from %q: %w", s.From, err)
	}
	if (s.Username == "") != (s.PasswordFile == "") {
		return errors.New("mail: smtp.username and smtp.passwordFile go together")
	}
	switch s.TLS {
	case "", "starttls", "tls":
	case "none":
		if s.Username != "" {
			return errors.New("mail: smtp.tls is none, so the password would travel in the clear")
		}
	default:
		return fmt.Errorf("mail: smtp.tls %q is not starttls, tls or none", s.TLS)
	}
	return nil
}

// Mailer sends links.
type Mailer struct {
	c        MailConfig
	password string
	from     *mail.Address
	client   *http.Client
	// TLS, when set, is used towards the mail server, such as for a CA of
	// one's own.
	TLS *tls.Config
}

// NewMailer reads the password that c names.
func NewMailer(c MailConfig) (*Mailer, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	m := &Mailer{c: c, client: &http.Client{Timeout: mailTimeout}}
	if c.SMTP != nil {
		m.from, _ = mail.ParseAddress(c.SMTP.From)
		if c.SMTP.PasswordFile != "" {
			b, err := os.ReadFile(c.SMTP.PasswordFile)
			if err != nil {
				return nil, fmt.Errorf("mail: %w", err)
			}
			m.password = strings.TrimSpace(string(b))
		}
	}
	return m, nil
}

// Send hands one mail over.
func (m *Mailer) Send(ctx context.Context, l LinkMail) error {
	ctx, cancel := context.WithTimeout(ctx, mailTimeout)
	defer cancel()
	if m.c.Hook != "" {
		return m.callHook(ctx, l)
	}
	return m.smtp(ctx, l)
}

func (m *Mailer) callHook(ctx context.Context, l LinkMail) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.c.Hook, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("mail hook: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("mail hook answered %s", resp.Status)
	}
	return nil
}

func (m *Mailer) smtp(ctx context.Context, l LinkMail) error {
	s := m.c.SMTP
	host, _, _ := net.SplitHostPort(s.Addr)
	conf := &tls.Config{}
	if m.TLS != nil {
		conf = m.TLS.Clone()
	}
	conf.ServerName = host
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if at, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(at)
	}
	if s.TLS == "tls" {
		conn = tls.Client(conn, conf)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	if s.TLS == "" || s.TLS == "starttls" {
		// An error if the server doesn't offer it: never in the clear instead.
		if err := c.StartTLS(conf); err != nil {
			return fmt.Errorf("smtp: STARTTLS: %w", err)
		}
	}
	if s.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.Username, m.password, host)); err != nil {
			return fmt.Errorf("smtp: sign in: %w", err)
		}
	}
	if err := c.Mail(m.from.Address); err != nil {
		return fmt.Errorf("smtp: MAIL: %w", err)
	}
	if err := c.Rcpt(l.Email); err != nil {
		return fmt.Errorf("smtp: RCPT: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp: DATA: %w", err)
	}
	if _, err := w.Write(m.message(l)); err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp: %w", err)
	}
	_ = c.Quit() // the server has it already
	return nil
}

func (m *Mailer) message(l LinkMail) []byte {
	subj, text := cmp.Or(m.c.Subject, defaultLinkSubject), cmp.Or(m.c.Text, defaultLinkText)
	if l.Kind == kindReset {
		subj, text = cmp.Or(m.c.ResetSubject, defaultResetSubject), cmp.Or(m.c.ResetText, defaultResetText)
	}
	minutes := max(int(time.Until(l.ExpiresAt).Round(time.Minute).Minutes()), 1)
	fill := strings.NewReplacer("{link}", l.Link, "{minutes}", fmt.Sprint(minutes))
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	_, domain, _ := strings.Cut(m.from.Address, "@")

	var b bytes.Buffer
	for _, h := range [][2]string{
		{"From", m.from.String()},
		{"To", (&mail.Address{Address: l.Email}).String()},
		{"Subject", mime.QEncoding.Encode("utf-8", fill.Replace(subj))},
		{"Date", time.Now().UTC().Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + "@" + domain + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"},
		{"Content-Type", "text/plain; charset=utf-8"},
		{"Content-Transfer-Encoding", "quoted-printable"},
	} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	_, _ = q.Write([]byte(fill.Replace(text)))
	_ = q.Close()
	return b.Bytes()
}
