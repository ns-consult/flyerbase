package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// errChanged makes the command exit non-zero when decisions change, so CI
// can require a human look.
var errChanged = errors.New("decisions changed")

// diff replays recorded requests against a live and a candidate ruleset:
//
//	flyerbase-rules diff -live DIR -candidate DIR -requests FILE [-entities FILE] [-json] [-fail-on-change]
func diff(args []string) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	live := fs.String("live", "", "live ruleset directory")
	cand := fs.String("candidate", "", "candidate ruleset directory")
	reqs := fs.String("requests", "", "JSON lines of requests or decision.v1.made events ('-' for stdin)")
	ents := fs.String("entities", "", "JSON array of entities ({type,id,properties,parents}) to load from")
	at := fs.String("now", "", "RFC 3339 time rules see as context.now (default: now)")
	asJSON := fs.Bool("json", false, "print the report as JSON instead of Markdown")
	maxFlips := fs.Int("max", 50, "flips listed in the Markdown report")
	failOnChange := fs.Bool("fail-on-change", false, "exit 1 when any decision changes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *live == "" || *cand == "" || *reqs == "" {
		return errors.New("-live, -candidate and -requests are required")
	}
	lrs, err := rules.LoadDir(*live)
	if err != nil {
		return fmt.Errorf("live: %w", err)
	}
	crs, err := rules.LoadDir(*cand)
	if err != nil {
		return fmt.Errorf("candidate: %w", err)
	}
	in := os.Stdin
	if *reqs != "-" {
		if in, err = os.Open(*reqs); err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
	}
	list, err := rules.ReadRequests(in)
	if err != nil {
		return fmt.Errorf("requests: %w", err)
	}
	loader := rules.MapLoader{}
	if *ents != "" {
		b, err := os.ReadFile(*ents)
		if err != nil {
			return err
		}
		var refs []rules.Ref
		if err := json.Unmarshal(b, &refs); err != nil {
			return fmt.Errorf("entities: %w", err)
		}
		for _, r := range refs {
			var parents []types.EntityUID
			for _, p := range r.Parents {
				parents = append(parents, types.NewEntityUID(types.EntityType(p.Type), types.String(p.ID)))
			}
			loader[types.NewEntityUID(types.EntityType(r.Type), types.String(r.ID))] = rules.Loaded{Attrs: r.Properties, Parents: parents}
		}
	}
	now := time.Now()
	if *at != "" {
		if now, err = time.Parse(time.RFC3339, *at); err != nil {
			return fmt.Errorf("-now: %w", err)
		}
	}
	rep, err := rules.Diff(context.Background(), lrs, crs, loader, now, list)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		fmt.Print(rep.Markdown(*maxFlips))
	}
	if *failOnChange && len(rep.Flips) > 0 {
		return errChanged
	}
	return nil
}
