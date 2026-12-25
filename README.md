<div align="center">

<img src="docs/images/costblame-gotcha.png" alt="The Go gopher in a detective hat points a magnifying glass at the commit that caused a cloud cost spike: GOTCHA!" width="520">

# 💸 costblame

### `git blame`, but for your cloud bill.

**Every cost spike has a name on it. costblame finds it in seconds.**

[![Go 1.22+](https://img.shields.io/badge/Go-1.22+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)
[![Self-hosted](https://img.shields.io/badge/self--hosted-your%20infra%2C%20your%20data-blueviolet)](#faq)
[![LLM](https://img.shields.io/badge/LLM-optional%20%C2%B7%20any%20provider%20%C2%B7%20local%20OK-orange)](#narratives-any-llm-or-none)
[![Storage](https://img.shields.io/badge/storage-SQLite%20embedded-lightgrey?logo=sqlite)](#architecture--the-guided-tour)

</div>

---

Your bill spiked at 3am. Somebody's deploy did it. `costblame` tells you **which deploy, which change, and whose name is on it** — with a confidence score and a plain-English explanation, delivered to your team before anyone opens a billing dashboard.

One self-hosted Go binary. It watches your cloud spend, listens to your CI/CD pipeline, and runs a multi-factor scoring engine that connects cost anomalies to the deployments most likely to have caused them. No SaaS. No agents on your hosts. No data leaving your infrastructure.

```
 you            : "why is the bill up 145%?"
 costblame      : "PR #847 by @alice — provisioned concurrency on the
                   payment function, deployed 6h before the spike.
                   Confidence 0.86. Here's the revert suggestion."
 time elapsed   : 4 seconds
 dashboards open: 0
```

---

## Table of Contents

- [The Problem](#the-problem)
- [How It Works](#how-it-works)
- [Bring Your Own Everything](#bring-your-own-everything)
- [Architecture — the Guided Tour](#architecture--the-guided-tour)
- [Confidence Scoring](#confidence-scoring)
- [Anatomy of a Blame](#anatomy-of-a-blame)
- [Use Cases](#use-cases)
- [Quickstart](#quickstart)
- [Web UI](#web-ui)
- [CLI Reference](#cli-reference)
- [Configuration](#configuration)
- [REST API](#rest-api)
- [Adapter Setup](#adapter-setup)
- [Extending costblame](#extending-costblame)
- [FAQ](#faq)
- [Testing](#testing) · [Technology Stack](#technology-stack) · [License](#license)

---

## The Problem

Cloud bills spike. Everyone has seen it: serverless invocations explode overnight, a compute fleet doubles, a database starts scanning instead of querying. You open your billing dashboard and see the spike. Then the investigation begins.

| | Without costblame | With costblame |
|---|---|---|
| **Detection** | Someone notices the bill — days later | Anomaly flagged on the next poll, minutes after billing data lands |
| **Investigation** | 30–90 min of cross-referencing deploy logs, Git history, billing dashboards | Automatic — scored candidates ranked by evidence |
| **The answer** | "Probably something we shipped last week?" | *"PR #847 by @alice, 6h before the spike, confidence 0.86"* |
| **The follow-up** | A meeting | An email or Slack message with a suggested fix, and a one-click confirm/dismiss |
| **Next time** | Start from scratch | Confirmed blames sharpen future scoring |

That investigation tax is paid on *every single spike*. `costblame` pays it once — in code.

---

## How It Works

Six steps, fully automatic:

1. **Polls your cloud billing API** on a configurable interval. For each service, it computes a rolling 30-day baseline (median and MAD, so past spikes don't hide new ones) and flags spend that is a robust z-score above 3.5 over it as an anomaly.
2. **Ingests deploy events** from your CI/CD via webhooks, enriching each one asynchronously with PR metadata and changed file paths.
3. **Scores every deployment** from the 72 hours before the anomalous cost period through the end of that period on four independent, explainable factors. The weighted sum is the confidence score — no black box.
4. **Generates a narrative** — a 2–3 sentence plain-English explanation of what spiked, what probably caused it, and what to do next. Uses your LLM if you configure one, clean templates if you don't. **An LLM is never required.**
5. **Alerts your team** through every notifier you've configured — chat, incident tooling, or any HTTP endpoint.
6. **Takes feedback** through a REST API and terminal UI: confirm a blame and future scoring gets sharper; dismiss it and the false positive is remembered.

---

## Bring Your Own Everything

`costblame` is built around four small Go interfaces. Every external system is an adapter — use the built-in ones, or write your own in an afternoon.

| Slot | Interface | Built-in adapters | Swap in |
|------|-----------|-------------------|---------|
| 💸 Billing source | `collect.CostSource` | AWS Cost Explorer | Any cloud or FinOps platform with a cost API |
| 🚀 Deploy events | `collect.DeploySource` | GitHub Actions · GitLab CI · ArgoCD | Any CI/CD that can send a webhook |
| 🧠 Narratives | `narrative.Provider` | Anthropic · OpenAI · Ollama (local) · any OpenAI-compatible endpoint · template fallback | Any LLM provider — or none |
| 📣 Alerts | `notify.Notifier` | Email (SMTP) · Slack · generic outbound webhook | Anything that accepts an HTTP POST |

The correlation engine — the part that actually answers *"who did this?"* — depends only on these interfaces. It doesn't know or care which cloud, which CI, or which model you use.

### Filled in = switched on

You don't enumerate integrations anywhere — costblame inspects what's configured and acts accordingly. Every deploy source with a secret gets a webhook endpoint; every alert destination with credentials receives alerts; the LLM provider is auto-detected from whichever conventional env var is present:

```bash
GITHUB_WEBHOOK_SECRET=…   # → /webhooks/github goes live
GITLAB_WEBHOOK_SECRET=…   # → /webhooks/gitlab goes live
ANTHROPIC_API_KEY=…       # → narratives via the Anthropic API
OPENAI_API_KEY=…          # → …or via OpenAI
OLLAMA_HOST=…             # → …or via your local model. None set? Templates.
SLACK_BOT_TOKEN=…         # → alerts to Slack
```

That means a fully working deployment can be **zero YAML** — environment variables alone are enough.

---

## Architecture — the Guided Tour

The whole system is one process. Data flows top to bottom: the outside world feeds two collectors, everything meets in an embedded store, the correlation engine turns raw events into blame, and the results flow back out to humans and machines.

```
                       T H E   O U T S I D E   W O R L D

        cloud billing API                CI/CD pipelines          your team
       any provider with a          GitHub · GitLab · ArgoCD   chat · webhooks
     cost API (AWS built-in)         anything that can POST    API · terminal
                │                               │        (6) alerts & ▲
                │ (1) pull · every 6h           │ (2) push    answers │
                ▼                               ▼                     │
╔══════════════════════════════════════════════════════════════════════════════╗
║ COSTBLAME · one process · one binary · your infrastructure          ▲        ║
║                                                                     │        ║
║  ┌─────────────────────────┐  ┌──────────────────────────────┐      │        ║
║  │ COST COLLECTOR          │  │ DEPLOY RECEIVERS             │      │        ║
║  │ collect.CostSource      │  │ collect.DeploySource × N     │      │        ║
║  │                         │  │                              │      │        ║
║  │ · rolling 30-day        │  │ · POST /webhooks/<source>    │      │        ║
║  │   baseline per service  │  │ · signature check, then      │      │        ║
║  │ · robust z > 3.5 AND    │  │   202 Accepted in ~1 ms      │      │        ║
║  │   Δ ≥ 20%  ⇒  anomaly   │  │ · PR + changed files         │      │        ║
║  │                         │  │   enriched in background     │      │        ║
║  └────────────┬────────────┘  └───────────────┬──────────────┘      │        ║
║               │ CostSnapshot                  │ DeployEvent         │        ║
║               ▼                               ▼                     │        ║
║  ┌───────────────────────────────────────────────────────────┐      │        ║
║  │ (3) EMBEDDED STORE · SQLite · WAL · zero infra to operate │      │        ║
║  │                                                           │      │        ║
║  │      cost_snapshots ◄──── blame_edges ────► deploy_events │      │        ║
║  │               (the blame graph lives here)                │      │        ║
║  └─────────────────────────────┬─────────────────────────────┘      │        ║
║                                │ every poll tick                    │        ║
║                                ▼                                    │        ║
║  ┌───────────────────────────────────────────────────────────┐      │        ║
║  │ (4) CORRELATION ENGINE — answers "who did this?"          │      │        ║
║  │                                                           │      │        ║
║  │ for each anomaly nobody has blamed yet:                   │      │        ║
║  │   · collect every deploy from 72 h before → end of period │      │        ║
║  │   · score each (anomaly, deploy) pair on 4 factors:       │      │        ║
║  │       time 40% · service 30% · tags 20% · history 10%     │      │        ║
║  │   · <0.10 drop  ·  ≥0.10 keep as pending  ·  ≥0.65 act    │      │        ║
║  └─────────────────────────────┬─────────────────────────────┘      │        ║
║                                │ (5) high confidence ⇒ act          │        ║
║               ┌────────────────┴──────────────┐                     │        ║
║               ▼                               ▼                     │        ║
║  ┌─────────────────────────┐  ┌──────────────────────────────┐      │        ║
║  │ NARRATIVE GENERATOR     │  │ NOTIFIER FAN-OUT             │      │        ║
║  │ any LLM, hosted/local,  │─►│ notify.Notifier × N          │──────┤        ║
║  │ or template fallback    │  │ Slack · webhook · yours      │      │        ║
║  └─────────────────────────┘  └──────────────────────────────┘      │        ║
║                                                                     │        ║
║  ┌─────────────────────────────────────────────────────────────┐    │        ║
║  │ (6) REVIEW & FEEDBACK LOOP                                  │────┘        ║
║  │ REST API · /blame /anomalies /confirm /dismiss /healthz     │             ║
║  │ TUI · interactive blame timeline · costblame tui            │             ║
║  │                                                             │             ║
║  │ confirm ⇒ author+service history boosts future scores       │             ║
║  │ dismiss ⇒ false positive recorded, never re-alerted         │             ║
║  └─────────────────────────────────────────────────────────────┘             ║
╚══════════════════════════════════════════════════════════════════════════════╝
```

### ❶ The cost collector — *pull*

A `collect.CostSource` adapter polls your billing API on `cost.poll_interval` (default 6h; after a failed check it retries within minutes). The first check looks for spikes in the last 30 days, and a check after downtime covers the days it missed, still in one request. Spikes that had already ended by then, with no deploy nearby, are filed as closed and never alerted about. Tax, support, credits, refunds and one-off reservation fees are left out, because no deploy causes them and they land on one day of the month. For every service it sees, it maintains a rolling 30-day baseline of daily spend (days with no billing count as zero). The baseline uses the **median and the median absolute deviation (MAD)** rather than the mean and standard deviation: a past spike does not inflate it and hide the next one, and a perfectly flat history still has a usable spread (a floor derived from `anomaly_min_delta_pct` and `zscore_threshold`, so a flat series is flagged as soon as it rises by the minimum delta, and at least `sigma_floor_usd`), so $5/day jumping to $500 is caught, and so is a steady $1,000/day service rising 25%. A reading is flagged as an anomaly only when **both** conditions hold: the robust z-score exceeds `zscore_threshold` (default 3.5, the conventional cut-off for MAD scores) *and* the relative increase beats `anomaly_min_delta_pct` (default 20%). The double condition matters — the z-score catches statistically unusual jumps, while the minimum delta filters out "statistically unusual but who cares" noise on near-zero services. Services with fewer than `min_history_days` days of spend (default 7) are still *learning* and are never flagged; services that bill on fewer than half of the days are compared against their own billed days, so a normal run is not a spike. Set `same_weekday_baseline: true` to compare each day only with the same weekday, which suppresses weekly patterns such as a Saturday batch job. Anomalies land in the store as `CostSnapshot` rows with `is_anomaly = true`.

### ❷ The deploy receivers — *push*

Every configured `collect.DeploySource` gets its own endpoint at `POST /webhooks/<name>` on the shared HTTP server. Receivers follow a strict **two-phase pattern** designed to never make your CI/CD wait:

- **Phase 1 (synchronous, ~1ms):** verify the signature (HMAC-SHA256 for GitHub, token header for GitLab — both in constant time), then immediately return `202 Accepted`.
- **Phase 2 (background goroutine):** parse the payload, call back to the source API for PR title, author, labels, and changed file paths, infer which cloud services the change touches, and upsert the `DeployEvent`. The upsert merges enrichment into the existing row, so a slow PR-metadata fetch never loses the original event.

**One commit is one deploy.** A deploy's ID is derived from its repository and commit (for ArgoCD: app and revision), never from the delivery. Webhook redeliveries, several workflows finishing for the same commit, and the raw-then-enriched two-phase flow all land on one row, so a single merge can't show up as four competing blame candidates. Merging only fills blanks and never overwrites, and the deploy time keeps the *earliest* event — the moment the code first landed — so a later run on an old commit (a nightly scheduled scan, say) can't make a days-old change look freshly deployed. Re-deploying the exact same commit therefore isn't a new candidate; the code didn't change.

Events flow through a buffered channel. If the queue is full, the GitHub receiver answers `503` with `Retry-After` and queues nothing. The delivery then shows as failed under the webhook's *Recent Deliveries*, where it can be redelivered (UI or API); because IDs are deterministic, redelivery can't create a duplicate. The GitLab and ArgoCD receivers acknowledge first and drop (and log) when full.

### ❸ The embedded store

SQLite in WAL mode — chosen deliberately. costblame's write volume (a few rows per poll, one row per deploy) is trivially within SQLite's comfort zone, and an embedded store means the entire product is **one binary plus one file**. Nothing else to provision, patch, or pay for. Three tables carry everything: `cost_snapshots`, `deploy_events`, and `blame_edges` — the third being the actual blame graph, with each edge linking one anomaly to one deploy along with its score, factor breakdown, narrative, and status.

### ❹ The correlation engine

The brain. On every poll tick it asks one question: *are there anomalies nobody has blamed yet?* For each one it pulls every deploy in the preceding `lookback_window` (default 72h) and hands each `(anomaly, deploy)` pair to the scorer — a stateless, fully unit-tested function that returns four named factors and their weighted sum (see [Confidence Scoring](#confidence-scoring)). Then it triages by score: below `min_score_to_store` (0.10) the pair is discarded; up to `high_confidence_threshold` (0.65) it's stored as `pending` for humans to browse; at or above 0.65 the engine **acts** — step ❺.

The engine is built to be re-run safely. An edge is identified by its `(anomaly, deploy)` pair (a unique index enforces it), so scoring the same pair twice updates one row instead of inserting another. A still-`pending` edge is refreshed with the new score; an edge that has been alerted, confirmed or dismissed is never overwritten. Anomalies keep being re-scored (at most once every five minutes) for `correlation.rescore_window` (default 24h) after they are first scored, so a deploy webhook that arrives late, or PR enrichment that finally supplies the changed files, can still produce or upgrade a blame. Re-scoring with nothing new writes nothing, and a given anomaly is alerted about once — a stronger candidate that appears later is stored as `pending`, not announced again.

### ❺ Narrative + alert

Every alert about a likely cause comes with a 2–3 sentence explanation: what spiked, by how much, what the deploy changed, and what to check next. Without an LLM it is a fixed sentence that needs no network calls. With one (Anthropic, OpenAI, a local Ollama model, any OpenAI-compatible endpoint) it is written for that spike, and people can also press **Explain with AI** for any suspect in the UI. If the LLM is down or slow, the alert goes out on time with the fixed sentence. The result is sent through every configured `notify.Notifier` in turn; a failing notifier is logged and never stops the others. The alert links to the suspected pull request or commit: Slack links its name, and the webhook sends it as `change_url` (empty when costblame has no page to point at).

Alerts are delivered through an outbox that tracks each destination separately. If one is down it is retried with growing waits (from a minute up to an hour) for 48 hours, without holding up the others or making them repeat. A deploy is named once per spike, however many days the spike lasts. Delivery is at-least-once: a crash between sending and recording can repeat an alert.

Three more alerts don't depend on a deploy: a spike with no clear cause, a spike that has ended (with its total cost, and whether spend really came back down), and costblame being unable to read the bill. See [Alerts](#alerts-email-slack-anything).

### ❻ The feedback loop

This is what separates costblame from a dashboard: the system **learns from your verdicts**. Confirm an edge (API, or `enter` → confirm in the TUI) and that author/service pairing boosts the `historical_pattern` factor in every future investigation. Dismiss it and the false positive is recorded and never re-alerted. The blame graph becomes an institutional memory of which kinds of changes cost you money.

### Design choices worth knowing

- **Interfaces at every boundary.** The engine imports zero vendor SDKs. Each adapter lives in its own package and is selected at startup from config — which is why swapping clouds, CIs, or LLMs is a config change, not a fork.
- **No queue, no broker, no sidecar.** Goroutines and channels do the fan-in; SQLite does the durability. The deployment story stays: *run the binary*.
- **Fail open, degrade gracefully.** No LLM key? Templates. No notifier? Edges still stored and queryable. A webhook source floods? Shed load, keep serving.
- **stdlib HTTP** (Go 1.22 pattern routing) — no web framework to keep up with.

---

## Confidence Scoring

Every `(anomaly, deployment)` pair is scored by four independent factors. The weighted sum is the confidence score, capped at 1.0. **All four factors are visible on every blame edge** — nothing is hidden behind a model.

| Factor | Weight | How it's calculated |
|--------|--------|---------------------|
| `temporal_proximity` | **40%** | A deploy *during* the cost period scores 1.0 (0.5 if it landed in the last quarter of the period and had little time to accrue cost). For earlier deploys, a decay curve measured back from the period start: 1.0 within 2h, 0.85 within 6h, 0.60 within 24h, 0.30 within 48h, 0.10 within 72h, 0.0 beyond. Deploys after the period ended score 0 |
| `service_match` | **30%** | 1.0 if the deploy's inferred cloud services (from changed file paths) exactly match the anomalous service; 0.7 for a partial match; 0.0 for no match |
| `tag_match` | **20%** | Compares cost allocation tags (`team`, `env`) on the anomaly against the deployment's repository and environment metadata. **Skipped when the anomaly has no such tags** |
| `historical_pattern` | **10%** | Boosts the score if the same author has caused *confirmed* cost spikes on the same service before (capped at 4 prior incidents) |

**When a factor can't be evaluated it is skipped, not guessed.** Cost Explorer results carry no allocation tags unless you ask for them (see below), so by default `tag_match` is skipped and the other three weights are rescaled to sum to 100% (temporal 50%, service 37.5%, history 12.5%). Each blame edge shows the effective weights, so the numbers always add up to the score. An earlier version scored the missing tags as a neutral 0.5, which quietly added a fixed 0.10 to every score and capped the maximum at 0.90. Independently of the score, **an alert always requires a service match**: timing, tags and author history can add up to the threshold on their own (a prod deploy by a repeat offender from the right team, in the right hour), but then nothing links the deploy to the service that spiked. Such a candidate is stored as `pending`, and if another candidate has a service match and clears the threshold, that one is alerted instead.

#### Turning on `tag_match`

1. In the AWS Billing console, activate your team and environment tags as **cost allocation tags** (Billing → Cost allocation tags). Cost Explorer only returns tags that are activated, and only for usage after activation.
2. Tell costblame which AWS tag keys hold the team and the environment:

```yaml
cost:
  aws:
    tag_keys:
      team: Team            # the scorer role -> your AWS tag key
      env: Environment
```

When an anomaly is detected, costblame asks Cost Explorer which tag value the extra spend came from (the value whose spend *rose* the most, not the biggest spender) and records it on the anomaly as `team` / `env`. If the increase is mostly untagged spend, no tag is recorded: an unknown owner stays unknown.

The tags are then compared with the deploy, forgiving spelling: **environment** is read as a class, so `Production`, `prod`, `prd`, `live` and `payments-prod` are all production, while `preprod`, `pre-production` and `non-prod` are staging. It is compared only when both sides name a recognisable environment; an ArgoCD namespace such as `payments`, or `unknown`, means "can't tell" and is skipped, not counted as a mismatch. A staging deploy blamed for production spend *is* a real mismatch and scores against the deploy. **Team** only corroborates: the tag is matched against the repository's name (`acme/checkout-payments-api` is `checkout-payments`, `checkout` or `payments`) or a team label, and a match counts in the deploy's favour, but a team that doesn't match is not held against it, since teams don't always name their repositories after themselves. If nothing can be compared, the factor is skipped and the other weights are rescaled, so turning tags on can never cost a correct alert its score through spelling alone. Detection itself is unchanged and stays per service; tags only annotate anomalies, so each service still has one baseline and one snapshot per day.

Cost Explorer allows two `GroupBy` entries, so each role costs **one extra Cost Explorer request per poll while an anomaly exists** (about $0.01 each; none when there is no anomaly). A tag query that fails is logged and ignored, and `tag_match` is skipped as before.

**Thresholds:**

- `score < 0.10` — discarded, not stored
- `0.10 ≤ score < 0.65` — stored as a `pending` blame edge, no alert
- `score ≥ 0.65` **and a service match** — narrative generated, alert sent, status set to `resolved` (one alert per anomaly)

### Service inference from file paths

Changed files are mapped to billable cloud services using a pattern table that lives in `internal/correlate/service_map.go` — extend it to match your infra layout and provider.

**Service names are matched by identity, not spelling.** AWS Cost Explorer reports display names (`Amazon Elastic Compute Cloud - Compute`, `AWS Lambda`, `Amazon Simple Storage Service`, `EC2 - Other`), while people write product codes (`AmazonEC2`, `AWSLambda`) or short names (`ec2`, `lambda`, `s3`). All of these are recognised as the same service, ignoring case, spacing and punctuation, so a deploy that touches `terraform/lambda/` matches a spike on `AWS Lambda`. Services the table does not know still match when they differ only in case, spacing or punctuation, and a name contained in the spiking service's name (at least three characters) is a partial match.

The default patterns:

| File path pattern | Inferred service |
|---|---|
| `terraform/lambda/`, `lambda/` | serverless functions |
| `terraform/ecs/`, `Dockerfile` | container compute |
| `terraform/rds/`, `terraform/aurora/` | managed relational DB |
| `terraform/s3/`, `s3_*` | object storage |
| `terraform/dynamodb/`, `dynamo*` | NoSQL DB |
| `k8s/`, `kubernetes/`, `helm/` | managed Kubernetes |
| `terraform/ec2/`, `terraform/alb/` | VMs / load balancing |

### What each source can tell the scorer

The service match is worth 30% of a score, and **a deploy with no service match cannot reach the 0.65 alert threshold** (its best possible score is 0.625). So what a source can learn about a deploy decides whether it can ever alert:

| Source | PR / author | Changed files → services | Without extra setup |
|---|---|---|---|
| GitHub | PR number, title, author, labels; the commit's author when there was no PR (needs `sources.github.token`) | The PR's or commit's file list (needs the token) | No token: only a `correlation.service_map` rule |
| GitLab | MR number, title and author (needs `sources.gitlab.token`); otherwise the pipeline's user, then the commit author | The commit's diff via the API (needs `sources.gitlab.token`, `read_api`) | No token: only a `correlation.service_map` rule |
| ArgoCD | none — a sync event carries no author or PR | none — a sync event carries no files | Only a `correlation.service_map` rule |

`costblame serve` logs a warning at startup for any enabled source that has neither a token nor a rule, since its deploys would be stored but could never alert.

#### Service map

A service-map rule assigns services to every deploy from a repository or ArgoCD application, whatever it changed. Put it in `costblame.yaml` (it is not available as an environment variable):

```yaml
correlation:
  service_map:
    - match: acme/payments-api        # repository path (GitHub/GitLab), ArgoCD app name, or repo URL
      services: [AWS Lambda, DynamoDB]
    - match: acme/data-*              # * matches any run of characters, including "/"; case is ignored
      services: [s3]
    - match: payments                 # an ArgoCD application name
      services: [lambda, RDS]
  path_patterns:                      # extra file-path rules, checked before the built-in ones
    - pattern: services/billing/
      service: DynamoDB
```

Service names can be written as Cost Explorer display names, product codes or short names — see [service names](#service-inference-from-file-paths) above. For ArgoCD, a rule may match the application name, the repository URL or its `owner/repo` path. Rules combine with what files reveal: a deploy's services are the union of both. Rules that could never match (an empty `match`, no `services`) are rejected at startup.

---

## Anatomy of a Blame

A real run, end to end. (This example uses the default adapter stack — swap any layer and the flow is identical.)

```
1. PR #847 by alice merges to main
         │
         ▼
2. CI pipeline completes → webhook hits POST /webhooks/github
         │
   ┌─────┴───────────────────────────────────────┐
   │  costblame validates the HMAC signature     │
   │  → HTTP 202 Accepted (immediately)          │
   │  → background enrichment: PR title, author, │
   │    labels, changed file paths               │
   │  → DeployEvent stored                       │
   └─────────────────────────────────────────────┘
         │
3. (Next morning) the billing API shows
   serverless compute: $380 today vs $155 yesterday (+145%)
         │
         ▼
4. costblame's next poll catches it
   → robust z-score = 3.8 (> 3.5 threshold)
   → CostSnapshot saved with is_anomaly = true
         │
         ▼
5. Correlation engine picks up the unblamed anomaly
   → queries deploys in [spike - 72h, spike]
   → finds PR #847 (alice, 6h before the spike)
         │
         ▼
6. The scorer shows its work:
   temporal_proximity : 0.85  (6h window)   × 0.500 = 0.425
   service_match      : 1.00  (exact match) × 0.375 = 0.375
   tag_match          : skipped (the anomaly has no tags; weights rescaled)
   historical_pattern : 0.50  (2 prior)     × 0.125 = 0.063
                                              ─────────
                                    TOTAL:      0.86  ✓
         │
         ▼
7. Score 0.86 ≥ 0.65 → high confidence
   → narrative generated:
     "Cost for serverless compute increased 145% (USD 155 → USD 380)
      on Jun 10. PR #847 (feat: enable provisioned concurrency) by
      @alice, deployed 6 hours before the spike, is the most likely
      cause. Review the concurrency settings on the payment-processor
      function and consider reverting if the increase is unintended."
         │
         ▼
8. Alert lands in the team channel. BlameEdge → "resolved".
   Total human effort so far: zero.
```

---

## Use Cases

**FinOps & cost control** — Close the loop between engineering actions and billing outcomes. Every cost spike gets a named owner, so conversations with teams start from evidence instead of guesswork.

**Platform engineering** — You own the cloud account; when costs spike, everyone asks you what happened. Answer immediately: *"It was PR #847 by Alice — she enabled provisioned concurrency on the payment function at 14:32."*

**Incident response** — Cost spikes are often symptoms: a runaway retry loop, a misconfigured autoscaler, a query plan regression. `costblame` shortens the path from *"the bill is high"* to *"we know why."*

**Cost-aware engineering culture** — When deploys are tracked against cost impact, engineers start thinking about cost at code review time. Cost becomes a first-class metric alongside latency and error rate.

**Pipeline automation** — Build cost gates into CI/CD: query the REST API after each deploy, post the result as a PR comment, or roll back automatically when a deploy blows past a threshold.

---

## Quickstart

### Prerequisites

- Docker + Docker Compose (or Go 1.22+ and `gcc` for a local build — CGO is required for SQLite)
- Read access to your cloud's cost API (see [Adapter setup](#adapter-setup))
- A URL your CI/CD system can reach for webhooks (ngrok works for local dev)

### Run with Docker Compose

```bash
# 1. Clone and configure
git clone https://github.com/prem0x01/costblame
cd costblame
cp .env.example .env
cp costblame.example.yaml costblame.yaml
$EDITOR .env           # credentials for the adapters you use
$EDITOR costblame.yaml # optional — env vars alone are enough

# 2. Start (migrations run first, then the daemon)
docker compose up

# 3. Local dev with an ngrok tunnel (so your CI/CD can reach you)
docker compose --profile dev up
```

The init container runs `costblame migrate` to apply the schema, exits 0, and then the main container starts. If migration fails, the main service never starts.

### Run locally

```bash
go install github.com/prem0x01/costblame/cmd/costblame@latest
cp costblame.example.yaml costblame.yaml && $EDITOR costblame.yaml
costblame migrate   # apply schema
costblame serve     # start the daemon
costblame tui       # terminal UI (separate terminal)
costblame report    # print the blame table to stdout
```

### First run: guided setup

You do not need to write a config file to get started. Start costblame and open it in a browser:

1. **Create the first administrator.** Open the link that `costblame serve` prints in its log. It carries a one-time setup token and fills it in for you (see [Authentication](#authentication)).
2. **Connect your cloud bill.** The page walks through creating a read-only AWS key, with commands to copy, or through using the server's own AWS access (an IAM role or `AWS_*` variables). **Save & test connection** reads the bill and shows what it found, or says in plain words what is wrong. The last 30 days appear on Home straight away. Each check makes at least three Cost Explorer requests, which AWS bills at about $0.01 each; raise `cost.poll_interval` (default `15m`) to check less often.
3. **Connect where you deploy.** Pick GitHub Actions, GitLab CI or ArgoCD and follow the steps on its page: costblame creates the webhook secret and shows the exact values to paste. The page updates by itself when the first event arrives, and only then does the step count as done: a source is *connected* once a delivery that passed its signature or token check has been received.
4. **Optional:** email or Slack alerts (with a test message) and an AI provider (with a sample explanation).

Until steps 2 and 3 are complete, Home shows them as a checklist with the next one highlighted. Everything takes effect immediately; there is no restart.

**Just looking?** Choose **See a demo** in the sidebar. It opens a sample workspace (a made-up company with a month of spend, a few spikes and the deploys behind them) where you can confirm and dismiss freely. The demo lives in memory, apart from your database: nothing in it reaches your real pages, the API, the audit log or an alert.

**Where the settings live.** Values you enter are stored in the database. Secrets (tokens, API keys, webhook secrets) are encrypted with AES-256-GCM, bound to the field they belong to. They are never shown again, except webhook secrets, which an administrator can see because they must be pasted into another system. The key comes from `COSTBLAME_SECRET_KEY` (32 random bytes, base64) if set; otherwise costblame creates `costblame.key` (mode `0600`) next to the database. Be clear about what this buys you: with the default key file, the key sits beside the data (in Docker, on the same volume), so it protects a copy of the database file taken on its own, not a compromised host. Set `COSTBLAME_SECRET_KEY` from a secret store to separate them. If the key is lost, the setup page asks you to enter those secrets again; nothing crashes.

**Config files still win.** Anything set in `costblame.yaml` or the environment (including the conventional `GITHUB_TOKEN`, `SLACK_BOT_TOKEN`, `ANTHROPIC_API_KEY`, …) keeps working exactly as before. A section with any such value is shown as *set by your config file or environment* and is read-only in the UI, so a setting never has two sources. Only the connection settings are in the UI; tuning (`correlation.*`, `service_map`, `tag_keys`) stays in the config file.

**Existing installs.** costblame has always started an AWS poller with the default AWS credentials, and still does, so a server with an IAM role keeps collecting and step 1 shows as connected after the first successful collection. Home shows the remaining steps next to the data you already have.

### Upgrading

`costblame serve` and `costblame migrate` apply schema migrations automatically, each inside a transaction. **Back up the database first** (copy `costblame.db`, including any `-wal`/`-shm` files, or run `sqlite3 costblame.db ".backup costblame.bak"`). Migration `003` merges duplicate blame edges, keeping one that a human reviewed, and deletes the extra rows; it also backfills alert bookkeeping so alerts that were already handled are not re-sent after the upgrade.

---

## Web UI

The server also serves a browser UI on the same port, behind a sign-in (see [Authentication](#authentication)):

| Page | What it shows |
|---|---|
| **Home** (`/`) | The setup steps that are left, then the open spikes with their top suspect, what the ones still running add to the bill each day, where the month is heading, and the last 30 days of spend by day and by service. |
| **Spikes** (`/anomalies`) | Every flagged cost spike with its status, whether it is still running, what it has cost so far, suspects and best score; filter tabs (`?state=`) with counts. |
| **Spike** (`/anomalies/{id}`) | What happened, what probably caused it, and your decision: **every suspect deploy ranked by confidence, with Confirm and Dismiss on each**, including low-confidence ones. The chart carries on after the spike, so you can see whether a fix worked. A spike no deploy caused can be **closed with a reason**, and reopened. |
| **Services** (`/services`, `/services/{name}`) | Every service with its normal day and its week against the week before; and one service in full: 90 days of spend, its spikes and their causes, and the deploys that touched it. |
| **Suspects** (`/blame`, `/blame/{id}`) | Every suspect across spikes, and one suspect in full: the explanation, the deploy, and each score factor with its weight. |
| **Deploys** (`/deploys`) | The deploys costblame has been told about, and which cloud services each one touches. |
| **Setup** (`/setup`) | The guided setup, and afterwards the state of every connection. Administrators change settings; members see the status read-only. |
| **Guide** (`/guide`) | How costblame works, what to do with a spike, how scores add up, and what to check when something looks wrong. |
| **Demo** (`/demo`) | The same pages over sample data, labelled as such. |

Lists show the newest 50 rows and say how many match, so a truncated list is never mistaken for the whole story. The UI has no paging yet (tracked in #22); the API pages with `?limit=` and `?offset=`. After you Confirm or Dismiss a row, only that row updates: the state badge and counts elsewhere on the page refresh on reload.

---

## CLI Reference

| Command | What it does |
|---|---|
| `costblame serve` | Run the full daemon: cost poller, webhook receivers, correlation engine, REST API |
| `costblame migrate` | Apply database migrations and exit — designed for init containers |
| `costblame report [-n 20]` | Print recent blame edges as a table (great in CI jobs and cron mails) |
| `costblame tui` | Open the interactive terminal UI |

Global flag: `-c, --config <file>` — config file path (default: `costblame.yaml`, also searched in `~/.costblame/` and `/etc/costblame/`).

**TUI keys:** `↑/↓` navigate · `enter` drill into an edge · `esc` back · `r` refresh · `q` quit.

---

## Configuration

Everything lives in `costblame.yaml` **or** environment variables — env wins, and env alone is sufficient. Each section selects a provider; adapter-specific settings sit in a matching sub-section, so swapping providers is a one-line change.

```yaml
cost:
  provider: aws                 # billing adapter — implement collect.CostSource to add more
  poll_interval: 6h             # each check is a billed request; AWS updates the data up to three times a day
  lookback_days: 30             # baseline window (days)
  zscore_threshold: 3.5         # robust (median/MAD) z-score that counts as a spike
  min_history_days: 7           # days with spend needed before a service can be flagged
  same_weekday_baseline: false  # compare with the same weekday only
  sigma_floor_usd: 1.0          # smallest spread used; stops pennies on tiny services flagging
  anomaly_min_delta_pct: 20.0   # ignore spikes smaller than this
  aws:                          # settings for the selected provider
    region: us-east-1
    # Charge types (Cost Explorer RECORD_TYPE) left out of every figure. These are
    # the defaults; [] counts everything.
    exclude_charge_types: [Tax, Support, Credit, Refund, Upfront, RIFee, "Recurring reservation fee", SavingsPlanUpfrontFee]
    spike_details: true         # one extra request per spike, to see what went up inside the service

server:
  api_token: ""                 # machine token for scripts calling /api; blank = generated at startup (see logs)
  public_url: ""                # e.g. https://costblame.example.com, for links in alerts
  secure_cookies: false         # set true behind an HTTPS proxy so the session cookie is marked Secure

auth:                           # browser sign-in (see Authentication)
  session_ttl: 168h             # a login lasts at most this long (7 days)
  idle_timeout: 12h             # ...and ends sooner if unused for this long
  bootstrap_token: ""           # first-run setup token; blank = generated and printed at startup

database:
  driver: sqlite
  dsn: /data/costblame.db

sources:                        # CI/CD adapters — filled in = enabled
  github:
    webhook_secret: "your-secret"
    token: ""                   # optional — enables PR enrichment
    deploy_workflows: []        # e.g. ["Deploy", "release.yml"]; empty = any push-triggered run on main
  gitlab:
    webhook_secret: ""          # set to enable /webhooks/gitlab
    token: ""                   # optional, read_api — fetches each commit's changed files
    base_url: https://gitlab.com   # set for self-managed GitLab
  argocd:
    enabled: false              # explicit opt-in
    token: ""                   # required — ArgoCD sends it as "Authorization: Bearer <token>"

llm:                            # optional — template narratives without it
  provider: ""                  # anthropic | openai | ollama | none | "" (auto-detect)
  api_key: ""                   # or the provider's conventional env var
  model: ""                     # empty = provider default
  base_url: ""                  # any OpenAI-compatible endpoint, hosted or local

notify:                         # every configured destination gets the alert
  slack:
    bot_token: "xoxb-..."
    channel: "C0EXAMPLE"
    signing_secret: ""          # adds Confirm / Dismiss buttons; see Integrations
    min_confidence: 0.65
  email:                        # any SMTP server
    host: "smtp.example.com"
    port: 587
    security: auto              # auto (TLS on 465, STARTTLS otherwise), tls, starttls or none
    username: ""                # blank = no sign-in
    password: ""
    from: "costblame@example.com"
    to: ["team@example.com"]
  rules:                        # what to alert on besides "this deploy probably did it"
    unexplained: true           # spikes no deploy explains...
    min_extra_usd: 25           # ...costing at least this much more than a usual day
    spike_over: true
    check_failed: true          # the bill can't be read
    weekly: false               # a summary of each week, on Tuesday
  webhook:                      # escape hatch for any other tool
    url: "https://example.com/hooks/costblame"
    min_confidence: 0.65

correlation:
  interval: 1m                  # how often new anomalies are scored (cheap, local)
  lookback_window: 72h
  rescore_window: 24h           # keep re-scoring an anomaly this long, so late deploys/enrichment count (0 = off)
  high_confidence_threshold: 0.65
  min_score_to_store: 0.10
```

See [`costblame.example.yaml`](costblame.example.yaml) for the fully commented version.

### Environment variable reference

Any YAML key maps to `COSTBLAME_<SECTION>_<KEY>` (dots become underscores): `COSTBLAME_COST_PROVIDER`, `COSTBLAME_LLM_MODEL`, `COSTBLAME_NOTIFY_WEBHOOK_URL`, `COSTBLAME_DATABASE_DSN`, and so on. On top of that, costblame honors the conventional variables each ecosystem already uses:

| Variable | Effect |
|---|---|
| `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` / role | Credentials for the AWS billing adapter (standard SDK chain) |
| `ANTHROPIC_API_KEY` | Narratives via the Anthropic API |
| `OPENAI_API_KEY`, `OPENAI_BASE_URL` | Narratives via OpenAI or any compatible host |
| `OLLAMA_HOST` | Narratives via a local Ollama server |
| `GITHUB_WEBHOOK_SECRET`, `GITHUB_TOKEN` | Enables the GitHub source (secret required; token adds PR enrichment) |
| `COSTBLAME_SOURCES_GITHUB_DEPLOY_WORKFLOWS` | Comma-separated workflows that count as deploys, e.g. `Deploy,release.yml` |
| `GITLAB_WEBHOOK_SECRET`, `GITLAB_TOKEN` | Enables the GitLab source; the token (`read_api`) adds changed-file enrichment |
| `ARGOCD_WEBHOOK_TOKEN` | Bearer token ArgoCD must send (required to enable the ArgoCD source) |
| `COSTBLAME_SERVER_API_TOKEN` | Token for scripts calling `/api` (generated at startup if unset) |
| `COSTBLAME_SERVER_SECURE_COOKIES` | `true` when TLS is terminated in front of costblame |
| `COSTBLAME_AUTH_BOOTSTRAP_TOKEN` | Fixed first-run setup token (generated and logged if unset) |
| `COSTBLAME_SECRET_KEY` | Key (32 random bytes, base64) that encrypts secrets saved in the setup UI; a key file next to the database is used if unset |
| `SLACK_BOT_TOKEN`, `SLACK_CHANNEL` | Enables Slack alerts |
| `SLACK_SIGNING_SECRET` | Adds working Confirm / Dismiss buttons to Slack alerts |
| `COSTBLAME_NOTIFY_EMAIL_HOST`, `_PORT`, `_USERNAME`, `_PASSWORD`, `_FROM`, `_TO` | Enables email alerts; `_TO` is comma-separated |
| `COSTBLAME_SERVER_PUBLIC_URL` | Address people use to open costblame, for links in alerts |
| `COSTBLAME_COST_POLL_INTERVAL` | How often to check the bill, e.g. `12h` (default `6h`) |

Explicit config (YAML or `COSTBLAME_*`) always wins over conventional fallbacks.

---

## REST API

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/blame` | List blame edges, newest first. `?status=` takes a comma-separated list of `pending`, `resolved`, `confirmed`, `dismissed`, `all`, or `active` (the default: everything except dismissed, **including pending**); `?limit=` (default 20, max 200) and `?offset=` page it |
| `GET` | `/api/blame/:id` | Get a single blame edge by its edge ID |
| `POST` | `/api/blame/:id/confirm` | Mark edge as confirmed (boosts historical scoring) |
| `POST` | `/api/blame/:id/dismiss` | Mark edge as dismissed (false positive) |
| `GET` | `/api/anomalies` | List every cost anomaly with its `state`, `edge_counts` and best `top_score`. `?state=` takes a comma-separated list of `candidates`, `resolved`, `unblamed`, `confirmed`, `dismissed`, `closed`, or `all` (default); `?limit=` (default 50, max 200) and `?offset=` page it |
| `GET` | `/api/anomalies/:id/blame` | List every candidate blame edge for one anomaly, best first |
| `GET` | `/healthz` | Health check — returns `ok` (no auth) |

### Anomaly states

Each anomaly is in exactly one state, summarising its candidate blame edges and whether someone closed it (a confirmed edge outranks a closed spike, which outranks an alerted edge, which outranks unreviewed candidates):

| State | Meaning |
|---|---|
| `candidates` | Deploys were found but none was confident enough to alert (every edge is `pending`). These are the most common outcome and the ones worth a look. |
| `resolved` | The top candidate scored above the alert threshold and an alert was sent. |
| `confirmed` | A person confirmed one of the candidates. |
| `dismissed` | Every candidate was dismissed as a false positive. |
| `closed` | A person closed it in the UI with a reason other than a deploy. It is no longer scored or alerted about. costblame does this itself for spikes that were over before it first looked. |
| `unblamed` | No deploy in the lookback window scored high enough to keep. |

Unknown `status` or `state` values return `400` with the accepted values, and empty pages are `[]`, never `null`. Before this, an anomaly whose only edges were pending dropped out of `/api/anomalies` (which listed only anomalies with *no* edges) and out of `/api/blame` (resolved and confirmed only), so it could not be reviewed anywhere. `GET /api/anomalies` used to return only the unblamed ones; use `?state=unblamed` for that.

### Authentication

People sign in with a **username and password**; scripts use an **API token**.

**First run.** While no user exists, every page redirects to `/setup-admin`. The page asks for a one-time setup token, which `costblame serve` prints in its log (as part of a link that fills it in), and creates the first administrator, who is signed in straight away. Once an administrator exists `/setup-admin` returns `404`. Set `auth.bootstrap_token` if you want to choose the token (for example to provision it from a secret store).

**Roles.** An *administrator* can do everything, plus manage users (`/admin/users`: create, change role, disable or enable, reset a password) and read the audit log (`/admin/audit`). A *member* can use the product and review blame (confirm or dismiss), and manage their own account at `/account` (change password, see and sign out their sessions). The last active administrator cannot be demoted or disabled.

**Who did what.** Confirming or dismissing a blame edge records the reviewer and time on the edge. Sign-ins (and failed or throttled attempts), logouts, user and password changes and reviews go to the audit log. Passwords and tokens are never recorded.

**Sessions and passwords.** Passwords are hashed with argon2id (at least 12 characters). A session is an opaque random token in an `HttpOnly`, `SameSite=Lax` cookie; only its SHA-256 is stored, so a leaked database cannot be replayed. Sessions end after `auth.session_ttl`, after `auth.idle_timeout` of inactivity, on sign-out, and immediately when a user is disabled; changing or resetting a password signs that user out everywhere else. Repeated failed sign-ins are throttled per account and per address, and an unknown user takes the same time as a wrong password. The cookie is marked `Secure` on HTTPS requests, or always with `server.secure_cookies: true` — set that when a proxy terminates TLS (costblame does not trust `X-Forwarded-Proto`). Do not set it if you reach costblame over plain HTTP from another machine: the browser discards a `Secure` cookie there and you would be sent back to the sign-in page. (`http://localhost` is fine either way.) State-changing requests that a browser marks as cross-site are rejected (CSRF protection), including the sign-in form; scripts and `curl` are unaffected. Behind a reverse proxy, forward the original `Host` header so the same-origin check matches.

**API token.** `/api/*` also accepts the token (`server.api_token` / `COSTBLAME_SERVER_API_TOKEN`) as a bearer token or as the password of HTTP Basic auth, so existing scripts keep working. It authenticates only `/api`; it does not open the web UI or the admin routes, and reviews made with it appear as `api-token`. If no token is configured, `costblame serve` generates one at startup and prints it, so a fresh install is never left open.

```bash
curl -H "Authorization: Bearer $COSTBLAME_SERVER_API_TOKEN" http://localhost:8080/api/blame
```

**Locked out?** With shell access to the host, set a new password directly in the database (this also signs the user out everywhere and is audited):

```bash
read -rs PW && printf '%s\n' "$PW" | costblame user reset-password alice
```

> **Upgrading from the single-token UI:** the web UI no longer accepts the API token through a browser Basic-auth prompt. After upgrading, open the UI, follow the redirect to `/setup-admin` and create the first administrator using the setup token from the log. `/api` scripts need no change.

Webhook receivers (`POST /webhooks/<source>`), `/healthz` and `/static/*` need no token — the receivers verify their own signatures or tokens (below). They are mounted on the same port for every enabled source.

---

## Adapter Setup

Setup notes for the adapters that ship in the box. Using something else? See [Extending costblame](#extending-costblame).

### Billing: AWS Cost Explorer

Minimum IAM policy:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Action": ["ce:GetCostAndUsage"],
      "Resource": "*"
    }
  ]
}
```

Credentials come from the standard SDK chain (env vars, shared config, IAM role / instance profile — prefer roles in production).

**What it costs.** AWS charges about $0.01 per Cost Explorer request. A check normally makes one request, so the default of every 6 hours is about $1.20 a month. Each spike adds one request, to see which kinds of usage went up inside the service (more if AWS splits a long answer over pages, and again if AWS later corrects that day by over 10%); `spike_details: false` turns that off. Each `tag_keys` role adds a request per check while an anomaly exists. Each restart and each **Check again** in the UI is also a check.

**What is left out.** Tax, support, credits, refunds, and upfront and monthly reservation fees are excluded, so totals are lower than your invoice. Change the list with `cost.aws.exclude_charge_types`. The names are Cost Explorer `RECORD_TYPE` values; list the ones in your account with `aws ce get-dimension-values --dimension RECORD_TYPE --time-period Start=2026-01-01,End=2026-02-01`. If AWS refuses the filter, costblame logs a warning and counts every charge.

Only daily data is supported. `granularity: HOURLY`, which earlier versions accepted, is now refused with an error.

### Deploy events: GitHub Actions

1. Repo → **Settings → Webhooks → Add webhook**
2. Payload URL: `https://your-host:7890/webhooks/github`
3. Content type: `application/json`
4. Secret: the value of `sources.github.webhook_secret` (or `GITHUB_WEBHOOK_SECRET`)
5. Events: select **Workflow runs**, and optionally **Deployment statuses**

Set `sources.github.token` (or `GITHUB_TOKEN`) to enable PR metadata and changed-file enrichment. A fine-grained token needs read-only access to **Pull requests** and **Contents** (the second is for commits pushed without a PR). Without a token, deploys are still recorded but carry no PR, author or changed files, so they can't match a service or an author — scores for them stay low.

**Tell costblame which workflow is your deploy.** By default every successful, push-triggered run on `main`/`master`/`release/*`/`deploy/*` counts as a deploy — one per commit, so CI, lint and deploy runs for the same merge don't multiply, but the recorded time is whichever finishes first. For precise deploy times set `sources.github.deploy_workflows` (or `COSTBLAME_SOURCES_GITHUB_DEPLOY_WORKFLOWS="Deploy,Release"`). Entries match a workflow's name or file path, case-insensitively, with `*` globs, so `deploy.yml` keeps working if the workflow is renamed.

Whatever the filter, these are never deploys: `schedule` and `pull_request*` triggered runs, failed or cancelled runs, and runs on other branches. `deployment_status` events count only when the deployment succeeded and its environment looks like production (`production`, `prod-eu`, `live`; not `preprod`, `non-prod` or `staging`) — a staging deploy of the same commit must not set the deploy time. A deploy workflow chained off CI with `on: workflow_run` is supported.

### Deploy events: GitLab CI

1. Project → **Settings → Webhooks**
2. URL: `https://your-host:7890/webhooks/gitlab`
3. Secret token (not Signing token): the value of `sources.gitlab.webhook_secret` (or `GITLAB_WEBHOOK_SECRET`)
4. Trigger: **Pipeline events**

Successful pipelines on `main`/`master`/`release/*`/`deploy/*` branches are treated as deploys. Scheduled and merge request pipelines are not. The deploy time is when the pipeline finished.

Set `sources.gitlab.token` (or `GITLAB_TOKEN`) to a token with `read_api` scope, and `sources.gitlab.base_url` for a self-managed instance. Each deploy's changed files are then fetched from the commit's diff (up to 1,000 files) and mapped to services. The merge request and its author are looked up too, because GitLab's event only names whoever pressed merge. Without a token, add a [service-map rule](#service-map) or GitLab deploys cannot match a service.

### Deploy events: ArgoCD

Set `sources.argocd.enabled: true` and `sources.argocd.token` (or `ARGOCD_WEBHOOK_TOKEN`), then point an ArgoCD notification webhook at `https://your-host:7890/webhooks/argocd` with the header `Authorization: Bearer <token>`. Without a token the receiver is not mounted — an open endpoint would let anyone inject fake deploys and frame an author.

The setup page in the UI shows the exact ConfigMap entries. If you write your own trigger, use `oncePer: app.status.operationState.finishedAt`: with `app.status.sync.revision` ArgoCD can fire when it first sees a new commit, before that commit is deployed.

A sync event carries no changed files, author or PR, so ArgoCD deploys can only match a service through a [service-map rule](#service-map) on the application name or repository. Without one they are stored as candidates but can never reach the alert threshold.

### Narratives: any LLM, or none

Leave `llm.provider` empty and costblame auto-detects from your environment:

| You set | costblame uses |
|---|---|
| `ANTHROPIC_API_KEY` | the Anthropic API |
| `OPENAI_API_KEY` (and optionally `OPENAI_BASE_URL`) | OpenAI, or any compatible host |
| `OLLAMA_HOST` | your local Ollama server |
| `llm.base_url` | any OpenAI-compatible endpoint — Groq, Mistral, OpenRouter, vLLM, LM Studio, … |
| nothing | clean template narratives — no LLM calls, ever |

Pin a provider explicitly with `llm.provider` and override the model with `llm.model` (or `COSTBLAME_LLM_MODEL`). In the UI it is under **Alerts & AI → AI-written explanations**, with a sample to check that it works.

The LLM only writes the explanation. Finding spikes, scoring deploys and deciding whether to alert never use it. For each explanation it receives the service, its costs and cost tags, and what went up inside it (usage types, regions and their costs). When a deploy is a suspect it also receives the pull request's number, title, author and team, the repository, environment and deploy time, up to five changed file names, and the reasons for the score. It never receives code or credentials.

A spike that no deploy explains can be explained too, from what went up inside the service. The AI is told to call that a possibility, not a cause.

Pull request titles are written by anyone who can open one, so they are passed as data and not as instructions, and a reply containing a link, a web address, a mention or markup is thrown away. That stops a hostile title from putting a link in your alerts; it can't guarantee that the wording is right. Explanations are marked as written by AI, and `narrative_by` in the API names the provider.

### Alerts: email, Slack, anything

| Alert | `event` | Sent when |
|---|---|---|
| Likely cause | `cost_spike` | A service spiked and a deploy that touched it scores 65% or more |
| No clear cause | `cost_spike_unexplained` | A spike costs at least `min_extra_usd` more than a usual day and nothing explains it 30 minutes after it was found |
| It's over | `cost_spike_over` | The cost has been back down for two days. If instead it stays up, one alert with `settled: true` says so, and another follows if it comes down later |
| Bill can't be read | `cost_check_failed` | Checks that used to work have failed for 30 minutes |
| Bill can be read again | `cost_check_restored` | A check works after that |
| Your week | `weekly_summary` | Off by default (`notify.rules.weekly`). Once a Monday-to-Sunday week is completely billed, normally on Tuesday |

**Alerts & AI** in the UI lists recent alerts and whether each destination got them.

#### Email

Any SMTP server works; the setup page has a test button. Connections are encrypted: TLS on port 465, STARTTLS on every other port. If the server doesn't offer encryption, costblame refuses to send unless you set `security: none`, which is meant for a relay on your own network. Gmail needs an [app password](https://support.google.com/accounts/answer/185833), and Amazon SES needs its own SMTP credentials, not your AWS keys.

#### Slack

Slack uses a bot token + channel ID.

To confirm or rule out a suspect from the alert itself, Slack must be able to reach costblame over HTTPS:

1. In your Slack app, open **Interactivity & Shortcuts**, turn it on, and set the Request URL to `https://your-host/webhooks/slack`
2. Under **Basic Information**, copy the **Signing Secret** into the setup page, or set `SLACK_SIGNING_SECRET`

Alerts have buttons only when the signing secret is set. Anyone in the channel can use them. The verdict is recorded as `name (Slack)` and written to the audit log, and a click never overturns a decision someone already made.

#### Everything else

For every other tool — incident management, ticketing, a custom dashboard — point `notify.webhook.url` at any HTTPS endpoint and you'll receive every alert as JSON. Check `event`, since only `cost_spike` has a deploy:

```json
{
  "event": "cost_spike",
  "title": "Cost spike: AWS Lambda (+145%)",
  "edge_id": "…",
  "service": "…",
  "delta_pct": 145.0,
  "amount_usd": 380.0,
  "pr_number": 847,
  "pr_author": "alice",
  "change_url": "https://github.com/acme/api/pull/847",
  "confidence_score": 0.86,
  "narrative": "…",
  "detected_at": "2026-06-10T14:32:00Z",
  "url": "https://costblame.example.com/anomalies/…"
}
```

`breakdown` lists what went up inside the service, biggest first, when it is known: `usage`, `region`, `amount_usd` and `normal_usd`.

Other events use `normal_usd`, `extra_usd`, `days`, `settled` and `reason` where they apply, and `weekly_summary` has a `week` object; `title` and `narrative` are always in plain words.

---

## Extending costblame

Each integration slot is one small interface. Implement it, wire it up in `cmd/costblame/main.go`, and the engine treats it exactly like a built-in.

```go
// A billing source — any cloud, any FinOps platform.
type CostSource interface {
    Name() string
    Collect(ctx context.Context, from, to time.Time) ([]models.CostSnapshot, error)
}

// A deploy event source — webhook receiver or API poller.
type DeploySource interface {
    Name() string
    Events(ctx context.Context) (<-chan models.DeployEvent, error)
}

// A narrative generator — any LLM, or none.
type Provider interface { // narrative.Provider; replies are checked for you
    Generate(ctx context.Context, edge models.BlameEdge) (string, error)
}

// An alert destination — anything that can receive a message.
type Notifier interface {
    Name() string // stable: identifies the destination in the delivery log
    Send(ctx context.Context, a models.Alert) error // notify.Describe(a) words it for you
}
```

The existing adapters are the reference implementations: `internal/collect/aws` (~200 lines), `internal/notify/slack`, `internal/narrative`. Most new adapters are an afternoon of work. **Cost adapters for more clouds are the most wanted contribution.**

---

## FAQ

**Does my billing data leave my infrastructure?**
Cost data, deploy history, and the blame graph live in a local SQLite file. The only optional egress is the narrative prompt — anomaly and deploy metadata sent to *your chosen* LLM provider. Use Ollama (or `provider: none`) and even that stays local.

**Do I need an LLM?**
No. Without one, costblame generates clean template narratives. Everything else — detection, scoring, alerting, the API, the TUI — is deterministic Go code.

**What if it blames the wrong deploy?**
Dismiss it — one API call or one keypress in the TUI. Every blame shows its four factor scores, so you can see exactly why it was made, and dismissals are remembered. Blame is evidence-ranked *probability*, not a verdict; the human always has the last word.

**Is this only for AWS / GitHub / Slack?**
No — those are just the adapters that ship today. Deploy sources already cover GitHub Actions, GitLab CI, and ArgoCD; narratives cover Anthropic, OpenAI, Ollama, and any OpenAI-compatible endpoint; alerts cover Slack and any webhook. Billing currently ships with AWS, and the `CostSource` interface is ready for more clouds.

**What does it cost to run?**
A single small Go process and a SQLite file — it runs comfortably on the tiniest VM you have. If you enable a hosted LLM, you pay for 2–3 sentences per high-confidence anomaly; with templates or a local model, narrative cost is zero. AWS charges for reading your bill through its API: about $1.20 a month at the default interval ([details](#billing-aws-cost-explorer)).

**Is it a SaaS? Is there a paid tier?**
No and no. MIT-licensed, self-hosted, yours.

---

## Components

- **`internal/collect`** — the `CostSource` and `DeploySource` interfaces the engine depends on. Cloud- and CI-agnostic.
- **`internal/collect/aws`** — billing adapter for AWS Cost Explorer: polls cost data, computes the rolling median/MAD baseline, flags robust z-score anomalies.
- **`internal/collect/github`** — deploy adapter for GitHub Actions: validates HMAC-SHA256 webhook signatures, acks immediately (HTTP 202), enriches PR metadata asynchronously.
- **`internal/collect/gitlab` / `internal/collect/argocd`** — deploy adapters for GitLab CI pipeline events and ArgoCD sync events, following the same two-phase pattern.
- **`internal/correlate/engine`** — the main loop: finds unblamed anomalies, scores deploy candidates, persists edges, triggers narratives and alerts.
- **`internal/correlate/scorer`** — stateless, fully testable scoring logic. The `HistoryReader` interface is injected, so the scorer never touches the store directly.
- **`internal/narrative`** — the `Provider` adapters (Anthropic, OpenAI-compatible), the checks on what they return, and the fixed-sentence fallback.
- **`internal/store/sqlite`** — embedded storage, WAL mode. Three tables: `cost_snapshots`, `deploy_events`, `blame_edges`.
- **`internal/api`** — stdlib HTTP server (Go 1.22 pattern routing).
- **`internal/tui`** — interactive terminal UI: blame timeline with drill-down.
- **`internal/notify`** — the `Notifier` interface and the wording of alerts, plus email, Slack and generic webhook adapters.
- **`internal/alert`** — decides which alerts to raise, and delivers each one to every destination with retries.

---

## Testing

```bash
# Scenario tests against a live instance
WEBHOOK_SECRET=changeme ./scripts/test-scenarios.sh

# Individual scenarios
./scripts/test-scenarios.sh health    # health check
./scripts/test-scenarios.sh webhook   # simulate a deploy event
./scripts/test-scenarios.sh bad_sig   # verify HMAC rejection
./scripts/test-scenarios.sh blame     # query blame edges

# Unit + integration tests
CGO_ENABLED=1 go test -race ./...
```

---

## Technology Stack

| Layer | Technology |
|-------|-----------|
| Language | Go 1.22 |
| Storage | SQLite (embedded, WAL mode) |
| CLI | Cobra + Viper |
| Terminal UI | Bubble Tea + Bubbles + Lipgloss |
| HTTP | Go stdlib `net/http` (pattern routing) |
| Billing / CI / LLM / alerts | Pluggable adapters — see [Bring Your Own Everything](#bring-your-own-everything) |
| Packaging | Docker multi-stage build, Docker Compose |

---

## License

MIT

---

<div align="center">

**Stop guessing. Start blaming (kindly).**

If costblame saved you an investigation, ⭐ the repo — and if your cloud, CI, or LLM isn't in the adapter list yet, [an adapter is an afternoon of work](#extending-costblame). PRs welcome.

</div>
