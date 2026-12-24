package natsconn

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"
)

func userKey(t *testing.T) (pub, seed string) {
	t.Helper()
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, _ = kp.PublicKey()
	s, _ := kp.Seed()
	return pub, string(s)
}

// A server with one account per env, as the environment controller writes it.
func TestConnectReachesOnlyItsOwnAccount(t *testing.T) {
	dir := t.TempDir()
	pubA, seedA := userKey(t)
	pubB, seedB := userKey(t)
	conf := filepath.Join(dir, "nats.conf")
	if err := os.WriteFile(conf, []byte(`
port: -1
jetstream { store_dir: "`+dir+`/js" }
accounts {
  fb-a-dev { jetstream { max_file: 10MB }, users: [{ nkey: `+pubA+` }] }
  fb-b-dev { jetstream { max_file: 10MB }, users: [{ nkey: `+pubB+` }] }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := server.ProcessConfigFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	opts.NoLog, opts.NoSigs = true, true
	s, err := server.NewServer(opts)
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	t.Cleanup(s.Shutdown)
	ctx := context.Background()

	as := func(seed string) jetstream.JetStream {
		t.Setenv(SeedEnv, seed)
		nc, err := Connect(s.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		js, err := jetstream.New(nc)
		if err != nil {
			t.Fatal(err)
		}
		return js
	}
	a, b := as(seedA), as(seedB)
	if _, err := a.CreateStream(ctx, jetstream.StreamConfig{Name: "FB_A_DEV_DB", Subjects: []string{"fb.a.dev.>"}, MaxBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Publish(ctx, "fb.a.dev.x", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stream(ctx, "FB_A_DEV_DB"); err == nil {
		t.Fatal("env b opened env a's stream")
	}
	if _, err := b.Publish(ctx, "fb.a.dev.x", []byte("forged")); err == nil {
		t.Fatal("env b published to env a's stream")
	}
	if _, err := b.CreateStream(ctx, jetstream.StreamConfig{Name: "BIG", Subjects: []string{"big"}, MaxBytes: 20 << 20}); err == nil {
		t.Fatal("env b reserved more storage than its account allows")
	}

	t.Setenv(SeedEnv, "")
	if nc, err := Connect(s.ClientURL()); err == nil {
		nc.Close()
		t.Fatal("an anonymous connection was accepted")
	}
}

func TestFromEnv(t *testing.T) {
	_, seed := userKey(t)
	acc, _ := nkeys.CreateAccount()
	accSeed, _ := acc.Seed()
	file := filepath.Join(t.TempDir(), "seed")
	empty := filepath.Join(t.TempDir(), "empty")
	for f, s := range map[string]string{file: seed + "\n", empty: "\n"} {
		if err := os.WriteFile(f, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		seed, file string
		opt        bool
		err        string
	}{
		"nothing set":     {},
		"seed":            {seed: seed, opt: true},
		"file":            {file: file, opt: true},
		"both":            {seed: seed, file: file, err: "only one"},
		"missing file":    {file: file + "x", err: SeedFileEnv},
		"empty file":      {file: empty, err: "is empty"},
		"garbage":         {seed: "SUhunter2", err: "not valid"},
		"not a user seed": {seed: string(accSeed), err: "not a user key"},
	} {
		t.Run(name, func(t *testing.T) {
			opt, err := fromEnv(func(k string) string { return map[string]string{SeedEnv: tc.seed, SeedFileEnv: tc.file}[k] })
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
			if err != nil && tc.seed != "" && strings.Contains(err.Error(), tc.seed) {
				t.Fatal("the error carries the seed")
			}
			if (opt != nil) != tc.opt {
				t.Fatalf("option set: %v, want %v", opt != nil, tc.opt)
			}
		})
	}
}
