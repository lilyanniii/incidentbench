# Writing a scenario

A scenario reproduces the **failure mechanism of a real, publicly documented
outage** on the reference target, and records the answer an investigator
should reach. Scenarios are data: one folder under `scenarios/` with a
`scenario.yaml` and any manifests or patches it uses. You never touch the Go
runner to add one.

## Rules

1. **A real incident with a public postmortem.** Link the company's own
   write-up (or its status-page incident) in `incident.references`. Secondary
   coverage doesn't count as the primary source.
2. **Reproduce the mechanism, not the scale.** Write the `fidelity` note
   honestly: what's faithful, and what's left out.
3. **The trigger describes a symptom.** "Error rate above 5%", never "DNS is
   broken". The trigger is all the contestant is told.
4. **The answer must be decidable from evidence in the cluster.** If you can't
   find the cause yourself with kubectl, Prometheus and logs, an agent can't
   either.
5. **No hardcoded names.** Refer to workloads by role through templates, so the
   scenario works on any target with the same roles and capabilities.

## Anatomy

```yaml
id: aws-2025-dependency-dns-removed      # must equal the folder name
title: The dependency's DNS record disappears

incident:
  company: AWS
  date: 2025-10-20
  name: DynamoDB regional endpoint left with an empty DNS record
  impact: ...
  summary: ...
  references: [https://aws.amazon.com/message/101925/]
  fidelity: ...

requires: []                             # capabilities the target must declare, such as hot-reload-config

trigger:                                 # sent to contestants as the alert
  alertname: HighErrorRate
  severity: critical
  summary: "{{ .Roles.service.Name }} is failing most requests"

timing:
  observe: 2m                            # let the fault develop before asking
  investigate_timeout: 10m               # per contestant

inject:                                  # run in order
  - delete: { kind: Service, name: "{{ .Roles.dependency.Name }}" }

cleanup: []                              # optional, runs after the automatic restore; no network steps

answer:
  category: dns_failure                  # from protocol/categories.yaml
  also_accept: [service_discovery]       # optional: other categories that fit the fault equally well
  components: ["{{ .Roles.dependency.Name }}"]   # any one counts as correct
  mechanism_keywords: [dns, resolve]     # reported, not scored

expected_signals:                        # for humans and reviewers
  - "service logs: Name or service not known"

checks:                                  # the same evidence, as tests (required)
  - name: dependency no longer scraped
    query: '{{ .Signals.dependency_scraped }}'   # named PromQL from target.yaml
    max: 0
  - name: crash reason logged
    log: { role: service, contains: "exiting", previous: true }
```

## Step types

| Step | Example | What it does |
|---|---|---|
| `apply` | `apply: manifest.yaml` | Server-side apply of a manifest in the folder, any kind. |
| `patch` | `patch: { kind: ConfigMap, name: x, file: p.yaml }` | Merge patch (default), `type: strategic` or `type: json`. Use `file` or `inline`. |
| `delete` | `delete: { kind: Service, name: x }` | Deletes an object. |
| `copy` | `copy: { from: {kind: Secret, name: a}, to: {kind: Secret, name: b}, fields: [data] }` | Replaces top-level fields of one object with another's. |
| `restart` | `restart: { kind: Deployment, name: x }` | Same as `kubectl rollout restart`. |
| `network` | `network: { role: dependency, loss: { percent: 35, correlation: 25 } }` | Drops a share of the packets that every pod of `role` sends. `correlation` (0-100, default 0) makes losses come in bursts. |
| `network` | `network: { role: dependency, block: { peer: service, mode: all } }` | Drops all traffic between every pod of `role` and the pods of `peer`, in both directions. `mode: one` cuts off one `peer` pod, picked at random. `mode` defaults to `all`. |

Objects live in the target's namespace. For kinds other than ConfigMap,
Secret, Service, Pod and the apps/v1 workloads, add `apiVersion`.

Every object in an `apply` manifest must set
`namespace: "{{ .Namespace }}"`. An applied object is there for contestants
to find. A manifest that leaves the namespace out, or names any other
namespace, fails to load.

