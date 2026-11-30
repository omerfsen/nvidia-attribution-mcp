# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Lab build of the upstream Attribution Service, for local tests only. It is never published.
#
# Derived from upstream's service/service-app/Dockerfile at the pin (Apache-2.0, NVIDIA). Differences:
# - both base images are pinned by index digest (build args from pin.env; upstream names them by tag);
# - no `# syntax=` line, so no frontend image is pulled by tag; BuildKit's built-in frontend is used;
# - git is not installed: the build context is a git archive with no .git, so _build_version.py
#   returns the bare literal (2.0.0);
# - the heavy steps run under `nice -n 19` inside the build container, with bounded concurrency,
#   because `nice docker build` lowers only the client, not BuildKit;
# - the runtime stage runs as uid 10001 and starts uvicorn with one worker.
#
# Build context: lab/service/.work/src (made and verified by fetch.sh).
ARG PYTHON_IMAGE
ARG UV_IMAGE

FROM ${UV_IMAGE} AS uv

FROM ${PYTHON_IMAGE} AS builder
COPY --from=uv /uv /uvx /bin/
ENV UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_PYTHON=/usr/local/bin/python3 \
    UV_PYTHON_DOWNLOADS=never \
    UV_CONCURRENT_BUILDS=1 \
    UV_CONCURRENT_INSTALLS=2 \
    MAKEFLAGS=-j2

# build-essential: pyahocorasick 2.3.0 has no cp314 aarch64 wheel, so it is compiled from its sdist.
RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY service/service-app/uv.lock service/service-app/pyproject.toml ./
COPY service/service-app/nvidia_attribution_client/ ./nvidia_attribution_client/
COPY service/attribution-lib/ /attribution-lib/

RUN --mount=type=cache,target=/root/.cache/uv \
    nice -n 19 uv sync --frozen --no-install-project --no-editable --no-dev

COPY service/service-app/ /app/

RUN --mount=type=cache,target=/root/.cache/uv \
    nice -n 19 uv sync --frozen --no-editable --no-dev

FROM ${PYTHON_IMAGE}
ARG UPSTREAM_COMMIT
LABEL com.nvidia.attribution.project.license="Apache-2.0" \
      org.opencontainers.image.title="attribution-service (lab build)" \
      org.opencontainers.image.description="Local test build of the upstream Attribution Service. Not published." \
      org.opencontainers.image.revision="${UPSTREAM_COMMIT}"

ENV PATH="/app/.venv/bin:$PATH" \
    HOME=/tmp \
    PYTHONDONTWRITEBYTECODE=1

COPY --from=builder /app/.venv /app/.venv
COPY LICENSE /licenses/LICENSE

USER 10001:10001
EXPOSE 8000

CMD ["/app/.venv/bin/uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000", "--workers", "1"]
