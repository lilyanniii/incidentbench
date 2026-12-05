# AI Incident Agent for Kubernetes

An installable AI agent that watches a Kubernetes workload through Prometheus and
logs. When something breaks, it investigates, presents a diagnosis with cited
evidence, and drafts a remediation runbook for a human to approve.

To test it, a **simulated inference service** runs as a harness. Failures are
injected on purpose with chaos experiments, so the true root cause is always
known. That turns the harness into a labelled evaluation set for the agent.

> Status: Milestone 3 (the agent) is in progress. See [SPEC.md](SPEC.md) for the roadmap.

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

## Break it (chaos scenarios)

`make up` also installs [Chaos Mesh](https://chaos-mesh.org). Start steady load first,
then inject one scenario at a time:

| Command | What it does | Ends |
|---|---|---|
| `make chaos-pod-kill` | SIGKILLs one sim-service pod | One-shot; the Deployment replaces it |
| `make chaos-cpu-stress` | Runs CPU stressors inside both sim-service containers | After 3 min |
| `make chaos-downstream-latency` | Adds 300 ms ± 50 ms network delay to downstream's traffic | After 3 min |

`make chaos-status` lists experiments; `make chaos-stop` ends them early.
Use steady load, not burst: bursts alone push sim-service near its CPU limit and
blur the signatures (see [docs/milestone-1-findings.md](docs/milestone-1-findings.md)).

## Run the agent

The agent runs on your machine (not in the cluster) and reads Prometheus at
`localhost:9090` and pods through your kubeconfig.

```bash
make agent-setup                      # once: virtualenv + dependencies
export ANTHROPIC_API_KEY=...          # read by the Anthropic SDK, never stored in config
make agent-run                        # serves http://localhost:8080
```

Open **http://localhost:8080** for the dashboard: incident feed, evidence trail,
runbook, and approve/dismiss. It is one static page served by the agent.

Triggers:
- **Alertmanager** calls `POST /alerts` when a harness alert fires. `make up` wires
  this up; if your Docker network changes, re-run `make alerting`.
- **Manual:** `curl -X POST localhost:8080/investigate -H 'content-type: application/json' -d '{"lookback_minutes": 15}'`

Incidents are stored in `agent/data/incidents.db`; the JSON API is `GET /incidents`.
Everything the agent knows about its target comes from [config/sim-harness.yaml](config/sim-harness.yaml).
The agent logic's interface is described in [agent/CONTRACT.md](agent/CONTRACT.md).

If Alertmanager can't reach the agent, check that a host firewall allows port 8080
from the kind network (Docker's bridge, usually `172.18.0.0/16`).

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
| `deploy/chaos` | Chaos Mesh values and the three experiments |
| `agent` | Agent server: config, storage, triggers, and the investigator (your code) |
| `config` | Agent config files, one per target workload |
| `eval` | Ground truth for chaos scenarios (Go eval runner comes in Milestone 4) |
