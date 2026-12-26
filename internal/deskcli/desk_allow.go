package deskcli

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// An agent can run where its person has no keyboard, such as in a cloud container (#818).
// flyerbase desk login -link then prints a link instead of asking for the
// person's token. They open it on any device, see which agent asks, and press
// Allow. The page swaps their token for the agent's, as login does, and seals the
// agent's refresh token to a public key in the link. It leaves that at the desk,
// from where this command picks it up. The person's token stays in their
// browser, and the desk can't read what it keeps.

const (
	// allowEvery is how often the command looks whether its person has pressed
	// Allow. A public console lets an address call the desk twice a second.
	allowEvery = 3 * time.Second
	// allowLeast is how long a link has to be good for still, for the command to print
	// it again. After that it makes a new one.
	allowLeast = time.Hour
	// allowInfo names what the keys are for.
	allowInfo = "flyerbase desk sign-in"
)

// asking is a request for a sign-in that waits for its person, as kept beside the
// sign-in file: the same command goes on with it, with the same link, after it was
// stopped or its machine began again.
type asking struct {
	Desk   string    `json:"desk"`
	Auth   string    `json:"auth"`
	Client string    `json:"client"`
	Model  string    `json:"model"`
	Key    []byte    `json:"key"`
	At     time.Time `json:"at"`
}

func (a *asking) private() (*ecdh.PrivateKey, error) { return ecdh.P256().NewPrivateKey(a.Key) }

// allowRequest is what a link says of one agent.
type allowRequest struct {
	client, model string
	// key is its command's public key, an uncompressed point of P-256.
	key []byte
	at  time.Time
}

// id is where the desk keeps the answer.
func (r allowRequest) id() string {
	sum := sha256.Sum256(r.key)
	return hex.EncodeToString(sum[:16])
}

// allowLink is the page where a person allows some agents, at a desk's base URL. What it
// needs stands after the #, which a browser sends to nobody.
func allowLink(base string, rs []allowRequest) string {
	var b strings.Builder
	for i, r := range rs {
		if i > 0 {
			b.WriteByte('&')
		}
		_, _ = fmt.Fprintf(&b, "client=%s&model=%s&key=%s&at=%d", url.QueryEscape(r.client), url.QueryEscape(r.model),
			base64.RawURLEncoding.EncodeToString(r.key), r.at.Unix())
	}
	return base + "/allow/#" + b.String()
}

// readAllowLink reads such a link back.
func readAllowLink(base, link string) ([]allowRequest, error) {
	rest, ok := strings.CutPrefix(link, base+"/allow/#")
	if !ok {
		return nil, fmt.Errorf("-with %q: want a link that this command printed for the same desk, %s/allow/#…", link, base)
	}
	q, err := url.ParseQuery(rest)
	n := len(q["client"])
	if err != nil || n == 0 || len(q["model"]) != n || len(q["key"]) != n || len(q["at"]) != n {
		return nil, errors.New("-with: that link isn't whole")
	}
	rs := make([]allowRequest, n)
	for i := range rs {
		key, err := base64.RawURLEncoding.DecodeString(q["key"][i])
		if err == nil {
			_, err = ecdh.P256().NewPublicKey(key)
		}
		at, err2 := strconv.ParseInt(q["at"][i], 10, 64)
		if err := errors.Join(err, err2); err != nil {
			return nil, fmt.Errorf("-with: that link isn't whole: %w", err)
		}
		rs[i] = allowRequest{client: q["client"][i], model: q["model"][i], key: key, at: time.Unix(at, 0)}
	}
	return rs, nil
}

// allowCode is a few characters that stand for a link, for a person to compare what the
// page shows with what their agent wrote. It covers the agents' names too.
func allowCode(rs []allowRequest) string {
	h := sha256.New()
	for _, r := range rs {
		_, _ = fmt.Fprintf(h, "%s\n%s\n%s\n", r.client, r.model, base64.RawURLEncoding.EncodeToString(r.key))
	}
	s := base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").EncodeToString(h.Sum(nil)[:5])
	return s[:4] + "-" + s[4:]
}

