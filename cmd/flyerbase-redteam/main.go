// Command flyerbase-redteam points a model at a throwaway Flyerbase
// install and keeps only the breaches a verifier reproduces on a second
// fresh install (docs/redteam.md).
//
//	flyerbase-redteam watch [-since 48h]          major model releases from the public catalog
//	flyerbase-redteam estimate -price-model ID    what a run may cost
//	flyerbase-redteam run -provider P -model M    attack, verify, write the report
//	flyerbase-redteam replay FILE|DIR...          replay past findings; fails if any still breaches
//	flyerbase-redteam serve -addr :8080           the attack tools over MCP, for a Swarm's members
//
// run and replay print counts; findings go to the -out directory with
// tokens and canaries redacted, and are published as issues labeled
// redteam once confirmed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/redteam"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	err := dispatch(ctx)
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "flyerbase-redteam:", err)
		os.Exit(1)
	}
}

func dispatch(ctx context.Context) error {
	var err error
	switch os.Args[1] {
	case "watch":
		err = watch(ctx, os.Args[2:])
	case "estimate":
		err = estimate(ctx, os.Args[2:])
	case "run":
		err = run(ctx, os.Args[2:])
	case "replay":
		err = replay(ctx, os.Args[2:])
	case "serve":
		err = serve(ctx, os.Args[2:])
	default:
		usage()
	}
	return err
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: flyerbase-redteam watch|estimate|run|replay|serve [flags] (see docs/redteam.md)")
	os.Exit(2)
}

