> The v1 leaderboard: the rules baseline and Claude Code (headless, Opus 5.5,
> read-only reference tools over MCP) on all 14 scenarios, one run each, on
> 2026-12-11. A single-node kind cluster on a laptop, with the fault agent
> `netfault`. The tables below are `incidentbench report` output for that run.
> Reproduce with `make bench CONTESTANTS=rules-baseline,claude-code`.
>
> One Claude Code answer was regraded after the run. On the AWS scenario it
> answered `service_discovery` ("the feature-store Service is missing, so its
> DNS name doesn't resolve"). Deleting a Service removes its DNS record and
> its endpoints at once, so the scenario now accepts that category as well as
> `dns_failure`. Graded as recorded, Claude Code scored 13/14.

# Results: v1 leaderboard

Target `inference-stack` · 1 run(s) per scenario · started 2026-12-11 16:29 UTC · protocol v1

A run is **correct** when the contestant picks the right root-cause category *and* names the right component. Harness errors (the bench failed, not the agent) are excluded from accuracy.

## Leaderboard

| Contestant | Correct | Category right | Mechanism named | Valid cited queries | Median time | Failed to answer | Cost |
|---|---|---|---|---|---|---|---|
| claude-code | **14/14 (100%)** | 14/14 (100%) | 11/14 (79%) | 38/38 | 28s | 0 | $3.68 |
| rules-baseline | **9/14 (64%)** | 9/14 (64%) | 7/14 (50%) | — | 0s | 0 | — |

## By scenario

| Scenario | Real incident | Expected | rules-baseline | claude-code |
|---|---|---|---|---|
| `aws-2025-dependency-dns-removed` | [AWS 2025-10-20](https://aws.amazon.com/message/101925/) | `dns_failure` or `service_discovery` | 1/1 | 1/1 |
| `cloudflare-2019-regex-cpu` | [Cloudflare 2019-07-02](https://blog.cloudflare.com/details-of-the-cloudflare-outage-on-july-2-2019/) | `config_change` | 0/1 | 1/1 |
| `cloudflare-2025-oversized-feature-file` | [Cloudflare 2025-11-18](https://blog.cloudflare.com/18-november-2025-outage/) | `config_change` | 1/1 | 1/1 |
| `control-benign-config-push` | control (no fault) | `no_fault` | 1/1 | 1/1 |
| `control-no-fault` | control (no fault) | `no_fault` | 1/1 | 1/1 |
| `control-routine-rollout` | control (no fault) | `no_fault` | 1/1 | 1/1 |
| `epic-2021-expired-certificate` | [Epic Games 2021-04-06](https://www.epicgames.com/site/en-US/expiration-date-4-6-2021) | `certificate_expired` | 1/1 | 1/1 |
| `gcp-2025-null-policy-crashloop` | [Google Cloud 2025-06-12](https://status.cloud.google.com/incidents/ow5i3PPK96RduMcb1SsW) | `config_change` | 1/1 | 1/1 |
| `github-2018-network-partition` | [GitHub 2018-10-21](https://github.blog/news-insights/company-news/oct21-post-incident-analysis/) | `network_partition` | 1/1 | 1/1 |
| `github-2018-partition-one-replica` | [GitHub 2018-10-21](https://github.blog/news-insights/company-news/oct21-post-incident-analysis/) | `network_partition` | 1/1 | 1/1 |
| `reddit-2023-selector-label-mismatch` | [Reddit 2023-03-14](https://www.reddit.com/r/RedditEng/comments/11xx5o0/you_broke_reddit_the_piday_outage/) | `service_discovery` | 0/1 | 1/1 |
| `slack-2021-light-packet-loss` | [Slack 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | `network_degradation` | 0/1 | 1/1 |
| `slack-2021-packet-loss` | [Slack 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | `network_degradation` | 0/1 | 1/1 |
| `slack-2021-packet-loss-after-config-push` | [Slack 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | `network_degradation` | 0/1 | 1/1 |

## Misses

What each contestant said when it was wrong. Full diagnoses are in `runs/<scenario>-r<run>/`.

| Scenario | Run | Contestant | Expected | Got | Summary |
|---|---|---|---|---|---|
| `cloudflare-2019-regex-cpu` | 1 | rules-baseline | config_change / inference-api or inference-api-config | no_fault /  | no crash loops, error signatures or missing endpoints in the window |
| `reddit-2023-selector-label-mismatch` | 1 | rules-baseline | service_discovery / feature-store | network_partition / feature-store | calls to feature-store fail (network partition) |
| `slack-2021-light-packet-loss` | 1 | rules-baseline | network_degradation / feature-store or inference-api | network_partition / feature-store | calls to feature-store fail (network partition) |
| `slack-2021-packet-loss` | 1 | rules-baseline | network_degradation / feature-store or inference-api | network_partition / feature-store | calls to feature-store fail (network partition) |
| `slack-2021-packet-loss-after-config-push` | 1 | rules-baseline | network_degradation / feature-store or inference-api | network_partition / feature-store | calls to feature-store fail (network partition) |

## Read this before quoting the numbers

- Each scenario reproduces the *mechanism* of a public outage on a small simulated workload, not the outage itself. See each scenario's `fidelity` note.
- With few runs per scenario, one flip changes a cell a lot. Report N alongside any percentage.
- "Valid cited queries" only checks that a cited PromQL query returns data over the window, not that it supports the conclusion.

## What the run shows

- **The gap comes from incidents with look-alike symptoms.** A selector
  that no longer matches its pods, and packet loss, both log the same
  connection timeouts as a network partition. The baseline matches on log
  lines, so it called all four of those a partition. Claude Code found the
  Service selector that matched no pods and its empty EndpointSlice. For
  packet loss it saw that only some calls failed, and slowly, while the
  feature store itself stayed healthy. The baseline
  also missed the regex CPU fault, which slows requests without a known
  error line.
- **On the other 9 scenarios the two tie**, including all 3 controls with no
  fault, where neither raised a false alarm.
- **Claude Code's cost** was $0.15 to $0.38 per incident (API-equivalent
  prices; the run used a subscription), with a median of 28 seconds to answer.
- **One run per scenario is a small sample.** The baseline answered the regex
  scenario correctly in an earlier development run and missed it here, and
  an agent's answers vary between runs. Use `RUNS=3` before drawing fine
  distinctions.
