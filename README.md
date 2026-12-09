# IncidentBench

**A reproducible benchmark for AI incident-response agents on Kubernetes,
built from real outages.**

Everyone is building an "AI SRE". Very few can tell you how often theirs finds
the actual root cause. IncidentBench breaks a live Kubernetes workload in ways
modeled on public postmortems (Cloudflare, AWS, Google Cloud, GitHub, Reddit,
Slack, Epic Games), asks your agent what happened, and scores the answer
against the known cause. It runs on a laptop.

```
$ make bench CONTESTANTS=rules-baseline,my-agent RUNS=3
[3/27] aws-2025-dependency-dns-removed (run 1): DynamoDB regional endpoint left with an empty DNS record
  injected at 14:05:10
  asking 2 contestant(s), 10m0s limit
  rules-baseline       CORRECT  dns_failure/feature-store (1s)
  my-agent             WRONG    dependency_failure/feature-store (94s)
```

## Why this exists

- **Agents are judged by demos.** A demo shows one incident the author picked.
  A benchmark shows many, and the misses.
- **The answer has to be known.** Each failure here is injected on purpose,
  so ground truth is exact, not a human's opinion after the fact.
- **The failures should be ones that actually happen.** Every scenario
  reproduces the mechanism of a documented outage, with a link to the
  postmortem and an honest note on what's simplified.
- **It should be cheap to run and to extend.** One kind cluster, any agent
  that speaks JSON, scenarios as YAML.

## Scenarios

