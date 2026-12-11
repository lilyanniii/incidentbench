# IncidentBench

IncidentBench measures how often an AI incident-response agent finds the real
root cause. It breaks a live Kubernetes workload on your laptop, using faults
modeled on public postmortems from Cloudflare, AWS, Google Cloud, GitHub,
Reddit, Slack and Epic Games. It then asks your agent what happened and scores
the answer against the cause it injected.

```
$ make bench CONTESTANTS=rules-baseline,my-agent RUNS=3
[3/42] aws-2025-dependency-dns-removed (run 1): DynamoDB regional endpoint left with an empty DNS record
  injected at 14:05:10
  asking 2 contestant(s), 10m0s limit
  rules-baseline       CORRECT  dns_failure/feature-store (1s)
  my-agent             WRONG    dependency_failure/feature-store (94s)
```

An agent under test is called a contestant. A contestant is any program that
reads one JSON request and prints one JSON diagnosis, so it can use any
language, model or framework.

## What you need

- Docker, [kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation),
  kubectl, helm, Go 1.22 or later, and Python 3.10 or later.
- About 6 GB of free RAM for the cluster.

`make check-tools` reports anything missing.

## Quick start

This path takes about 15 minutes and needs no API key.

1. Build the cluster. This creates a kind cluster with Prometheus, the network
   fault agent and the target workload, in about 6 minutes.

   ```bash
   make up
   ```

2. Wait until the target is healthy. `make health` prints `healthy` about a
   minute after `make up` finishes. Run it again until it does.

   ```bash
   make health
   ```

3. Run one scenario against the included no-LLM baseline.

   ```bash
   make bench CONTESTANTS=rules-baseline SCENARIOS=aws-2025-dependency-dns-removed
   ```

   The run waits for 5 minutes of healthy traffic, then deletes the
   dependency's Service, which removes its DNS name. It waits 2 minutes for
   symptoms, asks the contestant, and restores the Service. It takes about
   10 minutes.

4. Read the report. The run prints its path when it finishes,
   `results/<timestamp>/report.md`. It holds the leaderboard and every wrong
   answer.

5. Delete the cluster when you are done.

   ```bash
   make down
   ```

`make scenarios` lists every scenario. A run of all 14 takes 2 to 2.5 hours,
mostly spent waiting for a healthy baseline and for symptoms to develop.

## Results

The v1 leaderboard, one run of each scenario on 2026-12-11:

| Contestant | Correct | Median time |
|---|---|---|
| Claude Code (Opus 5.5, read-only tools) | 14/14 | 28 s |
| rules-baseline (no LLM) | 9/14 | under 1 s |

Every point of the gap comes from incidents that a fixed rule cannot tell
apart: a selector mismatch and packet loss that log the same timeouts as a
partition, and a regex that burns CPU without an error line.
[docs/results.md](docs/results.md) has every scenario, every miss and the
caveats.

## Benchmark your own agent

### 1. Write the agent

The runner starts your command, writes the request to its stdin, and reads the
diagnosis from its stdout. This agent is valid but useless, because it always
answers that nothing is wrong:

```python
#!/usr/bin/env python3
import json, sys

req = json.load(sys.stdin)
print("investigating", req["incident_id"], file=sys.stderr)  # stderr goes to the run's log
service = next(w["name"] for w in req["environment"]["workloads"] if w["role"] == "service")
print(json.dumps({
    "root_cause": {"category": "no_fault", "component": service, "description": "Nothing found."},
    "summary": "No fault found.",
    "evidence": [],
}))
```

A real agent uses the request to investigate. The request gives it the alert
that fired, a time window that starts 5 minutes before the fault, the kube
context and namespace, the Prometheus URL, the workloads with their label
selectors, and the list of categories to choose from. The fault is still
live while the agent works, so it can query real pods, logs, events and
metrics.

The diagnosis must name one category from that list and the component at
fault, for example `dns_failure` and `feature-store`. Only those two fields
decide the score. [docs/protocol.md](docs/protocol.md) has the full request
and diagnosis formats and their JSON Schemas.

### 2. Add it to bench.yaml

```yaml
contestants:
  - name: my-agent
    command: [python3, /path/to/my_agent.py]
```

An agent that runs as a service works too. Give it a `url` in place of the
`command`, and the runner POSTs the request to it.

### 3. Try it on one live fault

Hold a fault open in one terminal:

```bash
make inject SCENARIO=aws-2025-dependency-dns-removed
```

Ask your agent about it in a second terminal, as many times as you like:

```bash
make investigate CONTESTANT=my-agent
```

Press Ctrl-C in the first terminal to revert the fault. Grafana at
http://localhost:3000, user `admin`, password `admin`, shows what each fault
looks like on the **Target overview** dashboard.

### 4. Run the benchmark

```bash
make bench CONTESTANTS=rules-baseline,my-agent RUNS=3
```

