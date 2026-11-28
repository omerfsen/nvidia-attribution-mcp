# nvidia-attribution-mcp. Run `make help` for targets.
SHELL := /bin/bash
export GOTOOLCHAIN := local
# Read the upstream commit from an existing clone with git archive (offline) instead of fetching it by SHA.
# The clone is only read. Leave unset to fetch from GitHub.
export ATTRIBUTION_CLONE

.PHONY: help lab-fetch lab-build lab-up lab-down lab-smoke lab-corpus lab-corpus-verify

help:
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
