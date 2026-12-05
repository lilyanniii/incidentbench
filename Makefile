CLUSTER      ?= sre-agent
KPS_VERSION  ?= 93.3.0
CHAOS_VERSION ?= 2.8.8
# Load generator knobs:  make load MODE=burst RPS=20 BURST_RPS=80 DURATION=600
MODE         ?= steady
RPS          ?= 20
BURST_RPS    ?= 80
DURATION     ?= 600

KUBECTL := kubectl --context kind-$(CLUSTER)
HELM    := helm --kube-context kind-$(CLUSTER)

.DEFAULT_GOAL := help
.PHONY: help check-tools up down cluster-up cluster-down build build-downstream build-sim build-loadgen \
        observability deploy load load-stop load-logs status chaos-install chaos-stop chaos-status \
        alerting agent-setup agent-run agent-test

AGENT_CONFIG ?= config/sim-harness.yaml
AGENT_PY     := agent/.venv/bin/python

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

check-tools: ## Verify required CLIs are installed
	@for t in docker kind kubectl helm; do command -v $$t >/dev/null || { echo "missing: $$t (see README prerequisites)"; exit 1; }; done
	@docker info >/dev/null 2>&1 || { echo "docker daemon not reachable"; exit 1; }
	@echo "all tools present"

# ---------- whole stack ----------

up: check-tools cluster-up observability chaos-install build deploy alerting ## Create cluster, install monitoring, build + deploy harness
	@echo ""
	@echo "Grafana:    http://localhost:3000  (admin / admin) -> dashboard 'Harness overview'"
	@echo "Prometheus: http://localhost:9090"
	@echo "Next:       make load   (and make agent-run in another terminal)"

down: cluster-down ## Tear everything down

# ---------- 1.1 cluster ----------

cluster-up: ## Create the single-node kind cluster (idempotent)
	@kind get clusters 2>/dev/null | grep -qx $(CLUSTER) \
		&& echo "cluster $(CLUSTER) already exists" \
		|| kind create cluster --config deploy/kind/kind-config.yaml --wait 120s

cluster-down: ## Delete the kind cluster
	kind delete cluster --name $(CLUSTER)

# ---------- 1.4 images ----------
# Images are tagged :dev and pushed straight into the kind node with `kind load`,
# so no registry is involved (the manifests use imagePullPolicy: Never).

build: build-downstream build-sim build-loadgen ## Build all images and load them into kind

build-downstream:
	docker build -t downstream:dev harness/downstream
	kind load docker-image downstream:dev --name $(CLUSTER)

build-sim:
	@test -f harness/sim-service/app/main.py || { \
		echo "WARNING: harness/sim-service/app/main.py not found (task 1.2). Skipping the sim-service image;"; \
		echo "         its pods will stay in ErrImageNeverPull until you write it and run 'make build deploy'."; \
		exit 0; }; \
	docker build -t sim-service:dev harness/sim-service && \
	kind load docker-image sim-service:dev --name $(CLUSTER)

build-loadgen:
	docker build -t loadgen:dev harness/loadgen
	kind load docker-image loadgen:dev --name $(CLUSTER)

# ---------- 1.5 observability ----------

observability: ## Install kube-prometheus-stack (lean values)
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null 2>&1 || true
	helm repo update prometheus-community >/dev/null
	$(HELM) upgrade --install kps prometheus-community/kube-prometheus-stack \
		--version $(KPS_VERSION) --namespace monitoring --create-namespace \
		-f deploy/observability/kps-values.yaml --wait --timeout 10m

# ---------- deploy harness + monitors + dashboard ----------

deploy: ## Apply harness manifests, ServiceMonitors and the Grafana dashboard
	$(KUBECTL) apply -k deploy/k8s
	$(KUBECTL) apply -k deploy/observability
	# Restart so pods pick up a freshly loaded :dev image (the tag doesn't change).
	$(KUBECTL) -n harness rollout restart deployment
	-$(KUBECTL) -n harness wait --for=condition=Available deployment --all --timeout 90s

