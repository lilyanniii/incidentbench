CLUSTER       ?= incidentbench
KPS_VERSION   ?= 93.3.0
CHAOS_VERSION ?= 2.8.8
# Benchmark knobs:  make bench CONTESTANTS=rules-baseline SCENARIOS=all RUNS=3
CONTESTANTS   ?= all
SCENARIOS     ?= all
RUNS          ?= 1
# Scenario verification:  make verify SCENARIOS=slack-2021-packet-loss VERIFY_RUNS=3 STABLE=2m
VERIFY_RUNS   ?= 3
STABLE        ?= 5m

KUBECTL := kubectl --context kind-$(CLUSTER)
HELM    := helm --kube-context kind-$(CLUSTER)
BENCH   := bin/incidentbench --context kind-$(CLUSTER)
REF_AGENT := contestants/reference-agent

.DEFAULT_GOAL := help
.PHONY: help check-tools up down cluster-up cluster-down observability chaos-install network-agent build \
        target-deploy target-status bench-build scenarios validate health bench inject investigate \
        contestants-setup test hooks lint-git verify check-promql

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

check-tools: ## Verify required CLIs are installed
	@for t in docker kind kubectl helm go python3; do command -v $$t >/dev/null || { echo "missing: $$t (see README prerequisites)"; exit 1; }; done
	@docker info >/dev/null 2>&1 || { echo "docker daemon not reachable"; exit 1; }
	@echo "all tools present"

# ---------- environment ----------

up: check-tools cluster-up observability chaos-install bench-build build target-deploy ## Create everything: cluster, Prometheus, Chaos Mesh, target workload
	@echo ""
	@echo "Grafana:    http://localhost:3000  (admin / admin) -> dashboard 'Target overview'"
	@echo "Prometheus: http://localhost:9090"
	@echo "Next:       make health, then make bench CONTESTANTS=rules-baseline"

down: cluster-down ## Delete the cluster

cluster-up: ## Create the single-node kind cluster (idempotent)
	@kind get clusters 2>/dev/null | grep -qx $(CLUSTER) \
		&& echo "cluster $(CLUSTER) already exists" \
		|| kind create cluster --name $(CLUSTER) --config cluster/kind-config.yaml --wait 120s

cluster-down: ## Delete the kind cluster
	kind delete cluster --name $(CLUSTER)

observability: ## Install kube-prometheus-stack (lean values)
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
	helm repo update prometheus-community >/dev/null
	$(HELM) upgrade --install kps prometheus-community/kube-prometheus-stack \
		--version $(KPS_VERSION) --namespace monitoring --create-namespace \
		-f cluster/kps-values.yaml --wait --timeout 10m

chaos-install: ## Install Chaos Mesh (network fault scenarios)
	helm repo add chaos-mesh https://charts.chaos-mesh.org >/dev/null 2>&1 || true
	helm repo update chaos-mesh >/dev/null
	$(HELM) upgrade --install chaos-mesh chaos-mesh/chaos-mesh \
		--version $(CHAOS_VERSION) --namespace chaos-mesh --create-namespace \
		-f cluster/chaos-mesh-values.yaml --wait --timeout 10m

network-agent: ## Build the network-fault node agent, load it into kind and deploy it
	docker build -q -t netfault:dev cluster/netfault >/dev/null
	kind load docker-image netfault:dev --name $(CLUSTER)
	$(KUBECTL) apply -f cluster/netfault/daemonset.yaml
	$(KUBECTL) -n incidentbench-system rollout restart daemonset netfault
	$(KUBECTL) -n incidentbench-system rollout status daemonset netfault --timeout 120s

# Images are tagged :dev and loaded straight into the kind node (no registry).
build: ## Build the target's images and load them into kind
	@for img in inference-api feature-store loadgen; do \
		docker build -q -t $$img:dev target/$$img >/dev/null && kind load docker-image $$img:dev --name $(CLUSTER) || exit 1; \
		echo "built $$img:dev"; \
	done

target-deploy: bench-build ## Create TLS secrets and deploy the target workload
	$(KUBECTL) apply -f target/k8s/namespace.yaml
	$(BENCH) setup
	$(KUBECTL) apply -k target/k8s
	$(KUBECTL) -n inference rollout restart deployment
	$(KUBECTL) -n inference rollout status deployment --timeout 180s

target-status: ## Show the target's pods
	$(KUBECTL) -n inference get pods -o wide

# ---------- benchmark ----------

bench-build: ## Build the incidentbench CLI into bin/
	cd bench && go build -o ../bin/incidentbench ./cmd/incidentbench

scenarios: bench-build ## List scenarios and the outages they reproduce
	@$(BENCH) scenarios

validate: bench-build ## Check every scenario against the target
	@$(BENCH) validate

health: bench-build ## Check that the target is healthy right now
	@$(BENCH) health

bench: bench-build ## Run the benchmark (CONTESTANTS= SCENARIOS= RUNS=)
	$(BENCH) run --contestants $(CONTESTANTS) --scenarios $(SCENARIOS) --runs $(RUNS)

inject: bench-build ## Inject one scenario until Ctrl-C (SCENARIO=)
	@test -n "$(SCENARIO)" || { echo "usage: make inject SCENARIO=<id>"; exit 1; }
	$(BENCH) inject $(SCENARIO)

PROMETHEUS_IMAGE ?= quay.io/prometheus/prometheus:v3.5.0
check-promql: bench-build ## Parse every PromQL check with promtool (needs Docker, no cluster)
	@$(BENCH) checks > bin/checks.rules.json
	@docker run --rm -v $(CURDIR)/bin:/w:ro --entrypoint promtool $(PROMETHEUS_IMAGE) check rules /w/checks.rules.json

verify: bench-build ## Inject scenarios with no contestants and check their evidence (SCENARIOS= VERIFY_RUNS= STABLE=)
	$(BENCH) verify --runs $(VERIFY_RUNS) --stable $(STABLE) $(SCENARIOS)

investigate: bench-build ## Run one contestant against the cluster as it is now (CONTESTANT=)
	@test -n "$(CONTESTANT)" || { echo "usage: make investigate CONTESTANT=<name>"; exit 1; }
	$(BENCH) investigate --contestant $(CONTESTANT)

contestants-setup: ## Create the reference agent's virtualenv
	python3 -m venv $(REF_AGENT)/.venv
	$(REF_AGENT)/.venv/bin/pip install -q -r $(REF_AGENT)/requirements.txt

test: ## Unit tests (Go runner and Python contestants)
	cd bench && go test -count=1 ./...  # -count=1: tests read scenario files outside the module
	python3 -m unittest discover -s contestants/rules-baseline -p 'test_*.py'
	python3 -m unittest discover -s contestants/claude-code -p 'test_*.py'
	python3 -m unittest discover -s $(REF_AGENT) -p 'test_tools.py'  # stdlib only: always runs
	@test -x $(REF_AGENT)/.venv/bin/python && cd $(REF_AGENT) && .venv/bin/python -m unittest discover -p 'test_agent.py' || echo "skip reference-agent loop tests (run make contestants-setup)"
	python3 -m unittest discover -s scripts -p 'test_*.py'
	@$(MAKE) --no-print-directory lint-git

# ---------- git conventions ----------

hooks: ## Install the git hooks that check commit messages and branch names
	git config core.hooksPath .githooks
	@echo "hooks installed from .githooks/"

lint-git: ## Check the current branch's name and its commits since the rule began
	@python3 scripts/gitlint.py branch && echo "gitlint: branch and commits ok"
