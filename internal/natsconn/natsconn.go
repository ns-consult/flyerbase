// Package natsconn connects Flyerbase's services and CLI to NATS as the
// project environment they serve.
//
// On a cluster shared between projects each environment has its own NATS
// account (ADR-0022), and a connection proves which one it belongs to with an
// nkey: the server holds the public key and the seed stays in the
// environment's namespace. Without a seed the connection is anonymous, which
// only a NATS server without accounts accepts.
package natsconn

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

const (
	// SeedEnv holds the nkey seed itself. The env chart sets it from a Secret.
	SeedEnv = "FLYERBASE_NATS_NKEY"
	// SeedFileEnv names a file that holds the seed, for the CLI.
	SeedFileEnv = "FLYERBASE_NATS_NKEY_FILE"
)

// Connect connects to url with opts, signing in with the nkey in SeedEnv or
// SeedFileEnv when one is set.
func Connect(url string, opts ...nats.Option) (*nats.Conn, error) {
	auth, err := fromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	if auth != nil {
		opts = append(opts, auth)
	}
	return nats.Connect(url, opts...)
}

func fromEnv(getenv func(string) string) (nats.Option, error) {
	seed, file := getenv(SeedEnv), getenv(SeedFileEnv)
	switch {
	case seed != "" && file != "":
		return nil, fmt.Errorf("set only one of %s and %s", SeedEnv, SeedFileEnv)
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", SeedFileEnv, err)
		}
		if seed = strings.TrimSpace(string(b)); seed == "" {
			return nil, fmt.Errorf("%s: %s is empty", SeedFileEnv, file)
		}
	case seed == "":
		return nil, nil
	}
	return Seed(strings.TrimSpace(seed))
}

// Seed is the option that signs in with a user nkey seed.
func Seed(seed string) (nats.Option, error) {
	// The parse errors of nkeys never carry the seed, but say no more than
	// that it is wrong, so it can't reach a log.
	kp, err := nkeys.FromSeed([]byte(seed))
	if err != nil {
		return nil, errors.New("the NATS nkey seed is not valid")
	}
	pub, err := kp.PublicKey()
	if err != nil {
		return nil, errors.New("the NATS nkey seed is not valid")
	}
	if !nkeys.IsValidPublicUserKey(pub) {
		return nil, errors.New("the NATS nkey seed is not a user key (it should start with SU)")
	}
	return nats.Nkey(pub, kp.Sign), nil
}