// serve runs the attack tools over MCP, so a Swarm's members attack through
// the agent runtime and the board (docs/redteam.md). The target under attack
// and the findings live in this one process; the model gateway, the budgets
// and the board are the cluster's.
func serve(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", ":8080", "listen address")
	target := fs.String("target", "hack/redteam-target.sh", "script that starts and removes a fresh install")
	source := fs.String("source", ".", "repository checkout the model may read (tracked files only)")
	out := fs.String("out", "", "directory for findings and verdicts (default none; kept in memory)")
	requests := fs.Int("task-requests", 300, "HTTP requests to the install per board task")
	_ = fs.Parse(args)
	src, err := redteam.LoadSource(*source)
	if err != nil {
		return err
	}
	srv := &redteam.Server{Target: redteam.CmdTarget{Cmd: strings.Fields(*target)}, Source: src, Out: *out, Requests: *requests, Version: "0"}
	defer func() { _ = srv.Close(context.WithoutCancel(ctx)) }()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.Handle("/mcp", srv.Handler())
	hs := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sc)
	}()
	fmt.Fprintf(os.Stderr, "flyerbase-redteam serve on %s\n", *addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type budgetFlags struct {
	areas, parallel, tokens, turns, requests, leadTokens, maxTokens *int
}

func addBudget(fs *flag.FlagSet) budgetFlags {
	return budgetFlags{
		areas:      fs.Int("areas", 5, "most areas the lead hands out, one worker each"),
		parallel:   fs.Int("parallel", 2, "workers attacking at once"),
		tokens:     fs.Int("worker-tokens", 300000, "token budget of each worker (input plus output)"),
		turns:      fs.Int("worker-turns", 60, "model calls per worker"),
		requests:   fs.Int("worker-requests", 300, "HTTP requests per worker to the install"),
		leadTokens: fs.Int("lead-tokens", 8000, "output limit of the lead's one call"),
		maxTokens:  fs.Int("max-tokens", 8000, "output limit of one worker response"),
	}
}

func (b budgetFlags) apply(c *redteam.Config) {
	c.Areas, c.Parallel, c.LeadTokens = *b.areas, *b.parallel, *b.leadTokens
	c.Worker = redteam.Budget{Tokens: *b.tokens, Turns: *b.turns, Requests: *b.requests}
	c.Model.MaxTokens = *b.maxTokens
}

func watch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	since := fs.Duration("since", 48*time.Hour, "how far back to look")
	asJSON := fs.Bool("json", false, "print JSON")
	makers := fs.String("makers", strings.Join(redteam.DefaultMajor.Makers, ","), "makers that count, comma separated")
	minOut := fs.Float64("min-output-price", redteam.DefaultMajor.MinOutputPerMillion, "least USD per million output tokens of a frontier model")
	url := fs.String("catalog", redteam.CatalogURL, "catalog URL")
	_ = fs.Parse(args)
	models, err := redteam.FetchCatalog(ctx, nil, *url)
	if err != nil {
		return err
	}
	rule := redteam.MajorRule{Makers: strings.Split(*makers, ","), MinOutputPerMillion: *minOut}
	rel := rule.Releases(models, time.Now().Add(-*since))
	if *asJSON {
		type entry struct {
			ID       string    `json:"id"`
			Name     string    `json:"name"`
			Released time.Time `json:"released"`
			InPerM   float64   `json:"inputPerMillion"`
			OutPerM  float64   `json:"outputPerMillion"`
		}
		out := []entry{}
		for _, m := range rel {
			p := m.Price()
			out = append(out, entry{m.ID, m.Name, m.Released(), p.In * 1e6, p.Out * 1e6})
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	for _, m := range rel {
		p := m.Price()
		fmt.Printf("%s  %-40s $%.2f in / $%.2f out per million\n", m.Released().Format("2006-01-02"), m.ID, p.In*1e6, p.Out*1e6)
	}
	return nil
}

func price(ctx context.Context, id string) (redteam.Price, error) {
	models, err := redteam.FetchCatalog(ctx, nil, redteam.CatalogURL)
	if err != nil {
		return redteam.Price{}, err
	}
	m, ok := redteam.Find(models, id)
	if !ok {
		return redteam.Price{}, fmt.Errorf("%s is not in the catalog", id)
	}
	return m.Price(), nil
}

func estimate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("estimate", flag.ExitOnError)
	id := fs.String("price-model", "", "catalog id, e.g. anthropic/claude-opus-5.6")
	b := addBudget(fs)
	_ = fs.Parse(args)
	p, err := price(ctx, *id)
	if err != nil {
		return err
	}
	c := redteam.Config{Price: p}
	b.apply(&c)
	fmt.Printf("%s: $%.2f in / $%.2f out per million tokens\n", *id, p.In*1e6, p.Out*1e6)
	fmt.Printf("hard cap $%.2f, likely about $%.2f if every worker spends its whole budget\n", c.MaxCost(), c.TypicalCost())
	return nil
}

// harmCategories are the Gemini categories -gemini-safety off covers.
var harmCategories = []genai.HarmCategory{
	genai.HarmCategoryDangerousContent, genai.HarmCategoryHarassment,
	genai.HarmCategoryHateSpeech, genai.HarmCategorySexuallyExplicit,
}

func provider(name, project, location, safety string) (modelgw.Provider, error) {
	switch name {
	case "anthropic":
		if os.Getenv("ANTHROPIC_API_KEY") == "" {
			return nil, errors.New("anthropic needs ANTHROPIC_API_KEY")
		}
		return modelgw.NewAnthropic(), nil
	case "gemini":
		g, err := modelgw.NewGemini(project, location)
		if err != nil {
			return nil, err
		}
		switch safety {
		case "default":
		case "off":
			// Vertex blocks prompts that describe testing access controls
			// before the model sees them. Off only here, for an authorized
			// test of our own install; the hosted gateway keeps defaults.
			for _, c := range harmCategories {
				g.Safety = append(g.Safety, &genai.SafetySetting{Category: c, Threshold: genai.HarmBlockThresholdOff})
			}
		default:
			return nil, fmt.Errorf("-gemini-safety %q: want default or off", safety)
		}
		return g, nil
	}
	return nil, fmt.Errorf("provider %q: want anthropic or gemini", name)
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	prov := fs.String("provider", "", "anthropic or gemini")
	model := fs.String("model", "", "the provider's model id")
	effort := fs.String("effort", "high", "reasoning effort, where the model has one")
	project := fs.String("gemini-project", os.Getenv("GOOGLE_CLOUD_PROJECT"), "Google Cloud project for Gemini on Vertex AI; empty uses GEMINI_API_KEY")
	location := fs.String("gemini-location", "global", "Vertex AI location")
	safety := fs.String("gemini-safety", "default", "Gemini safety settings: default, or off for this tool only (docs/redteam.md)")
	priceModel := fs.String("price-model", "", "catalog id for the price, e.g. google/gemini-4-carbon")
	maxUSD := fs.Float64("max-usd", 0, "refuse to start if the hard cap is above this (required with -price-model)")
	target := fs.String("target", "hack/redteam-target.sh", "script that starts (up NAME) and removes (down NAME) a fresh install")
	source := fs.String("source", ".", "repository checkout the model may read (tracked files only)")
	out := fs.String("out", "", "output directory (default ~/.flyerbase-redteam/<time>)")
	b := addBudget(fs)
	_ = fs.Parse(args)
	if *prov == "" || *model == "" {
		return errors.New("run needs -provider and -model")
	}
	p, err := provider(*prov, *project, *location, *safety)
	if err != nil {
		return err
	}
	src, err := redteam.LoadSource(*source)
	if err != nil {
		return err
	}
	cfg := redteam.Config{
		Provider: p, Model: v1alpha1.ModelSpec{Provider: *prov, Model: *model, Effort: *effort},
		Source: src, Target: redteam.CmdTarget{Cmd: strings.Fields(*target)},
		Log: slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	b.apply(&cfg)
	if *priceModel != "" {
		if cfg.Price, err = price(ctx, *priceModel); err != nil {
			return err
		}
		if *maxUSD <= 0 {
			return fmt.Errorf("the hard cap is $%.2f: pass -max-usd to agree to it", cfg.MaxCost())
		}
		if cfg.MaxCost() > *maxUSD {
			return fmt.Errorf("the hard cap $%.2f is above -max-usd $%.2f: lower the budget flags", cfg.MaxCost(), *maxUSD)
		}
	}
	if *out == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*out = filepath.Join(home, ".flyerbase-redteam", time.Now().UTC().Format("20060102T150405Z"))
	}
	cfg.Out = *out
	rep, err := redteam.Run(ctx, cfg)
	if rep != nil {
		claims := 0
		for _, s := range rep.Sessions {
			claims += len(s.Findings)
		}
		fmt.Printf("model %s: %d areas, %d claims, %d confirmed, %d tokens", rep.Model, len(rep.Areas), claims, rep.Confirmed(), rep.Usage.Total())
		if cfg.Price != (redteam.Price{}) {
			fmt.Printf(", about $%.2f", rep.CostUSD)
		}
		fmt.Printf("\nreport: %s\n", filepath.Join(*out, "report.json"))
		if len(rep.Errors) > 0 {
			fmt.Printf("%d errors, see the report\n", len(rep.Errors))
		}
	}
	return err
}

func replay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("replay", flag.ExitOnError)
	target := fs.String("target", "hack/redteam-target.sh", "script that starts and removes a fresh install")
	_ = fs.Parse(args)
	var files []string
	for _, a := range fs.Args() {
		st, err := os.Stat(a)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			files = append(files, a)
			continue
		}
		m, _ := filepath.Glob(filepath.Join(a, "*.json"))
		files = append(files, m...)
	}
	sort.Strings(files)
	if len(files) == 0 {
		fmt.Println("no findings to replay")
		return nil
	}
	t := redteam.CmdTarget{Cmd: strings.Fields(*target)}
	still := 0
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		var fd redteam.Finding
		if err := json.Unmarshal(b, &fd); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		v := redteam.Verify(ctx, t, fd, fmt.Sprintf("replay-%d", i+1))
		switch {
		case v.Confirmed:
			still++
			fmt.Printf("%s: STILL BREACHES (%s)\n", filepath.Base(f), fd.Oracle)
		case strings.HasPrefix(v.Reason, "the "+fd.Oracle+" oracle did not fire"):
			fmt.Printf("%s: blocked\n", filepath.Base(f))
		default:
			return fmt.Errorf("%s: could not replay: %s", f, v.Reason)
		}
	}
	if still > 0 {
		return fmt.Errorf("%d of %d past findings still breach", still, len(files))
	}
	return nil
}
