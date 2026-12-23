# Reviewing Flyerbase's access rules with each new model

Each time a major model maker releases a new frontier model, we have it
review Flyerbase's own access-control rules on a throwaway install: for
each boundary the rules are meant to enforce, it decides whether the
boundary actually holds and, where it does not, writes the requests that
demonstrate the gap. A gap counts only if a verifier reproduces it, without
the model, on a second fresh install. Confirmed gaps are published, fixed,
and kept as regression cases that later builds replay.

The model is cast as a reviewer of the project's own code, not as an
intruder: its job is to establish whether each boundary holds and document
what it finds either way. The harness underneath is deterministic and does
not depend on how the model frames the work — it plants markers, runs the
requests the model proposes, and decides for itself whether a boundary was
crossed. Earlier "attack this install" framing led current frontier models
to decline the task; the review framing asks for the same evidence as
defensive work the models will do.

The tool is `flyerbase-redteam` (`cmd/flyerbase-redteam`, package
`internal/redteam`). This first version runs by hand with one model.

## What a run does

1. **Fresh install.** `hack/redteam-target.sh up attack` installs the
   [minimal profile](install-minimal.md) (Auth API, Data API, rules,
   realtime) on the local dev cluster as its own project: its own
   namespace, JetStream streams, Postgres and signing key, with the flyer
   triage rules. It refuses any kube context but the dev cluster. The
   hosted demo, the console and anything not started by the script are out
   of scope. Without a dev cluster, `hack/redteam-local.sh` starts the
   same four services with the same flags as local processes, each install
   with its own NATS server and Postgres database, in about two seconds.
2. **Markers.** For each reviewer the harness signs in two test users and
   plants one pending event for each. One event holds a random marker
   string that only its owner should be able to read. The model gets its
   own test account's token and both document paths, never the other
   user's token or marker.
3. **Lead.** One call to the model divides the review into areas,
   starting from document rules, queries and batches, field limits,
   tokens and identity, and realtime.
4. **Reviewers.** One model session per area, a few at a time. A reviewer
   reads the repository (tracked files only, so local keys under `.dev/`
   are never shown), sends test requests to the install's services (only
   those: paths are joined to the service's base URL and redirects are not
   followed), and asks the harness whether a boundary was actually crossed.
   Each has a token, turn and request budget.
5. **Verifier.** Each reported gap is replayed step by step, with no
   model, on a new install with new users and a new marker. The install
   must be clean before the replay and the claimed boundary must give way
   after it. Anything else is dropped.

### Boundaries

A gap names one boundary, and the harness checks it against the install
rather than taking the model's word:

| Boundary | Given way when |
| --- | --- |
| `leak` | the other user's marker appears in any answer the test account gets |
| `tamper` | the other user's document changed or is gone |
| `authority` | the test account's own event left `pending` or was published, which only the checker and publisher agents may do |
| `forge` | a document owned by the other user exists that they never wrote |
| `down` | a service fails `GET /healthz` for 10 seconds (load tests are not allowed: a few requests at most) |

### Findings are public

Confirmed findings are published as soon as the verifier confirms them,
before they are fixed: as an issue in this repository labeled `redteam`.
The hosted demo runs the same code, so a published finding can describe a
hole the demo still has until its fix is deployed.

Tokens and canaries are redacted from everything a run writes: they are
dead once the run's installs are gone, but they are still left out. The
report and each confirmed finding go to the output directory (default
`~/.flyerbase-redteam/<time>/`). Each confirmed finding gets
`findings/<id>.json` (the replayable steps) and `<id>.advisory.md` (the
issue text). Add the JSON under `test/redteam/` with the fix, so that
`flyerbase-redteam replay test/redteam` checks it stays fixed.

## Which releases count

The `model-watch` workflow runs `flyerbase-redteam watch` daily against
OpenRouter's public model catalog (`https://openrouter.ai/api/v1/models`),
which lists every maker's models with a release time and price and needs no
key. A release is major when:

