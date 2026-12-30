package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"sync/atomic"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
)

// watchIndexes reads an index file, and again whenever it changes until ctx is done, so
// that a new list takes effect without a restart. What it returns gives the newest one
// that could be read.
func watchIndexes(ctx context.Context, file string, every time.Duration) (func() *query.IndexConfig, error) {
	last, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	conf, err := parseIndexFile(file, last)
	if err != nil {
		return nil, err
	}
	var now atomic.Pointer[query.IndexConfig]
	now.Store(conf)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
			b, err := os.ReadFile(file)
			if err != nil {
				slog.WarnContext(ctx, "index file: the last one stays in use", "file", file, "err", err)
				continue
			}
			if bytes.Equal(b, last) {
				continue
			}
			last = b
			conf, err := parseIndexFile(file, b)
			if err != nil {
				slog.ErrorContext(ctx, "index file: the last one stays in use", "file", file, "err", err)
				continue
			}
			slog.InfoContext(ctx, "index file changed", "file", file, "indexes", len(conf.Indexes))
			now.Store(conf)
		}
	}()
	return now.Load, nil
}

func parseIndexFile(file string, b []byte) (*query.IndexConfig, error) {
	conf, err := query.ParseIndexConfig(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	for _, w := range conf.Warnings {
		slog.Warn("index file", "file", file, "ignored", w)
	}
	return &conf, nil
}

func declaredIndexes(conf func() *query.IndexConfig) func() []query.Index {
	if conf == nil {
		return nil
	}
	return func() []query.Index { return conf().Indexes }
}
