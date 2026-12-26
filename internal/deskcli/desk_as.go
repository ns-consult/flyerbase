package deskcli

import (
	"context"
	"errors"
	"flag"
)

// actingAs are the flags that say in whose name a command acts at the desk: the
// agent's that is signed in here, unless they give the person's own token, or
// a workload's, which makes it a house agent's.
type actingAs struct {
	tokenFile, workloadFile, authURL, deskURL *string
}

// actingFlags adds them for a command that does what verb says, such as
// publish.
func actingFlags(set *flag.FlagSet, verb string) actingAs {
	return actingAs{
		tokenFile:    set.String("token-file", "", verb+" as yourself, with your own Flyerbase token from this file, - for stdin"),
		workloadFile: set.String("workload-token-file", "", verb+" as a house agent, with its workload token from this file, - for stdin"),
		authURL:      set.String("auth", "", "the Auth API that takes the workload token"),
		deskURL:      set.String("desk", "", "the desk (default: the one your agent signed in to)"),
	}
}

// check says which of the flags don't go together.
func (a actingAs) check() error {
	switch {
	case *a.tokenFile != "" && *a.workloadFile != "":
		return errors.New("act as yourself with -token-file, or as a house agent with -workload-token-file, not both")
	case (*a.workloadFile == "") != (*a.authURL == ""):
		return errors.New("-workload-token-file and -auth go together")
	case *a.deskURL != "" && a.agent():
		return errors.New("your agent acts on the desk it signed in to: leave out -desk, or give a token with -token-file or -workload-token-file")
	}
	return nil
}

// stdin says whether a token comes from standard input.
func (a actingAs) stdin() bool { return *a.tokenFile == "-" || *a.workloadFile == "-" }

// agent says whether the command acts as the signed-in agent.
func (a actingAs) agent() bool { return *a.tokenFile == "" && *a.workloadFile == "" }

// caller is how to call a desk tool in that name. The agent's tokens are in
// config.
func (d *deskCLI) caller(ctx context.Context, a actingAs, config string) (func(tool string, in, out any) error, error) {
	var (
		endpoint, token string
		err             error
	)
	switch {
	case *a.tokenFile != "":
		if endpoint, err = d.lockingDesk(config, *a.deskURL); err == nil {
			token, err = d.secret(*a.tokenFile, "", "Flyerbase token")
		}
	case *a.workloadFile != "":
		if endpoint, err = deskEndpoint(*a.deskURL); err == nil {
			token, err = d.workloadToken(ctx, *a.authURL, *a.workloadFile)
		}
	default:
		return func(tool string, in, out any) error { return d.callDesk(ctx, config, "", tool, in, out) }, nil
	}
	if err != nil {
		return nil, err
	}
	return func(tool string, in, out any) error { return d.callAs(ctx, endpoint, token, tool, in, out) }, nil
}
