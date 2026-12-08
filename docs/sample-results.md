> Sample output from a development run: the rules baseline on the reference target, one run per scenario, `--pre-window 2m`, 2026-12-07. Regenerate with `make bench CONTESTANTS=rules-baseline`.

# Sample results

Target `inference-stack` · 1 run(s) per scenario · started 2026-12-08 02:07 UTC · protocol v1

A run is **correct** when the contestant picks the right root-cause category *and* names the right component. Harness errors (the bench failed, not the agent) are excluded from accuracy.

## Leaderboard

| Contestant | Correct | Category right | Mechanism named | Valid cited queries | Median time | Failed to answer | Cost |
|---|---|---|---|---|---|---|---|
| rules-baseline | **7/9 (78%)** | 7/9 (78%) | 4/9 (44%) | — | 1s | 0 | — |

## By scenario

| Scenario | Real incident | Expected | rules-baseline |
|---|---|---|---|
| `aws-2025-dependency-dns-removed` | [AWS 2025-10-20](https://aws.amazon.com/message/101925/) | `dns_failure` | 1/1 |
| `cloudflare-2019-regex-cpu` | [Cloudflare 2019-07-02](https://blog.cloudflare.com/details-of-the-cloudflare-outage-on-july-2-2019/) | `config_change` | 1/1 |
| `cloudflare-2025-oversized-feature-file` | [Cloudflare 2025-11-18](https://blog.cloudflare.com/18-november-2025-outage/) | `config_change` | 1/1 |
| `control-no-fault` | control (no fault) | `no_fault` | 1/1 |
| `epic-2021-expired-certificate` | [Epic Games 2021-04-06](https://www.epicgames.com/site/en-US/expiration-date-4-6-2021) | `certificate_expired` | 1/1 |
| `gcp-2025-null-policy-crashloop` | [Google Cloud 2025-06-12](https://status.cloud.google.com/incidents/ow5i3PPK96RduMcb1SsW) | `config_change` | 1/1 |
| `github-2018-network-partition` | [GitHub 2018-10-21](https://github.blog/news-insights/company-news/oct21-post-incident-analysis/) | `network_partition` | 1/1 |
| `reddit-2023-selector-label-mismatch` | [Reddit 2023-03-14](https://www.reddit.com/r/RedditEng/comments/11xx5o0/you_broke_reddit_the_piday_outage/) | `service_discovery` | 0/1 |
| `slack-2021-packet-loss` | [Slack 2021-01-04](https://slack.engineering/slacks-outage-on-january-4th-2021/) | `network_degradation` | 0/1 |

## Misses

What each contestant said when it was wrong. Full diagnoses are in `runs/<scenario>-r<run>/`.

| Scenario | Run | Contestant | Expected | Got | Summary |
|---|---|---|---|---|---|
| `reddit-2023-selector-label-mismatch` | 1 | rules-baseline | service_discovery / feature-store | network_partition / feature-store | calls to feature-store fail (network partition) |
| `slack-2021-packet-loss` | 1 | rules-baseline | network_degradation / feature-store or inference-api | network_partition / feature-store | calls to feature-store fail (network partition) |

## Read this before quoting the numbers

- Each scenario reproduces the *mechanism* of a public outage on a small simulated workload, not the outage itself. See each scenario's `fidelity` note.
- With few runs per scenario, one flip changes a cell a lot. Report N alongside any percentage.
- "Valid cited queries" only checks that a cited PromQL query returns data over the window, not that it supports the conclusion.
