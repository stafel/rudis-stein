BINARY  := bin/shop-sim
# The registry the release workflow publishes to. Building locally under the same
# tag means `make image` then `make up` never reaches the network.
REGISTRY ?= ghcr.io/stafel/rudis-stein
IMAGE   ?= $(REGISTRY):0.1.0
TAG     ?= 0.1.0
VERSION ?= 0.1.0-dev
# Architectures for `make image-multi`: Debian/x86 SBC (amd64) and Raspberry Pi
# 4/5, Apple Silicon, arm64 servers (arm64).
PLATFORMS ?= linux/amd64,linux/arm64
COMPOSE := $(shell command -v podman >/dev/null 2>&1 && echo "podman compose" || echo "docker compose")
PYTHON  ?= $(shell test -x .venv/bin/python && echo .venv/bin/python || echo python3)

# The whole lab is one namespace (charts/otel-lab installs everything into it),
# so `kubectl -n $(NAMESPACE) get pods` is the entire stack.
NAMESPACE ?= otel-lab
CHART     := charts/otel-lab

# Evaluation harness knobs.
EVAL_VARIANT ?= leak-to-field
EVAL_WINDOW  ?= 45m
EVAL_PROFILE ?= vm
EVAL_ARGS    ?=

.PHONY: build test vet fmt image image-multi image-push tag up down load plan run serve clean \
        deps bootstrap install uninstall helm-install helm-uninstall \
        verify arch smoke ui login public-check \
        eval-deps eval-capture eval-oracle eval eval-test eval-lint eval-rejudge

build: ## build the binary
	go build -trimpath -ldflags "-X github.com/rudisstein/shop-sim/internal/cli.Version=$(VERSION)" -o $(BINARY) ./cmd/shop-sim

test: ## run the test suite
	go test ./...

vet: ## static checks
	go vet ./...

fmt: ## format
	gofmt -l -w .

plan: build ## print the timeline and volume of the default run
	$(BINARY) plan --window 45m

image: ## build the container image with podman
	podman build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

image-multi: ## build a multi-arch manifest list ($(PLATFORMS))
	podman build --platform $(PLATFORMS) --manifest $(IMAGE) --build-arg VERSION=$(VERSION) .

image-push: image-multi ## push the multi-arch manifest to the registry in $(IMAGE)
	podman manifest push --all $(IMAGE) docker://$(IMAGE)

tag: ## tag and push a release; CI then builds the image and the binaries (V=X.Y.Z)
	@test "$(origin VERSION)" = "command line" || { echo "usage: make tag VERSION=X.Y.Z" >&2; exit 2; }
	git tag -a "v$(VERSION)" -m "v$(VERSION)"
	git push origin "v$(VERSION)"

up: ## start the local lab stack
	cd deploy/compose && $(COMPOSE) up -d

down: ## stop the local lab stack
	cd deploy/compose && $(COMPOSE) down -v

load: build ## load the incident into the local lab stack
	$(BINARY) load --otlp localhost:4317

run: build ## live run at 50x against the local lab stack
	$(BINARY) run --speed 50 --otlp localhost:4317

serve: build ## live run with the control API
	$(BINARY) serve --speed 50 --control :8081 --otlp localhost:4317

clean:
	rm -rf bin

# ---------------------------------------------------------------------------
# cluster lab: the primary deployment path (k3s + Argo CD, one apply)
# ---------------------------------------------------------------------------

deps: ## vendor the chart's subcharts (committed, so a sync never needs a repo)
	helm dependency build $(CHART)

bootstrap: ## install Argo CD if missing, then apply the one Application
	./deploy/argocd/bootstrap.sh

# The same chart without Argo CD at all. Useful for a first look before Argo is
# installed, and it is what `make verify` renders.
helm-install: deps ## install the lab with helm only (no Argo CD)
	helm upgrade --install otel-lab $(CHART) \
		--namespace $(NAMESPACE) --create-namespace --wait \
		--timeout 10m

helm-uninstall: ## remove a helm-installed lab
	helm uninstall otel-lab --namespace $(NAMESPACE) --ignore-not-found
	kubectl delete namespace --ignore-not-found $(NAMESPACE)

install: ## apply the app-of-apps into an existing Argo CD
	kubectl apply -f deploy/argocd/app-of-apps.yaml