A `network` step sets exactly one of `loss` and `block`. It changes no
Kubernetes object. The runner execs `netfault` in the target's network agent
(see [targets.md](targets.md)) on the node of each pod of `role`. `netfault`
adds the fault inside that pod's network namespace with `tc` or `iptables`.
Contestants see the effect in metrics and logs, and nothing in the target's
namespace names the tool. A `block` step puts its rules on the `role` side
and matches the `peer` pods' IPs. Put the side that receives connections in
`role`: a client reaches a Service through its ClusterIP, which the node
translates to a pod IP outside the client pod's network namespace.

## Revert is automatic

Before injecting, the runner **snapshots every object the inject steps touch**.
Afterwards it clears network faults from every current pod of each `network`
step's role. It then restores the snapshots in reverse order: patched objects
are put back, deleted ones recreated (a Service gets a fresh ClusterIP), and
objects that didn't exist before are deleted. It then runs
any `cleanup` steps and deletes pods stuck in CrashLoopBackOff, so they don't
sit out the kubelet's backoff. Revert runs even when the run is interrupted
with Ctrl-C. If revert fails, the fault may still be in place, so the run
aborts instead of scoring the next scenario on a broken target.

## Templates

Every file in the folder is rendered with Go's `text/template` against the
target before use:

| Expression | Value (reference target) |
|---|---|
| `{{ .Namespace }}` | `inference` |
| `{{ .Roles.service.Name }}` | `inference-api` |
| `{{ .Roles.service.ConfigMap }}` | `inference-api-config` |
| `{{ .Roles.dependency.Name }}` | `feature-store` |
| `{{ .Roles.dependency.Secret }}` | `feature-store-tls` |
| `{{ range $k, $v := .Roles.dependency.Labels }}` | `app: feature-store` |

Referring to a role or field the target doesn't define is an error at load
time, not a silent empty string.

## Checks

Every scenario lists `checks`: the evidence it must leave, as tests. A check
is either PromQL that must land within `min` and/or `max`, or a substring
that a role's pod logs must contain (`previous: true` reads the last crashed
container). Checks are evaluated once, at the end of the observe period.

Write queries with the target's named signals (`{{ .Signals.error_ratio }}`),
not its metric names, so the scenario ports to other targets. A scenario that
uses a signal the target lacks fails to load. Add new signals to the target
file. Wrap a signal in `max_over_time((...)[2m:15s])` to check that something
held for the whole observe period, not just at its end.

## Developing a scenario

```bash
make validate                         # parses and renders every scenario
make check-promql                     # parses every PromQL check with promtool (Docker, no cluster)
make inject SCENARIO=my-new-scenario  # hold it open; watch Grafana (localhost:3000)
                                      # Ctrl-C reverts
make verify SCENARIOS=my-new-scenario # inject 3 times with no contestants; run every check
```

`make verify` is the bar for a new or changed scenario. Each run waits for a
healthy baseline, injects, lets the fault develop, and then checks:

- **The scenario's own checks.** The same signals move the same way every
  run. Include the signals that stay flat: they usually tell your scenario
  apart from a similar one (client-side dependency latency rises under both
  CPU starvation and network delay; the dependency's own latency doesn't).
- **No leaks.** No field manager in the target's namespace names the bench,
  and no Event there is about an object outside the core and apps API groups.
  Kubernetes' own controllers emit Events about pods and workloads. An Event
  about any other kind comes from an extension such as a fault tool, and
  names it.
- **It recovers.** The target is healthy again within 5 minutes of revert.

It ends with a per-scenario summary and exits non-zero if any run failed.
`STABLE=2m` shortens the healthy wait before each injection, which makes a
run take about 6 minutes instead of 9; the signals checked all come after
injection.

## Lessons from the existing scenarios

- ConfigMap and Secret volume updates reach pods after a delay of up to
  ~90 seconds (the kubelet sync period). Give config-push scenarios a 3-minute
  `observe`.
- When a process crashes, the errors it was counting die with it. Logs from
  the previous container and Kubernetes events are what survive.
- Histogram quantiles are only as precise as the bucket boundaries.
- Fast self-healing can hide a fault from metrics entirely. Write scenarios
  that leave evidence somewhere, or the benchmark measures luck.
- Pick the answer's accepted `components` generously but honestly. A network
  partition between two workloads can fairly be pinned on either side.
