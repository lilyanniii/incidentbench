# SPEC — AI Incident Agent (v1)

## Instructions for Claude Code (read first)

I'm building this project to **learn** and to **talk about it in SWE / AI-engineer interviews**. Every task below is tagged with who owns it:

- **[CC]** = Claude Code builds it. Write the code, then briefly explain the key choices so I can defend them.
- **[ME]** = I build it. **Do not write the implementation.** Explain the concepts, answer my questions, point me to the relevant docs, and review my code when I ask. Hints and small snippets (under ~10 lines) that illustrate a concept are fine. Full functions or files are not.

Working rules:
1. Work **one milestone at a time**, in order. Stop at each milestone's "Done when" and wait for me to confirm before starting the next one.
2. **Do not expand scope.** If you or I think of a new feature, add it to `V2.md` and keep going. The "Out of scope" list is binding.
3. No hardcoded service names, namespaces, or metric names in the agent. Everything about the target workload comes from config.
4. Prefer simple over clever. This runs on a 16 GB laptop: single-node kind cluster, lean Prometheus retention.
5. Keep the README runnable from a clean machine as the project grows.

---

## Product

An installable AI incident agent for Kubernetes. Point it at a cluster's Prometheus and logs. When something breaks, it investigates, presents a diagnosis with cited evidence, and drafts a remediation runbook for human approval.

A **simulated inference service** is the test harness, not the product. Because I cause the failures with chaos experiments, I know the ground-truth root cause. That makes the harness a labeled evaluation set.

## Tech stack

- Kubernetes: **kind** (single node) locally. AKS is optional, for the final demo only.
- Observability: **kube-prometheus-stack** (Prometheus, Alertmanager, Grafana) via Helm
- Chaos: **Chaos Mesh**
- Services: **Python / FastAPI**, `prometheus_client`
- Agent: **Python / FastAPI + Anthropic API** (tool use, structured output)
- Storage: SQLite or flat files for incidents and runbooks
- Dashboard: one static HTML page served by the agent (no framework)
- Eval runner: **Go** (client-go)
- Task runner: `Makefile`

## Repo layout (suggested)

```
/harness/sim-service      # simulated inference API
/harness/downstream       # mock downstream dependency
/harness/loadgen          # load generator
/deploy/k8s               # manifests for harness
/deploy/observability     # Helm values, ServiceMonitors, Grafana dashboards
/deploy/chaos             # Chaos Mesh experiments
/agent                    # agent service
/eval                     # eval runner (Go) + reports
/config                   # example agent config files
Makefile, README.md, V2.md
```

---

## Milestone 1 — The stage (week 1)

| # | Task | Owner |
|---|------|-------|
| 1.1 | `make cluster-up` / `make cluster-down`: create and destroy a single-node kind cluster | [CC] |
| 1.2 | **Sim service**: FastAPI `/predict` endpoint with a realistic latency distribution, a call to the downstream service, and an internal request queue. Exposes `/metrics`: request count, latency histogram, error count, queue depth, downstream call latency | [ME] |
| 1.3 | **Downstream mock**: a tiny FastAPI service with its own `/metrics` | [CC] |
| 1.4 | Dockerfiles, `make build` (build images + `kind load`), Deployments + Services in `/deploy/k8s` | [CC] |
| 1.5 | Install kube-prometheus-stack with lean values; ServiceMonitors for both services | [CC] |
| 1.6 | Grafana dashboard JSON: throughput, p50/p95/p99 latency, error rate, queue depth, pod restarts, CPU | [CC] |
| 1.7 | Load generator (steady + burst modes) as a k8s Job or local script | [CC] |

**Done when:** I run `make up && make load`, and the Grafana panels respond to load.

## Milestone 2 — The chaos (week 2)

| # | Task | Owner |
|---|------|-------|
| 2.1 | Install Chaos Mesh; `make chaos-<scenario>` targets | [CC] |
| 2.2 | Three experiments: **pod-kill** (sim service), **cpu-stress** (sim service), **downstream-latency** (network delay/failure on downstream) | [CC] |
| 2.3 | **Ground-truth signatures**: run each scenario, observe Grafana, and write down which metrics move, in which direction, and when, in `/eval/ground_truth.yaml` | [ME] |