`RUNS=3` repeats every scenario 3 times. `SCENARIOS=a,b` limits the run to
some scenarios. All contestants answer the same live incident in parallel,
so adding a contestant does not make the run longer.

### 5. Read the results

Each run writes a folder under `results/`:

| File | What it holds |
|---|---|
| `report.md` | The leaderboard, a per-scenario table, and every wrong answer |
| `results.jsonl` | One line per answer, with its score |
| `runs/<scenario>-r<n>/` | The request, each diagnosis, and each contestant's stderr log |

### Rules for agents

- Read only. Your agent must not change the cluster.
- Do not read `scenarios/` or `results/`. They hold the answers.
- Use the names in the request. An agent that hardcodes `inference-api`
  breaks on other targets.
- Answer within 10 minutes.

## Included contestants

| Name | What it is | How to run it |
|---|---|---|
| `rules-baseline` | About 200 lines of fixed rules over pod state, endpoints and log signatures. No LLM. An agent that does not clearly beat it is not worth its cost. | `make bench CONTESTANTS=rules-baseline` |
| `claude-code` | Claude Code, headless, using only six read-only tools for Prometheus queries, Kubernetes objects, events and logs. It has no shell or file access. | Install Claude Code and log in, then `make bench CONTESTANTS=claude-code`. It runs on your Claude Code login and needs no API key. |
| `reference-agent` | Claude through the Anthropic API, with the same six tools, a step budget and cost reporting. It shows the protocol from the LLM side. **Untested:** its unit tests pass, but it has never run against the API. | `make contestants-setup`, set `ANTHROPIC_API_KEY`, then `make bench CONTESTANTS=reference-agent` |

## Commands

| Command | What it does |
|---|---|
| `make up` | Builds the cluster, monitoring, the network fault agent and the target |
| `make down` | Deletes the cluster |
| `make health` | Prints whether the target is healthy now |
| `make scenarios` | Lists the scenarios and the outages they reproduce |
| `make bench CONTESTANTS=a,b SCENARIOS=x,y RUNS=n` | Runs the benchmark |
| `make inject SCENARIO=x` | Holds one fault open until Ctrl-C |
| `make investigate CONTESTANT=a` | Asks one contestant about the cluster as it is now |
| `make verify SCENARIOS=x` | Injects scenarios with no contestants and checks the evidence they leave |
| `make test` | Runs the unit tests |
| `make validate` | Checks every scenario file against the target |

## Scenarios

