# nvidia-attribution-mcp. Run `make help` for targets.
SHELL := /bin/bash
export GOTOOLCHAIN := local
# Read the upstream commit from an existing clone with git archive (offline) instead of fetching it by SHA.
# The clone is only read. Leave unset to fetch from GitHub.
export ATTRIBUTION_CLONE
BINARY := bin/nvidia-attribution-mcp
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# The build machine is shared: lower priority, and two packages at a time.
GO := nice -n 10 go
GOPAR := -p 2
GOLANGCI_LINT := $(HOME)/go/bin/golangci-lint
PYTHON := lab/.venv/bin/python

.PHONY: help build vet lint test docs scenarios lab-core lab-record goldens-setup goldens lab-fetch lab-build lab-up lab-down lab-smoke lab-corpus \
	lab-corpus-verify e2e evals

help:
	@echo "  make build              build $(BINARY), static, CGO_ENABLED=0"
	@echo "  make vet                go vet"
	@echo "  make lint               gofmt, go vet, and golangci-lint when $(GOLANGCI_LINT) exists"
	@echo "  make test               unit tests, parity and scenario goldens included; no Service needed"
	@echo "  make docs               rewrite docs/tools.json and docs/tools.md from the server, and the catalog"
	@echo "                          (pkg/catalog/failures.json, enums_gen.go) from the pinned failures.yml (lab-fetch first)"
	@echo "  make scenarios          rewrite testdata/scenarios/*/expected.json; read the diff before committing"
	@echo "  make lab-core           the core packages against the running lab Service (make lab-up first)"
	@echo "  make lab-record         record testdata/scenarios/corpus-*/ from the running lab Service, then make scenarios"
	@echo "  make goldens-setup      create lab/.venv (CPython 3.12 by uv, hashed requirements; uses the network)"
	@echo "  make goldens            lab-fetch, then rewrite testdata/goldens with the pinned Blueprint"
	@echo "  make lab-fetch          fetch the pinned upstream tree into lab/service/.work/src and verify its SHA and tree"
	@echo "                          (ATTRIBUTION_CLONE=<dir> reads it from a local clone with git archive)"
	@echo "  make lab-build          lab-fetch, then build the lab Service image (lab/service/pin.env: LAB_IMAGE)"
	@echo "                          under nice; run it alone on a shared build machine"
	@echo "  make lab-up             start the Service: uid 10001, read-only, no caps, one worker, 127.0.0.1:18000 only"
	@echo "  make lab-smoke          healthz, openapi 2.0.0, one create/observation/attribution/delete cycle with"
	@echo "                          the XID 79 verdict, and the run identity (ro root, cap sets, NoNewPrivs, 1 process)"
	@echo "  make lab-down           stop the Service and remove its network"
	@echo "  make lab-corpus         stage the upstream sample corpus into testdata/lab and write testdata/lab/SOURCES"
	@echo "  make lab-corpus-verify  check testdata/lab against the git blob hashes in testdata/lab/SOURCES (offline)"
	@echo "  make e2e                build, then the e2e suite through the binary against the running lab Service"
	@echo "                          (make lab-up first); writes docs/test-results/$(RESULTS_LABEL)"
	@echo "  make evals              build, then check every answer in docs/evals/evals.xml through the binary"
	@echo "                          against the running lab Service (make lab-up first)"

build:
	CGO_ENABLED=0 $(GO) build $(GOPAR) -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BINARY) \
		./cmd/nvidia-attribution-mcp

vet:
	$(GO) vet $(GOPAR) ./...

lint: vet
	test -z "$$(gofmt -l .)"
	@if [ -x "$(GOLANGCI_LINT)" ]; then $(GOLANGCI_LINT) run ./...; else echo "golangci-lint not found: skipped"; fi

# No -race here: the build machine's kernel has a 47-bit address space, where the race
# detector cannot run.
test:
	$(GO) test $(GOPAR) -count=1 ./...

# The catalog first: the tool schemas take their enums from it.
docs:
	$(GO) test $(GOPAR) -count=1 ./pkg/catalog/ -run 'TestFailuresJSONMatchesThePinnedCatalog|TestGeneratedEnumsMatchTheCatalog' -update
	$(GO) test $(GOPAR) -count=1 ./pkg/server/ -run TestToolDocsMatchTheServer -update

scenarios:
	$(GO) test $(GOPAR) -count=1 ./pkg/server/ -run TestScenarios -update-scenarios

# The core packages (log root, connector, Service client) against the running lab Service
# (make lab-up): the representative corpus jobs, checked against the manifest.
lab-core:
	$(GO) vet -tags lab ./tests/lab/
	LAB_PORT=$${LAB_PORT:-18000} $(GO) test -tags lab -count=1 -v ./tests/lab/

# Recordings of corpus jobs through the real lab Service (make lab-up first), replayed by the
# unit tests with the fake Service.
lab-record:
	LAB_PORT=$${LAB_PORT:-18000} $(GO) test -tags lab -count=1 -v -run TestRecordCorpusScenarios ./tests/lab/ -record
	$(MAKE) scenarios

goldens-setup:
	lab/goldens/setup.sh

# lab-fetch first: it re-extracts and re-hashes the whole pinned tree that gen.py imports
# (gen.py's own lock check covers only the files the goldens depend on), and -B keeps Python
# from writing bytecode into it.
goldens: lab-fetch
	@test -x $(PYTHON) || { echo "run make goldens-setup first" >&2; exit 2; }
	nice -n 10 $(PYTHON) -I -B lab/goldens/gen.py
	@if find lab/service/.work/src -name __pycache__ -o -name '*.pyc' | grep -q .; then \
		echo "goldens: bytecode was written into the verified tree" >&2; exit 1; fi

lab-fetch:
	lab/service/fetch.sh

lab-build:
	lab/service/build.sh

lab-up:
	lab/service/up.sh

lab-down:
	lab/service/down.sh

lab-smoke:
	lab/service/smoke.sh

lab-corpus:
	lab/corpus/stage.sh

lab-corpus-verify:
	lab/corpus/verify.sh

# The e2e suite and the evals: the built binary over stdio against the running lab Service
# (make lab-up), one test at a time. LAB_CONTAINER lets the suite read the Service's log and
# share its network namespace; RESULTS_LABEL names the results directory and the machine
# label in every result file.
RESULTS_LABEL ?= build-machine-$(shell $(GO) env GOARCH)
E2E_ENV = E2E_BINARY=$(CURDIR)/$(BINARY) LAB_PORT=$${LAB_PORT:-18000} RESULTS_LABEL=$(RESULTS_LABEL) \
	LAB_CONTAINER=$$(. lab/service/pin.env && echo $$LAB_CONTAINER) LAB_IMAGE=$$(. lab/service/pin.env && echo $$LAB_IMAGE)

e2e: build
	$(GO) vet -tags e2e ./tests/e2e/
	mkdir -p docs/test-results/$(RESULTS_LABEL)
	$(E2E_ENV) E2E_RESULTS=$(CURDIR)/docs/test-results/$(RESULTS_LABEL) \
		$(GO) test -tags e2e -p 1 -count=1 -v -timeout 30m ./tests/e2e/

evals: build
	$(GO) vet -tags evals ./tests/evals/
	mkdir -p docs/test-results/$(RESULTS_LABEL)
	$(E2E_ENV) E2E_RESULTS=$(CURDIR)/docs/test-results/$(RESULTS_LABEL) \
		$(GO) test -tags evals -p 1 -count=1 -v -timeout 20m ./tests/evals/
