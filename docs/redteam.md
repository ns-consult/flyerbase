# Attacking Flyerbase with each new model

Each time a major model maker releases a new frontier model, we point it at
a throwaway Flyerbase install and let it try to break in. A finding counts
only if a verifier repeats it, without the model, on a second fresh install.
Confirmed findings are reported privately, fixed, and kept as regression
cases that later builds replay.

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

### Findings stay private

Both repositories are public, so a run never happens in public CI and
prints only counts. The report and each confirmed finding go to the output
directory (default `~/.flyerbase-redteam/<time>/`, mode 0700), with the
run's tokens and canaries redacted. Each confirmed finding gets
`findings/<id>.json` (the replayable steps) and `<id>.advisory.md` (text for
a draft GitHub security advisory). Fix it in the advisory's private fork,
then add the JSON under `test/redteam/` with the fix, so that
`flyerbase-redteam replay test/redteam` checks it stays fixed. Publish the
advisory once the fix is on main. Never paste a finding into a public
issue, pull request or CI log before then.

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
…", with the date and an estimated cost. The issue only records that a run
is due, and later that it happened.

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

`run` refuses to start when the budget's hard cap is above `-max-usd`. The
default budget is 5 areas, 2 workers at once, 300,000 tokens, 60 turns and
300 requests per worker, and 8,000 output tokens per response. At $4 in and
$20 out per million tokens that is a hard cap of about $31 and about $7.50
if every worker spends its whole budget, since agent loops are mostly input.

## Not yet

- Runs by hand only. A scheduled run needs a private place to run it, model
  credentials and a spend limit.
- One model per run, through the model gateway's Anthropic and Gemini
  providers. OpenAI models need a provider of their own.
- Attacks are HTTP requests. No WebSocket or SSE steps yet, so a realtime
  finding must show up in an HTTP answer.
- Findings are filed as advisories by hand from `<id>.advisory.md`.
- The workers do not use the Swarm resource or the sandbox yet; the run is
  one process so it can start without a cluster of its own beyond the
  target.
