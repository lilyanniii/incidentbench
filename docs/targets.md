# Benchmarking against your own workload

The reference target (`target/`) is a small inference API with a TLS
dependency. It's there so the benchmark runs on a laptop out of the box. The
runner itself knows no workload, namespace or metric names. All of that comes
from a target file.

To point IncidentBench at a different workload:

1. **Write a target file**, modeled on [target/target.yaml](../target/target.yaml):
   - `namespace`, `kube_context`, `prometheus_url`
   - `workloads`, each with a unique `role`. Scenarios refer to roles
     (`service`, `dependency`), not names. Add `config_map` / `secret` where
     scenarios need them.
   - `health.checks`: PromQL that must hold before each injection. Usually
     traffic flowing, low error ratio, sane latency.
   - `capabilities`: what your workload supports. A scenario that `requires`
     a capability your target lacks fails validation instead of running badly.
   - `signals`: named PromQL that scenario checks build on, such as
     `error_ratio` and `dependency_served_rate`. Copy the reference target's
     list and rewrite each expression for your metrics. `incidentbench
     validate` names any signal a scenario needs and your file lacks.
   - `network_agent`: the namespace and labels of the `netfault` node agent
     that runs scenarios' `network` steps. Deploy
     [cluster/netfault](../cluster/netfault/daemonset.yaml) to your cluster
     (`make network-agent` does it on kind), outside the namespace contestants
     investigate. Scenarios with a `network` step fail to load without it.
2. **Point `bench.yaml` at it** with `target: path/to/your-target.yaml`.
3. **Run `incidentbench validate`.** It renders every scenario against your
   target and tells you what's missing.

Scenarios that only touch Kubernetes objects or the network (DNS, selector,
partition, packet loss) work on any target with `service` and `dependency`
roles. The
config-push scenarios need a service that hot-reloads a ConfigMap and fails in
the documented way, which is why they `require: [hot-reload-config]`.

Never run the benchmark against a cluster that serves real users. Scenarios
delete Services and cut network paths on purpose.
