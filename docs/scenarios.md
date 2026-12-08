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

requires: [chaos-mesh]                   # capabilities the target must declare

trigger:                                 # sent to contestants as the alert
  alertname: HighErrorRate
  severity: critical
  summary: "{{ .Roles.service.Name }} is failing most requests"

timing:
  observe: 2m                            # let the fault develop before asking
  investigate_timeout: 10m               # per contestant

inject:                                  # run in order
  - delete: { kind: Service, name: "{{ .Roles.dependency.Name }}" }

cleanup: []                              # optional, runs after the automatic restore

answer:
  category: dns_failure                  # from protocol/categories.yaml
  components: ["{{ .Roles.dependency.Name }}"]   # any one counts as correct
  mechanism_keywords: [dns, resolve]     # reported, not scored

expected_signals:                        # for humans and reviewers
  - "service logs: Name or service not known"
```

## Step types

| Step | Example | What it does |
|---|---|---|
| `apply` | `apply: partition.yaml` | Server-side apply of a manifest in the folder (any kind, including Chaos Mesh CRDs). |
| `patch` | `patch: { kind: ConfigMap, name: x, file: p.yaml }` | Merge patch (default), `type: strategic` or `type: json`. Use `file` or `inline`. |
| `delete` | `delete: { kind: Service, name: x }` | Deletes an object. |
| `copy` | `copy: { from: {kind: Secret, name: a}, to: {kind: Secret, name: b}, fields: [data] }` | Replaces top-level fields of one object with another's. |
| `restart` | `restart: { kind: Deployment, name: x }` | Same as `kubectl rollout restart`. |

Objects live in the target's namespace. For kinds other than ConfigMap,
Secret, Service, Pod and the apps/v1 workloads, add `apiVersion`.

## Revert is automatic

Before injecting, the runner **snapshots every object the inject steps touch**.
Afterwards it restores them in reverse order: patched objects are put back,
deleted ones recreated (a Service gets a fresh ClusterIP), and objects that
didn't exist before, such as a Chaos Mesh experiment, are deleted. It then runs
any `cleanup` steps and deletes pods stuck in CrashLoopBackOff, so they don't
sit out the kubelet's backoff. Revert runs even when the run is interrupted
with Ctrl-C.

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

## Developing a scenario

```bash
make validate                         # parses and renders every scenario
make inject SCENARIO=my-new-scenario  # hold it open; watch Grafana (localhost:3000)
                                      # Ctrl-C reverts
make bench CONTESTANTS=rules-baseline SCENARIOS=my-new-scenario
```

Before opening a PR, run it at least three times and check:

- **The signature is repeatable.** The same signals move in the same
  direction every run. Write them in `expected_signals`.
- **It's distinguishable.** Note which signals stay flat. Those usually tell
  your scenario apart from a similar one (for example, client-side dependency
  latency rises under both CPU starvation and network delay; the dependency's
  own server-side latency doesn't).
- **It recovers.** `make health` passes within a couple of minutes of revert.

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
