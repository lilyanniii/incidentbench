# Sim service — interface contract (task 1.2, owned by you)

The implementation is yours. This file only fixes the **interface** that the
Dockerfile, the k8s manifests, the load generator, and the Grafana dashboard
already assume. If you rename something, update the matching place listed below.

## Code layout

- Your FastAPI app object must be importable as `app.main:app`, so it lives in
  `harness/sim-service/app/main.py` (add an empty `app/__init__.py`).
- Dependencies go in `requirements.txt` (fastapi, uvicorn, prometheus-client,
  httpx are already listed).
- It listens on port **8000** (set in the Dockerfile).

## HTTP endpoints

| Endpoint | Used by | Notes |
|---|---|---|
| `POST /predict` | loadgen | Body is JSON like `{"prompt": "..."}`. Return 200 on success and 5xx on failure. |
| `GET /metrics` | Prometheus | Prometheus text format (`prometheus_client`). |
| `GET /healthz` | k8s probes | Return 200 when the process can serve traffic. |

## Environment variables (set in `deploy/k8s/sim-service.yaml`)

| Var | Value in cluster |
|---|---|
| `DOWNSTREAM_URL` | `http://downstream.harness.svc.cluster.local:8000/work` |

Add your own tunables (queue size, worker count, latency params) as env vars too.

## Metrics (the Grafana dashboard queries these exact names)

| Metric | Type | Labels | Dashboard panel |
|---|---|---|---|
| `sim_requests_total` | Counter | `status` = `ok` \| `error` | Throughput, Error rate |
| `sim_request_latency_seconds` | Histogram | none | p50 / p95 / p99 latency |
| `sim_queue_depth` | Gauge | none | Queue depth |
| `sim_downstream_latency_seconds` | Histogram | none | Downstream call latency |

The error count is `sim_requests_total{status="error"}`. One counter with a status
label is the usual Prometheus pattern, because error rate becomes one ratio over the
same metric. You can also add a separate `sim_errors_total{reason=...}` counter if
you want error reasons. Nothing depends on it.

Pick histogram buckets that cover your latency distribution and its tail.
`histogram_quantile` can only interpolate inside the buckets you define.

## Things worth thinking about (interview material)

- What distribution makes latency "realistic"? Why is a normal distribution a poor fit?
- How does a bounded queue behave when arrivals outpace service? What should happen when it is full?
- What should `/predict` do when the downstream call is slow or fails: timeout, retry, or fail fast?
- Should the latency histogram include time spent waiting in the queue?
