# Contestant protocol (v1)

A contestant is any program or service that takes an incident and returns a
diagnosis. IncidentBench doesn't care what language it's in or which model it
uses. JSON Schemas: [request](../protocol/request.schema.json),
[diagnosis](../protocol/diagnosis.schema.json).

## Two ways to plug in

Add an entry to `bench.yaml`:

```yaml
contestants:
  # A command: request JSON on stdin, diagnosis JSON on stdout.
  - name: my-agent
    command: [python3, path/to/agent.py]
    dir: path/to          # optional working directory
    env: { MY_SETTING: "1" }

  # Or an HTTP endpoint: request JSON POSTed, diagnosis JSON in a 200 response.
  - name: my-service
    url: http://localhost:8081/investigate
    headers: { Authorization: "Bearer ${MY_TOKEN}" }   # ${VAR} is expanded from the environment
```

For commands:
- Write anything you like to **stderr**. The runner saves it to `runs/<scenario>-r<n>/<name>.log`.
- **stdout** must hold the diagnosis: either the whole of stdout is one JSON
  document, or the last non-empty line is.
- On timeout the runner sends SIGTERM to the whole process group, then SIGKILL
  5 seconds later.

## The request

```json
{
  "protocol_version": "1",
  "incident_id": "inc-3f9a1c2b7d10",
  "window": { "start": "2026-12-07T14:02:00Z", "end": "2026-12-07T14:10:00Z" },
  "trigger": {
    "alertname": "HighErrorRate",
    "severity": "critical",
    "summary": "inference-api is failing most requests",
    "labels": { "service": "inference-api", "namespace": "inference" },
    "fired_at": "2026-12-07T14:10:00Z"
  },
  "environment": {
    "kube_context": "kind-incidentbench",
    "namespace": "inference",
    "prometheus_url": "http://localhost:9090",
    "description": "inference-api serves POST /predict ...",
    "workloads": [
      { "kind": "Deployment", "name": "inference-api", "role": "service", "selector": "app=inference-api" },
      { "kind": "Deployment", "name": "feature-store", "role": "dependency", "selector": "app=feature-store" }
    ]
  },
  "categories": [
    { "id": "config_change", "description": "A recent change to configuration ..." },
    { "id": "dns_failure", "description": "Name resolution fails ..." }
  ],
  "deadline": "2026-12-07T14:20:00Z"
}
```

What to know:
- **The window starts before the fault** (5 minutes by default), so it
  contains a healthy baseline to compare against. The target is checked to be
  healthy for that whole stretch before each injection.
- **The fault is still active** while you investigate. Live state, such as the
  current pods, endpoints or config, is fair evidence. The runner reverts the
  fault after every contestant has answered or timed out.
- **The trigger describes a symptom**, never the cause. In the control
  scenario it's a false alarm.
- **`incident_id` is random.** Nothing in the request identifies the scenario.
- **Categories:** pick exactly one. The list is deliberately wider than the
  set of scenarios. The current list is in
  [protocol/categories.yaml](../protocol/categories.yaml).

## The diagnosis

```json
{
  "root_cause": {
    "category": "dns_failure",
    "component": "feature-store",
    "description": "The feature-store Service was deleted, so its DNS name stopped resolving; every call from inference-api fails with 'Name or service not known'."
  },
  "summary": "inference-api cannot resolve feature-store",
  "confidence": 0.9,
  "evidence": [
    {
      "type": "metric",
      "query": "sum by (reason) (rate(inference_errors_total{namespace=\"inference\"}[1m]))",
      "observation": "dependency_connect_error rose from 0 to ~19/s at 14:05:10",
      "timestamp": "2026-12-07T14:05:10Z"
    },
    {
      "type": "log",
      "observation": "inference-api: ConnectError: [Errno -2] Name or service not known",
      "timestamp": "2026-12-07T14:05:09Z"
    }
  ],
  "remediation": ["Recreate the feature-store Service", "Alert on Services with no DNS record"],
  "usage": { "input_tokens": 182000, "output_tokens": 6100, "cost_usd": 0.85, "steps": 14, "model": "my-model" }
}
```

A diagnosis is **invalid** if it isn't JSON, if the category isn't in the
request's list, if the component is empty and the category isn't `no_fault`,
or if confidence is outside 0–1. Invalid answers are scored as wrong and
listed separately.

## How it's scored

| Field | Used for |
|---|---|
| `root_cause.category` | Must equal the scenario's category, or one of the categories it also accepts when two describe the fault equally well. |
| `root_cause.component` | Must match one of the scenario's accepted components, case-insensitive. A `kind/` or `namespace/` prefix is ignored, so `Service/feature-store` matches `feature-store`. Not checked for `no_fault`. |
| `root_cause.description`, `summary` | Searched for the scenario's mechanism keywords (e.g. "regex"). Reported, not part of pass/fail. |
| `evidence[].query` (type `metric`) | Re-run against Prometheus over the window. The leaderboard shows how many of your cited queries actually return data. |
| `usage` | Shown in the leaderboard as reported. Not verified. |

**Correct** = right category **and** right component. That's the headline
number. There's no LLM judge, so scoring is deterministic and anyone can audit
why an answer passed or failed.

## Rules of fair play

- **Read-only.** A contestant must not change the cluster. The reference agent
  enforces this with a kubectl verb allowlist. Yours should too, or run it with
  a read-only kubeconfig.
- **No scenario knowledge.** Don't look at `scenarios/`, the runner's output
  directory, or the network agent (`incidentbench-system` on the reference
  target) to identify the scenario. The answers are in
  the repo, so this benchmark relies on honesty, like most do. If you report
  results, say how your agent is isolated.
  [contestants/claude-code](../contestants/claude-code/main.py) shows one
  setup, a coding agent with no shell or file tools.
- **Use only the request** for names. A contestant that hardcodes
  `inference-api` will fail on other targets.

## Try your agent without running the benchmark

```bash
make inject SCENARIO=aws-2025-dependency-dns-removed   # terminal 1: hold a fault open
make investigate CONTESTANT=my-agent                   # terminal 2: send one request now
```

`investigate` builds a request for the last 15 minutes, calls your contestant,
and prints its diagnosis. It's the fastest way to iterate.