| Scenario | Real incident | What breaks | Expected answer |
|---|---|---|---|
| `cloudflare-2019-regex-cpu` | [Cloudflare, 2019-07-02](https://blog.cloudflare.com/details-of-the-cloudflare-outage-on-july-2-2019/) | A hot-reloaded filter rule with a backtracking regex pins CPU | `config_change` |
| `cloudflare-2025-oversized-feature-file` | [Cloudflare, 2025-11-18](https://blog.cloudflare.com/18-november-2025-outage/) | A generated feature file doubles past a preallocated limit; every request 500s | `config_change` |
| `gcp-2025-null-policy-crashloop` | [Google Cloud, 2025-06-12](https://status.cloud.google.com/incidents/ow5i3PPK96RduMcb1SsW) | A policy with blank fields crashes every replica on load, then crash-loops | `config_change` |
| `aws-2025-dependency-dns-removed` | [AWS, 2025-10-20](https://aws.amazon.com/message/101925/) | The dependency's DNS record disappears | `dns_failure` |
| `reddit-2023-selector-label-mismatch` | [Reddit, 2023-03-14](https://www.reddit.com/r/RedditEng/comments/11xx5o0/you_broke_reddit_the_piday_outage/) | A selector points at a label the pods don't have; zero endpoints | `service_discovery` |
| `github-2018-network-partition` | [GitHub, 2018-10-21](https://github.blog/news-insights/company-news/oct21-post-incident-analysis/) | Traffic between service and dependency is fully blocked | `network_partition` |
| `slack-2021-packet-loss` | [Slack, 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | Heavy packet loss on the path to a backend | `network_degradation` |
| `epic-2021-expired-certificate` | [Epic Games, 2021-04-06](https://www.epicgames.com/site/en-US/expiration-date-4-6-2021) | An internal service's TLS certificate expires | `certificate_expired` |
| `control-no-fault` | — | Nothing. A false alarm, to measure false positives | `no_fault` |

Variants of the same mechanisms, and controls with something to blame:

| Scenario | Based on | What's different | Expected answer |
|---|---|---|---|
| `slack-2021-light-packet-loss` | Slack, 2021-01-04 | 10% loss instead of 35%: most requests still succeed | `network_degradation` |
| `github-2018-partition-one-replica` | GitHub, 2018-10-21 | Only one service replica is cut off; overall errors look like packet loss | `network_partition` |
| `slack-2021-packet-loss-after-config-push` | Slack, 2021-01-04 | A harmless config push lands at the same moment as the loss | `network_degradation` |
| `control-benign-config-push` | — | A harmless rule-file change, then a false alarm | `no_fault` |
| `control-routine-rollout` | — | A routine rolling restart, then a false alarm | `no_fault` |

Three scenarios share `config_change` on purpose: most real outages start with
a change, and finding *which* change, from very different symptoms (CPU, 5xx,
crash loop), is the core skill. Several pairs are deliberately confusable:
DNS vs. selector mismatch (both "can't reach the dependency"), partition vs.
packet loss, and an expired certificate that looks like a dependency outage.

## How a run works

```
for each run, for each scenario:
  1. wait until the target is healthy for the whole pre-window (default 5m)
  2. snapshot every object the scenario touches, then inject the fault
  3. let it develop (2-3 minutes)
  4. send every contestant the same request, in parallel:
       the alert, the time window, the namespace, Prometheus, the workloads
  5. collect diagnoses (10-minute limit each; the fault stays live meanwhile)
  6. restore the snapshots, so the target recovers
  7. score: right category AND right component = correct
```

All contestants investigate **the same live incident**. That makes the
comparison fair, and it costs one injection per scenario instead of one per
contestant.

```
 kind cluster
 ┌───────────────────────────────────────────────────────────────────┐
 │ ns inference (the target)                                         │
 │   loadgen ──▶ inference-api ×2 ──HTTPS──▶ feature-store           │
 │                 │ hot-reloaded ConfigMap     │ TLS Secret          │
 │ ns monitoring: Prometheus, Grafana                                │
 │ ns incidentbench-system: netfault node agent (network faults)     │
 └───────────────────────────────────────────────────────────────────┘
        ▲ inject / revert (client-go)          ▲ read-only queries
   incidentbench (Go) ──── request JSON ───▶ contestants (any language)
        ◀──────────────── diagnosis JSON ────
```

## Quick start

Prerequisites: Docker, [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation),
kubectl, helm, Go 1.22+, Python 3.10+, and about 6 GB of free RAM. Run
`make check-tools` to verify.

```bash
make up          # kind cluster, Prometheus, network agent, the target workload (~6 min)
make health      # should print "healthy" about a minute after up finishes
make scenarios   # list what's available

# The no-LLM baseline: no API key needed. A full pass takes about two hours.
make bench CONTESTANTS=rules-baseline

# One scenario, three runs:
make bench CONTESTANTS=rules-baseline SCENARIOS=aws-2025-dependency-dns-removed RUNS=3
```

Results go to `results/<timestamp>/`: a `report.md` with the leaderboard and
every miss ([sample](docs/sample-results.md): the rules baseline scores 7/9; it
confuses the selector mismatch and the packet loss with a partition, because all
three log the same `ConnectTimeout`), `results.jsonl` with one line per answer, and `runs/` with each
request, diagnosis and contestant log.

The reference LLM agent needs Anthropic credentials (`ant auth login`, or
`ANTHROPIC_API_KEY`):

```bash
make contestants-setup
make bench CONTESTANTS=rules-baseline,reference-agent
```

Grafana is at http://localhost:3000 (admin / admin), dashboard
**Target overview**. Watching it during `make inject SCENARIO=...` is the best
way to see what each failure looks like.

## Add your agent

A contestant is a command (request on stdin, diagnosis on stdout) or an HTTP
endpoint. Add it to `bench.yaml`:

```yaml
contestants:
  - name: my-agent
    command: [python3, /path/to/my_agent.py]
  # or
  - name: my-service
    url: http://localhost:8081/investigate
```

It receives the alert, the window and where to look, and returns a category
from a fixed list plus the component at fault:

```json
{
  "root_cause": { "category": "dns_failure", "component": "feature-store",
                  "description": "The feature-store Service was deleted, so its name no longer resolves." },
  "summary": "inference-api cannot resolve feature-store",
  "confidence": 0.9,
  "evidence": [ { "type": "metric", "query": "sum by (reason) (rate(inference_errors_total[1m]))",
                  "observation": "dependency_connect_error went from 0 to 19/s at 14:05" } ]
}
```

Iterate without running the whole benchmark: `make inject SCENARIO=<id>` in
one terminal, `make investigate CONTESTANT=my-agent` in another. The full
protocol, scoring rules and fair-play rules are in
[docs/protocol.md](docs/protocol.md).

## The included contestants

- **`rules-baseline`** ([contestants/rules-baseline](contestants/rules-baseline/main.py)):
  ~200 lines of fixed heuristics over pod state, endpoints and log signatures.
  No LLM. If your agent doesn't clearly beat it, the agent isn't earning its
  cost.
- **`reference-agent`** ([contestants/reference-agent](contestants/reference-agent/reference_agent/agent.py)):
  Claude with six read-only tools (metric discovery, PromQL range and instant
  queries, Kubernetes objects with their recent writes, events, pod logs). It
  shows the protocol from the LLM side, including step budgets, cost
  reporting and a kubectl verb allowlist.
- **`claude-code`** ([contestants/claude-code](contestants/claude-code/main.py)):
  Claude Code, headless, on your own Claude Code login, so it needs no API
  key. Its only tools are the reference agent's six read-only ones, with no
  shell or file access. It compares Claude Code's agent loop with the
  reference agent's on identical tools.

## Scoring, in one paragraph

A run is **correct** when the category matches *and* the component matches
one of the scenario's accepted names. Category accuracy, how often the
mechanism is named (e.g. "regex"), how many cited PromQL queries actually
return data when re-run, median time, and self-reported cost are reported next
to it. There's no LLM judge, so the same answer always gets the same score.
Harness failures (the bench, not the agent) are excluded and listed
separately.

## Add a scenario

A scenario is a folder with a `scenario.yaml`: the incident and its
postmortem link, the symptom-only alert, inject steps (`apply`, `patch`,
`delete`, `copy`, `restart`, `network`), and the answer. Revert is automatic:
the runner snapshots every object the steps touch and restores it afterwards,
and it clears network faults from every pod they were added to. Each scenario
also lists `checks`, and `make verify` injects it with no contestants and
proves it leaves that evidence. See
[docs/scenarios.md](docs/scenarios.md). Your own workload instead of the
reference target: [docs/targets.md](docs/targets.md).

## Repo layout

| Path | What |
|---|---|
| `bench/` | The runner (Go, client-go): inject, revert, health gating, contestant adapters, scoring, reports |
| `scenarios/` | One folder per scenario |
| `protocol/` | Category list and JSON Schemas for request and diagnosis |
| `contestants/` | The rules baseline and the reference agent |
| `target/` | The reference workload: inference-api, feature-store, loadgen, manifests, Grafana dashboard |
| `cluster/` | kind and kube-prometheus-stack configuration, and `netfault`, the node agent for network faults |
| `docs/` | Protocol, scenario authoring, custom targets |

## Limits, stated plainly

- **Mechanisms, not outages.** A 2-replica service on kind is not Cloudflare's
  edge. Each scenario's `fidelity` note says what's left out.
- **Small N.** Fourteen scenarios, a few runs each. Report counts, not just
  percentages.
- **The answers are in the repo.** A contestant could cheat by reading
  `scenarios/`. The benchmark relies on the fair-play rules in
  [docs/protocol.md](docs/protocol.md), as most benchmarks do.
- **Contestants get the bench's own credentials.** The runner records its
  writes under kubectl's field managers, so objects in the target's namespace
  don't name the bench. Network faults come from `netfault`, a node agent in
  its own namespace. It changes packet handling inside the target pods'
  network namespaces and writes nothing to the Kubernetes API, so no object
  or Event in the target's namespace names it. `make verify` fails a scenario
  that leaves an Event there about anything outside the core and apps API
  groups. A contestant with permission to list other namespaces could still
  find the agent's DaemonSet, though not when or where it acted.
  Network-scenario results recorded up to 2026-12-08, when Chaos Mesh
  injected network faults, are not clean. Chaos Mesh emitted Events about its
  `PodNetworkChaos` objects into the target's namespace, and in a sample run
  the `claude-code` contestant cited one as its first evidence for packet loss.
- **One workload shape.** Scenarios are written against roles, so they port,
  but every target needs its own health checks and capabilities.

## Roadmap

- More incident mechanisms: retry storms (AWS 2021-12-07), a memory leak
  ending in OOMKills, a bad rollout caught by a canary, a noisy neighbour on a
  shared node.
- Scenario variants: the same mechanism at different severities, to measure
  sensitivity as well as accuracy.
- A published leaderboard with per-scenario breakdowns, and adapters for
  open-source agents such as HolmesGPT.
- Optional LLM-judged rubric for remediation quality, reported next to (never
  instead of) the mechanical score.
