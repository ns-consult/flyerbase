package console

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// Cities names the rough place of a network, from DB-IP's free city
// database (CC BY 4.0: the Analytics page links back to DB-IP). Run downloads it
// and gets the new one each month. Until there is one, no place has a name.
type Cities struct {
	// Dir is where the database file goes: some 130 MB.
	Dir string
	// Base is the download address up to the month (empty: DB-IP's).
	Base string

	mu    sync.RWMutex
	db    *maxminddb.Reader
	month string
}

const (
	citiesBase = "https://download.db-ip.com/free/dbip-city-lite-"
	// citiesMax caps the unpacked file, so a wrong one can't fill the disk.
	citiesMax = 400 << 20
)

// Run keeps the database fresh until ctx ends.
func (c *Cities) Run(ctx context.Context) {
	for {
		wait := 12 * time.Hour
		if err := c.refresh(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("cities: no new database", "err", err)
			wait = time.Hour
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refresh loads this month's database, or the last month's if this one
// isn't out yet and there is none.
func (c *Cities) refresh(ctx context.Context, now time.Time) error {
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	c.mu.RLock()
	have := c.month
	c.mu.RUnlock()
	var errs []error
	for _, m := range []string{first.Format("2006-01"), first.AddDate(0, -1, 0).Format("2006-01")} {
		if m == have {
			return nil
		}
		err := c.load(ctx, m)
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", m, err))
	}
	return errors.Join(errs...)
}

func (c *Cities) load(ctx context.Context, month string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	base := c.Base
	if base == "" {
		base = citiesBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+month+".mmdb.gz", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(c.Dir, "cities-*.mmdb")
	if err != nil {
		return err
	}
	// The open database is mapped into memory and outlives its name, so
	// nothing is left in Dir for the next start to trip over.
	defer func() { _ = os.Remove(f.Name()) }()
	size, err := io.Copy(f, io.LimitReader(zr, citiesMax+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if size > citiesMax {
		return errors.New("the database is too large")
	}
	db, err := maxminddb.Open(filepath.Clean(f.Name()))
	if err != nil {
		return err
	}
	c.mu.Lock()
	old := c.db
	c.db, c.month = db, month
	c.mu.Unlock()
	if old != nil {
		_ = old.Close() // nobody reads it: Name holds the lock while it does
	}
	slog.Info("cities: database loaded", "month", month)
	return nil
}

// Name is the place of a's network, such as "Austin, Texas, United States",
// or empty.
func (c *Cities) Name(a netip.Addr) string {
	if c == nil {
		return ""
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.db == nil {
		return ""
	}
	type named struct {
		Names struct {
			En string `maxminddb:"en"`
		} `maxminddb:"names"`
	}
	var rec struct {
		City    named   `maxminddb:"city"`
		Regions []named `maxminddb:"subdivisions"`
		Country named   `maxminddb:"country"`
	}
	if err := c.db.Lookup(a).Decode(&rec); err != nil {
		return ""
	}
	// DB-IP adds a district to some cities: "Berlin (Mitte)".
	city, _, _ := strings.Cut(rec.City.Names.En, " (")
	if city == "" {
		return ""
	}
	parts := []string{city}
	if len(rec.Regions) > 0 && rec.Regions[0].Names.En != "" && rec.Regions[0].Names.En != city {
		parts = append(parts, rec.Regions[0].Names.En)
	}
	if rec.Country.Names.En != "" {
		parts = append(parts, rec.Country.Names.En)
	}
	return strings.Join(parts, ", ")
}
