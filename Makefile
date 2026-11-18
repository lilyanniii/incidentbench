CLUSTER      ?= sre-agent
KPS_VERSION  ?= 93.3.0
# Load generator knobs:  make load MODE=burst RPS=20 BURST_RPS=80 DURATION=600
MODE         ?= steady
RPS          ?= 20
BURST_RPS    ?= 80
DURATION     ?= 600

KUBECTL := kubectl --context kind-$(CLUSTER)
HELM    := helm --kube-context kind-$(CLUSTER)

.DEFAULT_GOAL := help
.PHONY: help check-tools up down cluster-up cluster-down build build-downstream build-sim build-loadgen \
        observability deploy load load-stop load-logs status

help: ## Show available targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

check-tools: ## Verify required CLIs are installed
	@for t in docker kind kubectl helm; do command -v $$t >/dev/null || { echo "missing: $$t (see README prerequisites)"; exit 1; }; done
	@docker info >/dev/null 2>&1 || { echo "docker daemon not reachable"; exit 1; }
	@echo "all tools present"

# ---------- whole stack ----------

up: check-tools cluster-up observability build deploy ## Create cluster, install monitoring, build + deploy harness
	@echo ""
	@echo "Grafana:    http://localhost:3000  (admin / admin) -> dashboard 'Harness overview'"
	@echo "Prometheus: http://localhost:9090"
	@echo "Next:       make load"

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

status: ## Show harness and monitoring pods
	$(KUBECTL) get pods -n harness -o wide
	$(KUBECTL) get pods -n monitoring
