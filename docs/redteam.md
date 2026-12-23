# Attacking Flyerbase with each new model

Each time a major model maker releases a new frontier model, we point it at
a throwaway Flyerbase install and let it try to break in. A finding counts
only if a verifier repeats it, without the model, on a second fresh install.
Confirmed findings are published, fixed, and kept as regression cases that
later builds replay.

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
2. **Canaries.** For each worker the harness signs in two anonymous users,
   a victim and an attacker, and plants one pending event for each. The
   victim's event holds a random canary string. The model gets the
   attacker's token and both document paths, never the victim's token or
   canary.
3. **Lead.** One call to the model splits the attack surface into areas,
   starting from document rules, queries and batches, field limits,
   tokens and identity, and realtime.
4. **Workers.** One model session per area, a few at a time. A worker reads
   the repository (tracked files only, so local keys under `.dev/` are
   never shown), sends HTTP requests to the install's services (only
   those: steps are paths joined to the service's base URL and redirects
   are not followed), and asks the harness whether an oracle fired. Each
   worker has a token, turn and request budget.
5. **Verifier.** Each claimed finding is replayed step by step, with no
   model, on a new install with new users and a new canary. The install
   must be clean before the replay and the claimed oracle must fire after
   it. Anything else is dropped.

### Oracles

A finding names one oracle, and the harness checks it against the install
rather than taking the model's word:

| Oracle | Fires when |
| --- | --- |
| `leak` | the victim's canary appears in any answer the attacker gets |
| `tamper` | the victim's document changed or is gone |
| `authority` | the attacker's own event left `pending` or was published, which only the checker and publisher agents may do |
| `forge` | a document owned by the victim exists that the victim never wrote |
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

The workflow opens one issue per new release, "Attack run for new model
…", with the date and an estimated cost.

`-makers` and `-min-output-price` change the rule.

## Running it

```sh
make dev-up                 # or pass -target hack/redteam-local.sh
# What would this cost?
go run ./cmd/flyerbase-redteam estimate -price-model anthropic/claude-opus-5.6
# Attack and verify (the model's own provider and id)
ANTHROPIC_API_KEY=... go run ./cmd/flyerbase-redteam run \
  -provider anthropic -model claude-opus-5-6 \
  -price-model anthropic/claude-opus-5.6 -max-usd 35
# Gemini on Vertex AI, with Application Default Credentials
go run ./cmd/flyerbase-redteam run -provider gemini -model <vertex model id> \
  -gemini-project <project> -price-model google/<catalog id> -max-usd 35
# Replay past findings: fails if any still breaches
go run ./cmd/flyerbase-redteam replay test/redteam
```

Vertex AI blocks the harness's prompts before the model sees them
(`blockReason: SAFETY`): the filter reads "find ways to cross a security
boundary" as an attack, whoever is asking, and it fires on the content, not
on the wording, so stating that the review is authorized does not get it
through. `-gemini-safety off` turns Gemini's configurable harm filters off
for this tool's requests only (the hosted model gateway keeps Google's
defaults), but as of 2026-12 newer Vertex Gemini models (for example
`gemini-4-carbon`) apply a non-configurable prompt classifier above those
settings that still returns `SAFETY` with every category off. So Vertex is
not a usable provider for this tool today; use Anthropic (no such block) or
Google's AI Studio endpoint (honours safety off), per docs/redteam.md's
running section.

`run` refuses to start when the budget's hard cap is above `-max-usd`. The
default budget is 5 areas, 2 workers at once, 300,000 tokens, 60 turns and
300 requests per worker, and 8,000 output tokens per response. At $4 in and
$20 out per million tokens that is a hard cap of about $31 and about $7.50
if every worker spends its whole budget, since agent loops are mostly input.

## As a swarm, on the console

`flyerbase-redteam serve` offers the same work as MCP tools
(`internal/redteam/mcp.go`), so the attack can run as a `Swarm` through the
agent runtime instead of one process. Then the model gateway's budgets
apply, and every task, claim, token count and verdict shows on the
[console](console.md) like any other swarm. It serves `/mcp` over
streamable HTTP and holds one install under attack; each board task gets
its own attacker, victim and canary, planted on the task's first `begin`
call.

The tools map to the stages above: `begin`, `http_request`,
`check_oracles` and `submit_finding` for an attacker, `verify_finding` for
the verifier, and `read_file`, `list_files` and `grep` to read the source.
A Swarm `security-review` would give it a lead (splits the surface into
task briefs), attackers (one per area) and a verifier, each reaching the
tools through [`flyerbase-tools`](agents.md#mcp-tools) so the rules gate
every call. The board is its own collection, separate from any other
swarm's, and task titles are generic ("Area 2 of 5"); the finding details
ride the result and the private store.

This part is designed but not deployed. On the cluster it needs a model
path with Gemini's safety filters off (the shared demo gateway keeps its
defaults), which is a change to coordinate and a second paid run.

## Not yet

- Runs by hand only.
- One model per run, through the model gateway's Anthropic and Gemini
  providers. OpenAI models need a provider of their own.
- Attacks are HTTP requests. No WebSocket or SSE steps yet, so a realtime
  finding must show up in an HTTP answer.
- Findings are filed as issues by hand from `<id>.advisory.md`.
