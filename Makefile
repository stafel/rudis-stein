BINARY  := bin/shop-sim
IMAGE   ?= localhost/shop-sim:0.1.0
VERSION ?= 0.1.0-dev
# Architectures for `make image-multi`: Debian/x86 SBC (amd64) and Raspberry Pi
# 4/5, Apple Silicon, arm64 servers (arm64).
PLATFORMS ?= linux/amd64,linux/arm64
COMPOSE := $(shell command -v podman >/dev/null 2>&1 && echo "podman compose" || echo "docker compose")
PYTHON  ?= $(shell test -x .venv/bin/python && echo .venv/bin/python || echo python3)

# Evaluation harness knobs.
EVAL_VARIANT ?= leak-to-field
EVAL_WINDOW  ?= 45m
EVAL_PROFILE ?= vm
EVAL_ARGS    ?=

.PHONY: build test vet fmt image image-multi image-push up down load plan run serve clean \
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