| Scenario | Real incident | What breaks | Expected category |
|---|---|---|---|
| `cloudflare-2019-regex-cpu` | [Cloudflare, 2019-07-02](https://blog.cloudflare.com/details-of-the-cloudflare-outage-on-july-2-2019/) | A hot-reloaded filter rule with a backtracking regex pins the CPU | `config_change` |
| `cloudflare-2025-oversized-feature-file` | [Cloudflare, 2025-11-18](https://blog.cloudflare.com/18-november-2025-outage/) | A generated feature file grows past a preallocated limit, and every request returns 500 | `config_change` |
| `gcp-2025-null-policy-crashloop` | [Google Cloud, 2025-06-12](https://status.cloud.google.com/incidents/ow5i3PPK96RduMcb1SsW) | A policy with blank fields crashes every replica on load, and they crash-loop | `config_change` |
| `aws-2025-dependency-dns-removed` | [AWS, 2025-10-20](https://aws.amazon.com/message/101925/) | The dependency's DNS record disappears | `dns_failure` |
| `reddit-2023-selector-label-mismatch` | [Reddit, 2023-03-14](https://www.reddit.com/r/RedditEng/comments/11xx5o0/you_broke_reddit_the_piday_outage/) | A Service selector names a label no pod has, so it has zero endpoints | `service_discovery` |
| `github-2018-network-partition` | [GitHub, 2018-10-21](https://github.blog/news-insights/company-news/oct21-post-incident-analysis/) | All traffic between the service and its dependency is blocked | `network_partition` |
| `slack-2021-packet-loss` | [Slack, 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | 35% of packets to a backend are lost | `network_degradation` |
| `epic-2021-expired-certificate` | [Epic Games, 2021-04-06](https://www.epicgames.com/site/en-US/expiration-date-4-6-2021) | An internal service's TLS certificate expires | `certificate_expired` |
| `control-no-fault` | None | Nothing breaks. The alert is a false alarm, to measure false positives | `no_fault` |

Variants test sensitivity, and controls give the agent something innocent to blame:

| Scenario | Based on | What is different | Expected category |
|---|---|---|---|
| `slack-2021-light-packet-loss` | Slack, 2021-01-04 | 10% loss instead of 35%, so most requests still succeed | `network_degradation` |
| `github-2018-partition-one-replica` | GitHub, 2018-10-21 | Only one service replica is cut off, so overall errors look like packet loss | `network_partition` |
| `slack-2021-packet-loss-after-config-push` | Slack, 2021-01-04 | A harmless config push lands at the same moment as the loss | `network_degradation` |
| `control-benign-config-push` | None | A harmless rule-file change, then a false alarm | `no_fault` |
| `control-routine-rollout` | None | A routine rolling restart, then a false alarm | `no_fault` |

Three scenarios share `config_change` on purpose. Most real outages start with
a change, and the agent has to find which change from different symptoms: CPU,
500s, or a crash loop. Several pairs look alike on purpose. A DNS failure and a
selector mismatch both mean the dependency is unreachable. A partition and
packet loss both cause timeouts. An expired certificate looks like a
dependency outage.

## How a run works

```
for each run, for each scenario:
  1. wait until the target has been healthy for the whole pre-window (5 minutes by default)
  2. snapshot every object the scenario touches, then inject the fault
  3. let the fault develop for 2 to 3 minutes
  4. send every contestant the same request, in parallel
  5. collect the diagnoses, with a 10-minute limit; the fault stays live meanwhile
  6. revert the fault, so the target recovers
  7. score each answer: right category and right component means correct
```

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

## Scoring

An answer is correct when its category matches and its component is one of
the scenario's accepted names. The report also shows category accuracy, how
often the answer names the mechanism, such as "regex", how many cited PromQL
queries return data when the runner re-runs them, the median time, and the
cost the contestant reports. No LLM judges the answers, so the same answer
always gets the same score. Failures of the bench itself, such as an
interrupted run, are listed separately and do not count against a contestant.

## Add a scenario or your own workload

A scenario is a folder with a `scenario.yaml`. It holds the incident and its
postmortem link, the alert the contestant sees, the steps that inject the
fault, and the answer. The steps are `apply`, `patch`, `delete`, `copy`,
`restart` and `network`. The runner reverts them on its own. It snapshots
every object the steps touch and restores it afterwards, and it clears
network faults from every pod it added them to. Each scenario also lists
`checks`, and `make verify` proves the fault leaves that evidence.
[docs/scenarios.md](docs/scenarios.md) explains how to write one.

To benchmark against your own workload instead of the bundled one, see
[docs/targets.md](docs/targets.md).

## Repo layout

| Path | What it holds |
|---|---|
| `bench/` | The runner, in Go: injection, revert, health checks, contestant adapters, scoring and reports |
| `scenarios/` | One folder per scenario |
| `protocol/` | The category list and the JSON Schemas for the request and the diagnosis |
| `contestants/` | The rules baseline, the reference agent and the Claude Code contestant |
| `target/` | The bundled workload: inference-api, feature-store, the load generator, manifests and the Grafana dashboard |
| `cluster/` | The kind and Prometheus configuration, and `netfault`, the node agent that injects network faults |
| `docs/` | The protocol, scenario authoring and custom targets |

## Limits

- **Mechanisms, not outages.** A 2-replica service on kind is not Cloudflare's
  edge. Each scenario's `fidelity` note says what it leaves out.
- **Small samples.** There are 14 scenarios with a few runs each. Report
  counts next to percentages.
- **The answers are in the repo.** A contestant could cheat by reading
  `scenarios/`. The benchmark relies on the fair-play rules in
  [docs/protocol.md](docs/protocol.md), as most benchmarks do.
- **Contestants use the bench's own credentials.** The runner writes under
  kubectl's field managers, so objects in the target's namespace do not name
  the bench. Network faults come from `netfault`, a node agent in its own
  namespace. It changes packet handling inside the target pods' network
  namespaces and writes nothing to the Kubernetes API, so no object or Event
  in the target's namespace names it. `make verify` fails a scenario that
  leaves an Event there about anything outside the core and apps API groups.
  A contestant allowed to list other namespaces could still find the agent's
  DaemonSet, but not when or where it acted.
- **Older network results are not clean.** Until 2026-12-08, Chaos Mesh
  injected the network faults. It emitted Events about its `PodNetworkChaos`
  objects into the target's namespace, and in one sample run the
  `claude-code` contestant cited such an Event as its first evidence for
  packet loss.
- **One workload shape.** Scenarios name roles, not workloads, so they carry
  over to other targets. Each target still needs its own health checks and
  capabilities.

## Roadmap

- More incident mechanisms: retry storms (AWS, 2021-12-07), a memory leak
  that ends in OOMKills, a bad rollout caught by a canary, and a noisy
  neighbour on a shared node.
- Faults introduced by code changes, such as a merged change that breaks
  request handling or corrupts data, so an agent has to read the code as
  well as the cluster.
- Variants of each mechanism at several severities, to measure sensitivity
  as well as accuracy.
- Leaderboard runs with 3 runs per scenario, and adapters for open-source
  agents such as HolmesGPT.
- An optional LLM-graded score for remediation quality, reported next to the
  mechanical score and never in place of it.
- Official leaderboard runs on a cloud machine with fixed CPU and a known
  network, so a laptop's power profile or home router cannot add errors to
  the target's baseline. Running locally stays supported.

## License

MIT. See [LICENSE](LICENSE).