**Done when:** I can break the system three ways on demand, and each break looks clearly different in Grafana.

## Milestone 3 — The agent (weeks 3–4)

| # | Task | Owner |
|---|------|-------|
| 3.1 | **Config schema + loader**: Prometheus URL, namespace, label selectors, log source, model settings. Example file in `/config` | [CC] |
| 3.2 | **Read-only tools**: list available metrics for the target, run PromQL range queries, fetch pod logs for a time window, list pod events/restarts. Strictly read-only | [ME] |
| 3.3 | **Metric discovery strategy**: how the agent figures out which metrics matter on a workload it's never seen | [ME] |
| 3.4 | **Agent loop**: Anthropic tool-use loop with a step/token budget; produces a structured diagnosis: `summary`, `evidence[]` (metric/log, observed change, timestamp), `root_cause`, `confidence`, `affected_resources` | [ME] |
| 3.5 | **Grounding check**: reject or flag any diagnosis whose root cause isn't backed by cited evidence | [ME] |
| 3.6 | **Runbook drafting**: generate a remediation runbook from the diagnosis (prompt design) | [ME] |
| 3.7 | Persistence: store incidents, diagnoses, and runbooks (SQLite or files) | [CC] |
| 3.8 | Triggers: Alertmanager webhook endpoint + a manual `POST /investigate` with a time window. Alert rules for the three failure types | [CC] |
| 3.9 | **Dashboard** (minimal): one static HTML page served by the agent at `/`. Incident feed, incident detail with the evidence trail, runbook view, approve/dismiss buttons. No React: the target roles are infra/builder SWE, and React is already shown elsewhere | [CC] |

**Done when:** I trigger any of the three chaos scenarios, and within ~2 minutes the dashboard shows a correct diagnosis with evidence.

## Milestone 4 — Proof it's a tool, not a demo (week 5)

| # | Task | Owner |
|---|------|-------|
| 4.1 | **Eval runner** in **Go** (client-go): loop over contestants × scenarios × N runs: reset, apply load, inject chaos (Chaos Mesh CRDs), trigger the contestant, collect the diagnosis, clean up. Handles timeouts, retries and cleanup on failure | [ME] |
| 4.1b | **Contestant adapter interface**: trigger an investigation, return a diagnosis normalized to the 3.4 schema. Adapters for: this agent, **HolmesGPT** (install + config: [CC]), and a **simple baseline**, e.g. rules over the alert names or one prompt with every metric and no tools ([ME]) | [ME] / [CC] |
| 4.2 | **Scoring**: decide what "correct" means and score each diagnosis against `ground_truth.yaml` | [ME] |
| 4.3 | **Eval report**: accuracy per contestant × scenario + failure examples, written to `/eval/REPORT.md`. State the limits honestly (3 scenarios, small N) | [ME] (CC may generate tables/charts from my results) |
| 4.4 | **Generality test**: deploy an unseen workload (e.g. podinfo), write a config for it, run one chaos scenario, record the agent's diagnosis. **No agent code changes allowed.** | [ME] (CC may help deploy the workload) |

**Done when:** the eval report compares the agent, HolmesGPT and the baseline, and the agent gives a sane diagnosis on the unseen workload using config only.

---

## Definition of shipped (all required)

- [ ] Public GitHub repo; README explains the problem, architecture, and how to run it
- [ ] The full loop works end to end from a clean start using the README alone
- [ ] Generality test passed (config only)
- [ ] Eval report in the repo
- [ ] 3-minute demo video: break it live → agent diagnoses → runbook appears
- [ ] 3–5 interview stories written down

## Out of scope (v1). Do not build these; log ideas in V2.md

- Auto-remediation or executing fixes, even guarded ones
- Approval workflows beyond approve/dismiss
- A real LLM inference workload, GPUs
- Multi-service / multi-cluster support
- Auth, user accounts, polish beyond "doesn't look broken"
