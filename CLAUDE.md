# Working in this repo

IncidentBench benchmarks AI incident-response agents against Kubernetes
failures modeled on real, public outages. Read [README.md](README.md) first.

- The runner (`bench/`, Go) must not know workload, namespace or metric names.
  They come from `target/target.yaml` and scenario templates.
- Scenarios are data (`scenarios/<id>/`). Each one cites a real public
  postmortem and states its fidelity honestly. See [docs/scenarios.md](docs/scenarios.md).
- The contestant protocol is versioned (`bench/internal/protocol`,
  `protocol/*.schema.json`, `docs/protocol.md`). Change all three together, and
  bump the version on breaking changes.
- Contestants are read-only and must not read `scenarios/` or `results/`.
- Run `make test` and `make validate` before committing.
- A new or changed scenario also needs `make check-promql`, then
  `make verify SCENARIOS=<id>` on a live cluster (see docs/scenarios.md).
- Commits use Conventional Commits and branches are named `<type>/<kebab-case>`.
  `make test` checks both; `make hooks` blocks bad ones at commit and push time.
  The rules live in `scripts/gitlint.py`.
