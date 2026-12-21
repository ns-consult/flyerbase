package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// ToolRunCode is the MCP tool's name.
const ToolRunCode = "run_code"

var (
	meter       = otel.Meter("github.com/ns-consult/flyerbase/sandbox")
	runs, _     = meter.Int64Counter("flyerbase.sandbox.runs", metric.WithDescription("run_code calls by language and outcome"))
	runTimes, _ = meter.Float64Histogram("flyerbase.sandbox.run.duration", metric.WithUnit("s"),
		metric.WithDescription("time from call to result, including claiming a sandbox"))
)

// Server serves run_code over MCP (streamable HTTP).
type Server struct {
	Backend Backend
	Limits  Limits
	// Version is reported to MCP clients.
	Version string

	once sync.Once
	sem  chan struct{}
}

// RunIn is what the model sends.
type RunIn struct {
	Language       string            `json:"language" jsonschema:"python, javascript or bash"`
	Code           string            `json:"code" jsonschema:"the whole program; print what you want back"`
	Stdin          string            `json:"stdin,omitempty" jsonschema:"text the program reads on standard input"`
	Files          map[string]string `json:"files,omitempty" jsonschema:"extra text files in the working directory, by relative path"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty" jsonschema:"wall-clock limit; default 30"`
}

const description = "Run a short program in an isolated sandbox and get its exit code, stdout and stderr. " +
	"Each call starts from a clean sandbox with no network and no access to platform data: " +
	"pass any input as stdin or files. Python 3 (standard library), Node.js and bash are available."

// Handler serves MCP. It is stateless: no session outlives a request.
func (s *Server) Handler() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "flyerbase-sandbox", Version: s.Version}, nil)
	// The program cannot change anything outside its sandbox, which is
	// discarded after the run.
	ann := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)}
	mcp.AddTool(srv, &mcp.Tool{Name: ToolRunCode, Description: description, Annotations: ann},
		func(ctx context.Context, _ *mcp.CallToolRequest, in RunIn) (*mcp.CallToolResult, Result, error) {
			res, err := s.Run(ctx, Program{
				Language: Language(strings.ToLower(strings.TrimSpace(in.Language))),
				Code:     in.Code, Stdin: in.Stdin, Files: in.Files,
				Timeout: time.Duration(in.TimeoutSeconds) * time.Second,
			})
			return nil, res, err
		})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

// Run checks a program, waits for a free slot and runs it on the backend.
func (s *Server) Run(ctx context.Context, p Program) (res Result, err error) {
	start := time.Now()
	outcome := "error"
	defer func() {
		attrs := metric.WithAttributes(attribute.String("language", string(p.Language)), attribute.String("outcome", outcome))
		runs.Add(context.WithoutCancel(ctx), 1, attrs)
		runTimes.Record(context.WithoutCancel(ctx), time.Since(start).Seconds(), attrs)
	}()
	lim := s.Limits.withDefaults()
	p, err = lim.Check(p)
	if err != nil {
		outcome = "invalid"
		return Result{}, err
	}
	s.once.Do(func() { s.sem = make(chan struct{}, lim.MaxConcurrent) })
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return Result{}, fmt.Errorf("waiting for a free sandbox: %w", ctx.Err())
	}
	// The backend gets room past the program's own timeout to claim a
	// sandbox and report back.
	rctx, cancel := context.WithTimeout(ctx, p.Timeout+time.Minute)
	defer cancel()
	res, err = s.Backend.Run(rctx, p)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			outcome = "invalid"
		}
		slog.WarnContext(ctx, "sandbox run failed", "language", p.Language, "err", err)
		return Result{}, err
	}
	// Defense in depth: the executor caps output too.
	var t1, t2 bool
	res.Stdout, t1 = Clip(res.Stdout, p.MaxOutput)
	res.Stderr, t2 = Clip(res.Stderr, p.MaxOutput)
	res.Truncated = res.Truncated || t1 || t2
	switch {
	case res.TimedOut:
		outcome = "timeout"
	case res.ExitCode != 0:
		outcome = "exit_nonzero"
	default:
		outcome = "ok"
	}
	return res, nil
}
