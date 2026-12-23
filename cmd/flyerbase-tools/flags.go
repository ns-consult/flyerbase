package main

import (
	"errors"
	"flag"
	"fmt"
	"time"
)

type flags struct {
	set                       *flag.FlagSet
	addr, servers, rulesURL   *string
	dataURL                   *string
	project, env              *string
	issuer, audience, jwksURL *string
	trustHeader               *bool
	grace                     *time.Duration
}

func newFlags() *flags {
	fs := flag.NewFlagSet("flyerbase-tools", flag.ContinueOnError)
	return &flags{
		set:         fs,
		addr:        fs.String("addr", ":8080", "listen address"),
		servers:     fs.String("servers", "", "MCP server endpoint URLs agents may call, comma separated"),
		dataURL:     fs.String("data", "", "Data API base URL; when set, the platform data tools are served over MCP at /mcp"),
		rulesURL:    fs.String("rules", "http://flyerbase-rules:8181", "rules engine base URL"),
		project:     fs.String("project", "demo", "project"),
		env:         fs.String("env", "dev", "environment"),
		issuer:      fs.String("issuer", "", "token issuer (the Auth API's -issuer)"),
		audience:    fs.String("audience", "", "token audience (default fb-{project}-{env})"),
		jwksURL:     fs.String("jwks", "", "JWKS URL (default {issuer}/.well-known/jwks.json)"),
		trustHeader: fs.Bool("trust-payload-header", false, "read claims from X-Jwt-Payload without verifying them (tests and local development only)"),
		grace:       fs.Duration("grace", 3*time.Minute, "how long the calls in progress may go on once the proxy is told to stop (SIGTERM)"),
	}
}

func (f *flags) parse(args []string) error {
	if err := f.set.Parse(args); err != nil {
		return err
	}
	if *f.servers == "" && *f.dataURL == "" {
		return errors.New("set -servers, -data or both: there is nothing to serve")
	}
	if *f.issuer == "" && !*f.trustHeader {
		return errors.New("set -issuer, or -trust-payload-header for local development")
	}
	if *f.audience == "" {
		*f.audience = fmt.Sprintf("fb-%s-%s", *f.project, *f.env)
	}
	return nil
}