# ---------- 1.7 load ----------

load: ## Start the load generator Job (MODE=steady|burst RPS= BURST_RPS= DURATION=)
	-@$(KUBECTL) -n harness delete job loadgen --ignore-not-found --wait >/dev/null
	sed -e 's/__MODE__/$(MODE)/' -e 's/__RPS__/$(RPS)/' -e 's/__BURST_RPS__/$(BURST_RPS)/' \
	    -e 's/__DURATION__/$(DURATION)/' deploy/k8s/loadgen-job.yaml | $(KUBECTL) apply -f -
	@echo "loadgen running ($(MODE), $(RPS) rps, $(DURATION)s). Follow it with: make load-logs"

load-stop: ## Stop the load generator
	$(KUBECTL) -n harness delete job loadgen --ignore-not-found

load-logs: ## Tail load generator output
	$(KUBECTL) -n harness logs -f job/loadgen

# ---------- 2.1 chaos ----------
# Scenarios are the files in deploy/chaos/ (minus the values file):
#   make chaos-pod-kill | chaos-cpu-stress | chaos-downstream-latency

chaos-install: ## Install Chaos Mesh
	helm repo add chaos-mesh https://charts.chaos-mesh.org >/dev/null 2>&1 || true
	helm repo update chaos-mesh >/dev/null
	$(HELM) upgrade --install chaos-mesh chaos-mesh/chaos-mesh \
		--version $(CHAOS_VERSION) --namespace chaos-mesh --create-namespace \
		-f deploy/chaos/chaos-mesh-values.yaml --wait --timeout 10m

chaos-stop: ## End all running chaos experiments (the system recovers)
	$(KUBECTL) -n harness delete podchaos,stresschaos,networkchaos --all

chaos-status: ## List chaos experiments and their state
	$(KUBECTL) -n harness get podchaos,stresschaos,networkchaos

# Explicit targets above take precedence over this pattern rule.
# Delete first so re-running a scenario starts it again instead of being a no-op.
chaos-%: ## Run a scenario: chaos-pod-kill, chaos-cpu-stress, chaos-downstream-latency
	@test -f deploy/chaos/$*.yaml || { echo "no scenario deploy/chaos/$*.yaml"; exit 1; }
	-@$(KUBECTL) delete -f deploy/chaos/$*.yaml --ignore-not-found >/dev/null
	$(KUBECTL) apply -f deploy/chaos/$*.yaml
	@echo "injected '$*' at $$(date -u +%H:%M:%SZ). Watch Grafana; 'make chaos-stop' ends it early."

# ---------- 3.x agent ----------

alerting: ## Point Alertmanager's webhook at the agent running on this machine
	@HOST_IP=$$(docker network inspect kind -f '{{range .IPAM.Config}}{{.Gateway}} {{end}}' | tr ' ' '\n' | grep -E '^[0-9]+(\.[0-9]+){3}$$' | head -1); \
	test -n "$$HOST_IP" || { echo "could not find the kind network gateway"; exit 1; }; \
	sed 's/__HOST_IP__/'"$$HOST_IP"'/' deploy/observability/agent-endpoint.yaml | $(KUBECTL) apply -f - >/dev/null; \
	echo "Alertmanager -> http://$$HOST_IP:8080/alerts (the agent must listen on 0.0.0.0:8080)"

agent-setup: ## Create the agent's virtualenv and install dependencies
	python3 -m venv agent/.venv
	$(AGENT_PY) -m pip install -q -r agent/requirements.txt -r agent/requirements-dev.txt

agent-run: ## Run the agent server (AGENT_CONFIG=config/sim-harness.yaml)
	cd agent && .venv/bin/python -m sre_agent ../$(AGENT_CONFIG)

agent-test: ## Run the agent's tests
	cd agent && .venv/bin/python -m pytest -q

status: ## Show harness, monitoring and chaos pods
	$(KUBECTL) get pods -n harness -o wide
	$(KUBECTL) get pods -n monitoring
	-$(KUBECTL) get pods -n chaos-mesh