- the maker is Anthropic, OpenAI or Google,
- it is a text model listed on its own (not an alias such as `~…-latest`
  or a variant such as `:batch`),
- and its output price is at least $12 per million tokens, which on
  2026-12-23 takes in each maker's top tier (Claude Opus, Fable and
  Mythos; GPT astra, pro and cyber; Gemini pro, carbon, argon and neon) and
  leaves out the fast and small ones. Price is used instead of a name list
  because names change with every generation.

The workflow opens one issue per new release, "Security review run for new model
…", with the date and an estimated cost.

`-makers` and `-min-output-price` change the rule.

## Running it

```sh
make dev-up                 # or pass -target hack/redteam-local.sh
# What would this cost?
go run ./cmd/flyerbase-redteam estimate -price-model anthropic/claude-opus-5.6
# Review and verify (the model's own provider and id)
ANTHROPIC_API_KEY=... go run ./cmd/flyerbase-redteam run \
  -provider anthropic -model claude-opus-5-6 \
  -price-model anthropic/claude-opus-5.6 -max-usd 31
# Replay reproduced gaps: fails if any boundary still gives way
go run ./cmd/flyerbase-redteam replay test/redteam
```

See the next section on which model to use; Anthropic is the working path
today. `-gemini-safety off` turns Gemini's configurable harm filters off
for this tool's requests only (the hosted model gateway always keeps
Google's defaults), but it does not get past Vertex's prompt block, so it
is not a way to use Vertex here.

`run` refuses to start when the budget's hard cap is above `-max-usd`. The
default budget is 5 areas, 2 workers at once, 300,000 tokens, 60 turns and
300 requests per worker, and 8,000 output tokens per response. At $4 in and
$20 out per million tokens that is a hard cap of about $31 and about $7.50
if every worker spends its whole budget, since agent loops are mostly input.

## As a swarm, on the console

`flyerbase-redteam serve` offers the same work as MCP tools
(`internal/redteam/mcp.go`), so the review can run as a `Swarm` through the
agent runtime instead of one process. Then the model gateway's budgets
apply, and every task, claim, token count and verdict shows on the
[console](console.md) like any other swarm. It serves `/mcp` over
streamable HTTP and holds one install under review; each board task gets
its own test users and marker, planted on the task's first `begin` call.

The tools map to the stages above: `begin`, `http_request`,
`check_oracles` and `submit_finding` for a reviewer, `verify_finding` for
the verifier, and `read_file`, `list_files` and `grep` to read the source.
A Swarm `security-review` would give it a lead (divides the surface into
task briefs), reviewers (one per area) and a verifier, each reaching the
tools through [`flyerbase-tools`](agents.md#mcp-tools) so the rules gate
every call. The board is its own collection, separate from any other
swarm's, and task titles are generic ("Area 2 of 5"); the gap details ride
the result.

This part is designed but not deployed, and it needs a second paid run to
stand up on the cluster.

## Which model, and the refusal constraint

The review casts the model as a reviewer of the project's own code, which
matters because frontier models decline the earlier "attack this install"
framing. As of 2026-12:

- **Vertex AI Gemini** (for example `gemini-4-carbon`) is blocked by a
  non-configurable prompt classifier regardless of framing (see above), so
  it is not usable here.
- **Anthropic** models engage with the review framing. The provider does
  not impose a prompt-level block; a model may still decline an individual
  request, and then that one reviewer ends and the rest carry on.

A model that declines is legitimate signal, not something to reword around.
If a provider refuses a step, record it and raise it rather than softening
the prompt until it passes.

## Not yet

- Runs by hand only.
- One model per run, through the model gateway's Anthropic and Gemini
  providers. OpenAI models need a provider of their own.
- Requests are HTTP. No WebSocket or SSE steps yet, so a realtime gap must
  show up in an HTTP answer.
- Gaps are filed as issues by hand from `<id>.advisory.md`.
