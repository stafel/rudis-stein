BINARY  := bin/shop-sim
IMAGE   ?= localhost/shop-sim:0.1.0
VERSION ?= 0.1.0-dev
COMPOSE := $(shell command -v podman >/dev/null 2>&1 && echo "podman compose" || echo "docker compose")

.PHONY: build test vet fmt image up down load plan run serve clean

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
