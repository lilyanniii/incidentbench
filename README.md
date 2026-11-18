# AI Incident Agent for Kubernetes

An installable AI agent that watches a Kubernetes workload through Prometheus and
logs. When something breaks, it investigates, presents a diagnosis with cited
evidence, and drafts a remediation runbook for a human to approve.

To test it, a **simulated inference service** runs as a harness. Failures are
injected on purpose with chaos experiments, so the true root cause is always
known. That turns the harness into a labelled evaluation set for the agent.

> Status: Milestone 1 (the stage) is in progress. See [SPEC.md](SPEC.md) for the roadmap.

## Architecture (so far)

```
 kind cluster "sre-agent"
 ┌──────────────────────────────────────────────────────────────┐
 │ ns: harness                                                  │
 │   loadgen (Job) ──POST /predict──▶ sim-service ×2 ──GET /work──▶ downstream
 │                                       │ /metrics          │ /metrics
 │ ns: monitoring                        ▼                   ▼
 │   Prometheus ◀── ServiceMonitors ─────┴───────────────────┘
 │   Grafana (dashboard "Harness overview"), Alertmanager
 └──────────────────────────────────────────────────────────────┘
   localhost:3000 Grafana · localhost:9090 Prometheus · localhost:9093 Alertmanager
```

## Prerequisites

You need about 6 GB of free RAM, plus these tools:

| Tool | Install (Linux) |
|---|---|
| Docker Engine | https://docs.docker.com/engine/install/ (then `sudo usermod -aG docker $USER` and log out and back in) |
| kind | `go install sigs.k8s.io/kind@latest` or the binary from https://kind.sigs.k8s.io/docs/user/quick-start/#installation |
| kubectl | https://kubernetes.io/docs/tasks/tools/install-kubectl-linux/ |
| helm | https://helm.sh/docs/intro/install/ |
| make | `sudo apt install make` |

Run `make check-tools` to verify. Ports 3000, 9090, and 9093 on localhost must be free.

## Run it

```bash
make up            # kind cluster + kube-prometheus-stack + build images + deploy harness
make load          # start steady load (20 rps for 10 min)
```

Open http://localhost:3000 (admin / admin) and go to Dashboards → **Harness overview**.

Other load shapes:

```bash
make load MODE=burst RPS=20 BURST_RPS=80   # 30 s bursts every 2 min
make load-logs                              # see what the load generator sees
make load-stop
```

Tear down: `make down`. Run `make help` to list all targets.

## Repo layout

| Path | What |
|---|---|
| `harness/sim-service` | Simulated inference API (interface in [CONTRACT.md](harness/sim-service/CONTRACT.md)) |
| `harness/downstream` | Mock dependency with tunable latency and error rate |
| `harness/loadgen` | Open-loop load generator (steady / burst) |
| `deploy/kind` | kind cluster config |
| `deploy/k8s` | Harness Deployments, Services, loadgen Job |
| `deploy/observability` | Helm values, ServiceMonitors, Grafana dashboard |
| `deploy/chaos` | Chaos Mesh experiments (Milestone 2) |
| `agent`, `dashboard`, `eval`, `config` | Milestones 3 and 4 |
