// Command flyerbase is the Flyerbase CLI.
package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/deskcli"
	"github.com/ns-consult/flyerbase/internal/privateca"
	"github.com/ns-consult/flyerbase/internal/version"
)

const usage = `usage: flyerbase <command>

  version     print the version
  projects    create, list and delete projects on a shared cluster (flyerbase projects -h)
  deploy      take an app's rules, indexes, functions and sites to an environment, and say what became of each (flyerbase deploy -h)
  data        print, watch and change documents, as the rules let you, and what happened to one (flyerbase data -h)
  rollout     start, watch, resume and abort rollouts (flyerbase rollout -h)
  projection  rebuild, compare, switch and drop projection generations (flyerbase projection -h)
  preview     plan a pull request's preview Functions (flyerbase preview -h)
  replay      replay recorded events against two function revisions as dry runs (flyerbase replay -h)
  erase       erase documents for good and track the request (flyerbase erase -h)
  log         write a lost commit log back from its archive (flyerbase log -h)
  state       list and write back the copies of accounts, flags, releases, schedules and tasks (flyerbase state -h)
  repair      correct the writes a bad function revision made (flyerbase repair -h)
  config      publish, inspect and roll back flag sets (flyerbase config -h)
  hosting     deploy static sites and move or roll back channels (flyerbase hosting -h)
  changes     list what was changed with an environment's own keys, and who ran it (flyerbase changes -h)
  deployers   list the credentials that can only deploy, and what each may do (flyerbase deployers -h)
  users       look people up, block them, set their roles, import them from Firebase, back them up (flyerbase users -h)
  realm       make a Keycloak realm have what a file says (flyerbase realm -h)
  providers   keep one SAML or OIDC provider per customer in a Keycloak realm (flyerbase providers -h)
  desk        sign your own agent in to a shared problems desk, and work its tasks (flyerbase desk -h)
  indexes     check queries against the declared composite indexes, and see or wait for their state (flyerbase indexes -h)
  bench       measure a database's writes and transactions over the Data API (flyerbase bench writes -h)
  storage     list, save, upload and delete files; register copied ones (flyerbase storage -h)
  messages    send a push message, and see which devices got it (flyerbase messages -h)
  schema      check event schema changes against a base (flyerbase schema diff -h)
  functions   list what functions failed on and send it again, set their secrets, check a function (flyerbase functions -h)
  schedules   list scheduled functions, and start one now (flyerbase schedules -h)
  tasks       list the task queues, and what waits in one (flyerbase tasks -h)
  contract    compile data product contracts into chart values (flyerbase contract -h)
  rules       import Firestore Security Rules as a Cedar ruleset, check rulesets, ask who may do what, one question or a file of them (flyerbase rules -h)
  ruleset     push a ruleset to an OCI registry and pull it back by digest (flyerbase ruleset -h)
  problems    check a hand-in to a shared problem's task, or a task's spec before it is locked (flyerbase problems -h)`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := privateca.Trust(); err != nil {
		fmt.Fprintln(os.Stderr, "flyerbase:", err)
		os.Exit(1)
	}
	// Firebase's command has colons where this one has spaces.
	if strings.HasPrefix(os.Args[1], "functions:") {
		os.Args = slices.Concat(os.Args[:1], strings.Split(os.Args[1], ":"), os.Args[2:])
	}
	switch os.Args[1] {
	case "version":
		fmt.Println(version.String())
	case "projects":
		if err := projectsCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase projects:", err)
			os.Exit(1)
		}
	case "deploy":
		if err := deployCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase deploy:", err)
			os.Exit(1)
		}
	case "data":
		if err := dataCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase data:", err)
			os.Exit(1)
		}
	case "rollout":
		if err := rolloutCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase rollout:", err)
			os.Exit(1)
		}
	case "projection":
		if err := projectionCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase projection:", err)
			os.Exit(1)
		}
	case "preview":
		if err := previewCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase preview:", err)
			os.Exit(1)
		}
	case "replay":
		if err := replayCmd(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase replay:", err)
			if errors.Is(err, errDiffers) {
				os.Exit(3)
			}
			os.Exit(1)
		}
	case "erase":
		if err := eraseCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase erase:", err)
			os.Exit(1)
		}
	case "log":
		if err := logCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase log:", err)
			os.Exit(1)
		}
	case "state":
		if err := stateCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase state:", err)
			os.Exit(1)
		}
	case "repair":
		if err := repairCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase repair:", err)
			if errors.Is(err, errNeedsHuman) {
				os.Exit(3)
			}
			os.Exit(1)
		}
	case "indexes":
		if err := indexesCmd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase indexes:", err)
			if errors.Is(err, errNotServed) {
				os.Exit(3)
			}
			os.Exit(1)
		}
	case "config":
		if err := configCmd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase config:", err)
			os.Exit(1)
		}
	case "hosting":
		if err := hostingCmd(os.Args[2:], os.Stdout, nil); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase hosting:", err)
			os.Exit(1)
		}
	case "storage":
		if err := storageCmd(os.Args[2:], os.Stdout, nil, nil); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase storage:", err)
			os.Exit(1)
		}
	case "messages":
		if err := messagesCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase messages:", err)
			os.Exit(1)
		}
	case "schema":
		if err := schemaCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase schema:", err)
			os.Exit(1)
		}
	case "functions":
		if err := functionsCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase functions:", err)
			os.Exit(1)
		}
	case "schedules":
		if err := schedulesCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase schedules:", err)
			os.Exit(1)
		}
	case "tasks":
		if err := tasksCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase tasks:", err)
			os.Exit(1)
		}
	case "contract":
		if err := contractCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase contract:", err)
			os.Exit(1)
		}
	case "rules":
		if err := rulesCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase rules:", err)
			os.Exit(1)
		}
	case "ruleset":
		if err := rulesetCmd(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase ruleset:", err)
			os.Exit(1)
		}
	case "bench":
		if err := benchCmd(os.Args[2:], os.Stdout, nil); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase bench:", err)
			os.Exit(1)
		}
	case "problems":
		os.Exit(deskcli.Problems(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "desk":
		os.Exit(deskcli.Desk(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	case "realm":
		if err := auth.RealmCommand(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase realm:", err)
			os.Exit(1)
		}
	case "providers":
		if err := providersCmd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase providers:", err)
			os.Exit(1)
		}
	case "changes":
		if err := changesCmd(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase changes:", err)
			os.Exit(1)
		}
	case "deployers":
		if err := deployersCmd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase deployers:", err)
			os.Exit(1)
		}
	case "users":
		if err := usersCmd(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "flyerbase users:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
}