uninstall: ## remove the Application and the namespace it created
	kubectl delete -f deploy/argocd/app-of-apps.yaml --ignore-not-found
	# The load Job is an Argo hook, so Argo put its hook-finalizer on it. With the
	# Application gone, nothing is left to remove that finalizer and the namespace
	# would hang in Terminating forever - after which the next `make bootstrap`
	# silently creates nothing. Clearing it only for jobs we own.
	@for j in $$(kubectl -n $(NAMESPACE) get jobs -o name 2>/dev/null | grep shop-sim); do \
		echo "clearing hook finalizer on $$j"; \
		kubectl -n $(NAMESPACE) patch "$$j" --type merge -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true; \
	done
	kubectl delete namespace --ignore-not-found --timeout=180s $(NAMESPACE) || \
		echo "namespace still terminating; re-run 'make uninstall' in a minute"

verify: ## render every app and lint the manifests and dashboards (no cluster)
	./scripts/verify.sh

arch: ## every image must exist for linux/amd64 and linux/arm64 (needs network)
	./scripts/check-arch.py

smoke: ## end to end: telemetry in, all three backends queried back out
	./scripts/smoke-test.sh

public-check: ## prove the published image pulls without credentials (TAG=0.1.0)
	./scripts/check-public-image.py "$(REGISTRY):$(TAG)"

login: ## print the grafana admin credentials the cluster actually uses
	@printf 'user:     %s\n' "$$(kubectl -n $(NAMESPACE) get secret grafana -o jsonpath='{.data.admin-user}' 2>/dev/null | base64 -d)"
	@printf 'password: %s\n' "$$(kubectl -n $(NAMESPACE) get secret grafana -o jsonpath='{.data.admin-password}' 2>/dev/null | base64 -d)"

ui: ## port-forward grafana, prometheus, tempo and loki (ctrl-c stops all)
	@echo "grafana    http://localhost:3000   (admin / admin)"
	@echo "prometheus http://localhost:9090"
	@echo "tempo      http://localhost:3200"
	@echo "loki       http://localhost:3100"
	@echo "shop-sim   http://localhost:8081/status  (control API)"
	@echo "alert-sink log: kubectl -n $(NAMESPACE) logs -f deploy/alert-sink"
	@trap 'kill 0' EXIT INT TERM; \
	kubectl -n $(NAMESPACE) port-forward svc/grafana 3000:80 & \
	kubectl -n $(NAMESPACE) port-forward svc/prometheus-server 9090:80 & \
	kubectl -n $(NAMESPACE) port-forward svc/tempo 3200:3200 & \
	kubectl -n $(NAMESPACE) port-forward svc/loki 3100:3100 & \
	kubectl -n $(NAMESPACE) port-forward svc/shop-sim 8081:8081 & \
	wait

# ---------------------------------------------------------------------------
# telemetry evaluation (no collector, no container runtime required)
# ---------------------------------------------------------------------------

eval-deps: ## install the harness dependencies into .venv
	$(PYTHON) -m pip install -q -r eval/requirements.txt

eval-capture: build ## capture the default run as JSONL only
	$(PYTHON) eval/run.py --capture-only --variant $(EVAL_VARIANT) \
		--window $(EVAL_WINDOW) --profile $(EVAL_PROFILE) $(EVAL_ARGS)

eval-oracle: build ## deterministic oracle only (no model, no cost)
	$(PYTHON) eval/run.py --skip-agent --variant $(EVAL_VARIANT) \
		--window $(EVAL_WINDOW) --profile $(EVAL_PROFILE) $(EVAL_ARGS)

eval: build ## capture + oracle + investigator + judge + report
	$(PYTHON) eval/run.py --variant $(EVAL_VARIANT) \
		--window $(EVAL_WINDOW) --profile $(EVAL_PROFILE) $(EVAL_ARGS)

eval-test: ## run the harness test suite
	$(PYTHON) -m pytest eval/tests -q

eval-rejudge: ## re-run only the judge for a finished run (RUN=<dir>, no re-investigation)
	$(PYTHON) eval/rejudge.py $(RUN)

eval-lint: ## byte-compile the harness (cheap syntax check)
	$(PYTHON) -m compileall -q eval
