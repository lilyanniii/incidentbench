# Milestone 1 — Findings from the first end-to-end run

Date: 2026-11-17. Single-node kind cluster on a 16 GB Linux Mint laptop.

**Result:** `make up && make load` works and every Grafana panel responds to load.
The "Done when" condition for Milestone 1 is met.

## Environment setup

| Item | What happened |
|---|---|
| Tool versions | kind v0.33.0, kubectl v1.37.2, helm v4.3.2, Docker 29.10.0, kube-prometheus-stack chart 93.3.0 |
| kind / kubectl / helm | Installed to `~/.local/bin` without sudo; each download checked against its published checksum. |
| Docker on Linux Mint | Docker's apt repo has no packages for Mint's own codename ("zena"). Use the Ubuntu base codename (`noble`) instead. |
| `docker` group | Membership only applies to new login sessions. Until you log out and back in, run commands with `sg docker -c "..."`. |
| Helm 4 | `helm upgrade --install ... --wait` worked unchanged with kube-prometheus-stack. |
| `make up` time | About 5 minutes from nothing, most of it spent installing the monitoring stack. |

## Load test result

4-minute burst run: 20 rps baseline with 30-second bursts to 80 rps every 2 minutes, 2 sim-service replicas.

- 8,479 requests, all HTTP 200 (0 errors)
- Load generator's view at the end: p50 70 ms, p99 ~155 ms

Each panel's range over the run (from Prometheus range queries):

| Panel | Min → Max |
|---|---|
| Throughput | 16 → 62 req/s (a 1-minute average smooths the 30-second bursts) |
| Latency p50 | 64 ms → 325 ms |
| Latency p95 | 108 ms → 883 ms |
| Latency p99 | 143 ms → 977 ms |
| Queue depth | 0 → 27 |
| Downstream latency (seen from sim-service), p50 / p99 | 24–35 ms / 70–94 ms |
| Downstream latency (measured by downstream), p50 / p99 | ~21 ms / 82–90 ms (flat) |
| CPU usage | up to 0.47 cores per sim-service pod (limit is 0.5) |
| CPU throttled ratio | up to 0.80 |
| Pod restarts | 0 |
| Ready pods | 2 sim-service, 1 downstream |

## Bugs found and fixed

1. **`/metrics` returned a redirect.** Mounting `prometheus_client`'s ASGI app with
   `app.mount("/metrics", ...)` makes `/metrics` answer with a 307 redirect to `/metrics/`.
   Prometheus follows redirects, but `curl` without `-L` gets an empty body.
   Fix: serve `generate_latest()` from a plain `@app.get("/metrics")` route.
2. **Error rate panel was blank with zero errors.** A labelled counter series doesn't exist
   until it is first incremented, so `rate(sim_requests_total{status="error"}[1m])` returned
   nothing and the whole ratio was empty. Fix: `(... or vector(0)) / ...` in the panel query.
   (Another option is to initialise the label in code: `REQUESTS.labels(status="error")` at startup.)
3. **`kubectl rollout status deployment` with no name** isn't reliable across kubectl versions.
   Replaced with `kubectl wait --for=condition=Available deployment --all`.

## Observations to carry into Milestone 2

- **Correction (found in Milestone 2): traffic was not balanced across pods.** The load generator
  reused keep-alive connections, and a k8s Service balances per connection, so one pod took
  ~85% of requests. The "saturation" below was most likely one pod taking most of the burst.
  The load generator now opens a fresh connection per request.
- **The bursts already saturate sim-service.** At 80 rps, CPU reaches the 500m limit, CPU is
  throttled up to 80% of the time, the queue grows to 27, and p99 approaches 1 s. Bursts on their
  own look a lot like a mild cpu-stress incident. **Run chaos scenarios under steady load**,
  or the ground-truth signatures will mix with burst effects.
- **Throttling shows up at pod startup.** Right after a restart, the throttled ratio read about
  0.7 with no traffic. This is probably the startup CPU calibration plus Python imports. Expect a
  brief throttling spike after pod-kill, and don't record it as part of the cpu-stress signature.
- **Downstream latency is flat on both sides under burst load.** The difference between the
  two sides (~3–10 ms) is network and client overhead. That makes downstream-latency injection
  easy to spot: the sim-service side should rise while the downstream side stays flat, since
  Chaos Mesh adds the delay on the network.
- **Restarts won't catch pod-kill.** A killed pod is replaced by a new pod with a new name, so
  `kube_pod_container_status_restarts_total` stays at 0. The "Ready pods" panel dipping is the
  signal to watch.
- **Pod series stay around after rollouts.** Old pod names stay visible in per-pod panels for
  a few minutes. Harmless, but it makes Ready pods briefly show extra series.

## Open items

- `harness/sim-service/app/` was written by Claude Code at the user's request, as a reference.
  The plan is to delete it and re-implement task 1.2 against
  [CONTRACT.md](../harness/sim-service/CONTRACT.md).
- Log out and back in so `docker` works without `sg`.
