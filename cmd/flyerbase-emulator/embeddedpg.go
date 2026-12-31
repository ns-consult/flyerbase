package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
)

// startPostgres runs a Postgres of its own for the projection, so the
// emulator needs nothing installed but Go. The first run downloads the
// Postgres binaries (about 10 MB) into the user cache directory. With
// dataDir set, the database files live in dataDir/postgres and survive
// restarts; otherwise they go in a temporary directory.
func startPostgres(dataDir string) (url string, stop func(), err error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := uint32(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()

	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	cache = filepath.Join(cache, "flyerbase", "embedded-postgres")
	run, err := os.MkdirTemp("", "flyerbase-emulator-pg-")
	if err != nil {
		return "", nil, err
	}
	data := filepath.Join(run, "data")
	if dataDir != "" {
		data = filepath.Join(dataDir, "postgres")
	}
	cfg := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V16).
		Port(port).
		Database("flyerbase").
		CachePath(cache).
		RuntimePath(filepath.Join(run, "runtime")).
		BinariesPath(filepath.Join(run, "bin")).
		DataPath(data).
		StartTimeout(60 * time.Second).
		Logger(io.Discard)
	pg := embeddedpostgres.NewDatabase(cfg)
	// Start leaves a log of its own in the temporary directory: have it in run,
	// which goes when the emulator stops.
	before, set := os.LookupEnv("TMPDIR")
	_ = os.Setenv("TMPDIR", run)
	err = startRetrying(pg.Start, 2*time.Second)
	if set {
		_ = os.Setenv("TMPDIR", before)
	} else {
		_ = os.Unsetenv("TMPDIR")
	}
	if err != nil {
		_ = os.RemoveAll(run)
		return "", nil, fmt.Errorf("embedded postgres: %w (pass -pg to use your own Postgres)", err)
	}
	return cfg.GetConnectionURL() + "?sslmode=disable", func() {
		_ = pg.Stop()
		_ = os.RemoveAll(run)
	}, nil
}

// startRetrying runs start, trying again up to twice when the binaries
// download failed: Maven Central sometimes answers with an error status,
// which the library reports as "no version found", or not at all. It limits
// how often one address may ask, so an address that many share, such as an
// office's, can be refused for longer than the tries last. Other failures
// (initdb, the port) are returned at once, so a half-written data directory
// is never initialized twice.
func startRetrying(start func() error, wait time.Duration) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(wait << (attempt - 1))
		}
		if err = start(); err == nil || !downloadFailed(err) {
			return err
		}
	}
	return fmt.Errorf("couldn't download it from Maven Central, which limits how often one address may ask; try again in a few minutes: %w", err)
}

func downloadFailed(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "no version found matching") ||
		strings.Contains(msg, "unable to connect to") ||
		strings.Contains(msg, "error fetching postgres")
}