// allowCipher is what both sides make of their own key and the other's.
func allowCipher(shared, page, command []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, shared, slices.Concat(page, command), allowInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// unseal opens what the page sealed to a key: 12 random bytes, then the box.
func unseal(key *ecdh.PrivateKey, s desk.Sealed) ([]byte, error) {
	page, err := base64.RawURLEncoding.DecodeString(s.Key)
	if err != nil {
		return nil, err
	}
	box, err := base64.RawURLEncoding.DecodeString(s.Box)
	if err != nil {
		return nil, err
	}
	pub, err := ecdh.P256().NewPublicKey(page)
	if err != nil {
		return nil, err
	}
	shared, err := key.ECDH(pub)
	if err != nil {
		return nil, err
	}
	c, err := allowCipher(shared, page, key.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	if len(box) < c.NonceSize() {
		return nil, errors.New("the box is too short")
	}
	return c.Open(nil, box[:c.NonceSize()], box[c.NonceSize():], nil)
}

// errTakenAlready says that the command that made a link isn't the one that got what its
// person allowed, or that it stopped before it had saved it.
var errTakenAlready = errors.New("this link's sign-in was picked up already, but not by this command")

// askingPath is where the request for the sign-in at path is kept.
func askingPath(path string) string { return path + ".asking" }

// request is the one that waits for this very sign-in already, or a new one.
func (d *deskCLI) request(path string, want asking) (*asking, error) {
	now := d.now()
	if b, err := os.ReadFile(askingPath(path)); err == nil {
		var a asking
		if json.Unmarshal(b, &a) == nil && a.Desk == want.Desk && a.Auth == want.Auth && a.Client == want.Client && a.Model == want.Model &&
			!a.At.After(now) && now.Sub(a.At) < desk.AllowFor-allowLeast {
			if _, err := a.private(); err == nil {
				return &a, nil
			}
		}
	}
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	want.Key, want.At = key.Bytes(), now.Truncate(time.Second)
	b, err := json.Marshal(want)
	if err != nil {
		return nil, err
	}
	return &want, writePrivate(askingPath(path), b)
}

// allowed prints the link and waits until the agent's person has pressed Allow there. It
// returns the agent's refresh token.
func (d *deskCLI) allowed(path string, want asking, with string, wait time.Duration) (string, error) {
	base := strings.TrimSuffix(want.Desk, "/mcp")
	var rs []allowRequest
	if with != "" {
		others, err := readAllowLink(base, with)
		if err != nil {
			return "", err
		}
		rs = slices.DeleteFunc(others, func(r allowRequest) bool { return r.client == want.Client })
	}
	a, err := d.request(path, want)
	if err != nil {
		return "", err
	}
	key, err := a.private()
	if err != nil {
		return "", err
	}
	mine := allowRequest{client: a.Client, model: a.Model, key: key.PublicKey().Bytes(), at: a.At}
	rs = append(rs, mine)
	names := make([]string, len(rs))
	for i, r := range rs {
		names[i] = r.client
	}
	until := a.At.Add(desk.AllowFor)
	if _, err := fmt.Fprintf(d.stdout, "Give your person this link, and the code beside it. The page shows the same code, and\nthey press Allow there once, on any device:\n\n%s\nCode: %s\n\nThat signs in %s. The link works until %s.\n",
		allowLink(base, rs), allowCode(rs), strings.Join(names, " and "), until.Local().Format("Mon 2 Jan 15:04 MST")); err != nil {
		return "", err
	}
	ctx, stop := d.interrupted()
	defer stop()
	end := d.now().Add(wait)
	for {
		s, err := d.pickUp(ctx, base, mine.id())
		if err != nil {
			return "", err
		}
		if s != nil {
			t, err := unseal(key, *s)
			if err != nil {
				return "", fmt.Errorf("what the page left at the desk isn't for this link: %w; remove %s and run this again for a new one", err, askingPath(path))
			}
			return string(t), nil
		}
		if !d.now().Before(end) {
			return "", fmt.Errorf("%w: nobody has pressed Allow. Run the same command again to go on waiting, with the same link", errNoAnswer)
		}
		if err := d.sleep(ctx, allowEvery); err != nil {
			return "", err
		}
	}
}

// pickUp asks the desk for the sign-in with this id, which is nil while nobody has allowed
// it. A desk that doesn't answer, as while it starts again, is asked again.
func (d *deskCLI) pickUp(ctx context.Context, base, id string) (*desk.Sealed, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+desk.AllowedPath+id, nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Transport: d.transport, CheckRedirect: noRedirects}).Do(req)
	if err != nil {
		return nil, nil //nolint:nilerr,nilnil // it is asked again
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var s desk.Sealed
	switch {
	case resp.StatusCode == http.StatusGone:
		return nil, errTakenAlready
	case err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(b, &s) != nil || s.Key == "":
		return nil, nil //nolint:nilerr,nilnil // it is asked again
	}
	return &s, nil
}
