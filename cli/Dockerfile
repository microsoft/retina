# skopeo inspect docker://mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0 --format "{{.Name}}@{{.Digest}}"
FROM --platform=$BUILDPLATFORM mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0@sha256:c21e507dbb276741c05adfa6cf216b73fbd9a54641b6cfe83e2a072a77b5bc0c AS builder

# systemcrypto without cgo — required for arm64 cross-compile from amd64 host.
# Becomes redundant with Go 1.27+ (auto-selected when CGO_ENABLED=0).
ENV GOEXPERIMENT=ms_nocgo_opensslcrypto

ARG VERSION
ARG APP_INSIGHTS_ID
ARG AGENT_IMAGE_NAME="ghcr.io/microsoft/retina/retina-agent"

WORKDIR /workspace
COPY . .

# Default linux/architecture.
ARG GOOS=linux
ENV GOOS=${GOOS}

ARG GOARCH=amd64
ENV GOARCH=${GOARCH}

# go build fetches modules implicitly, with no retry. Download them first so a
# transient proxy failure is retried here.
RUN retry() { for n in 1 2 3 4 5; do "$@" && return 0; echo "retry: attempt $n failed: $*" >&2; [ "$n" -lt 5 ] && sleep $((n * 10)); done; return 1; }; \
    retry go mod download

RUN --mount=type=cache,target="/root/.cache/go-build" \
    go build \
    -ldflags "-X github.com/microsoft/retina/internal/buildinfo.Version="$VERSION" \
    -X "github.com/microsoft/retina/internal/buildinfo.ApplicationInsightsID"="$APP_INSIGHTS_ID" \
    -X "github.com/microsoft/retina/internal/buildinfo.RetinaAgentImageName"="$AGENT_IMAGE_NAME"" \
    -a -o kubectl-retina cli/main.go

# minimal libs stage — provides only the system libraries needed by the CGO-enabled binary,
# without the bloat of the full Go SDK image (python, gcc, systemd, etc.)
# skopeo inspect docker://mcr.microsoft.com/azurelinux/base/core:3.0 --format "{{.Name}}@{{.Digest}}"
FROM mcr.microsoft.com/azurelinux/base/core:3.0.20261207@sha256:3d80808f5246bec33b0ba1c13c11ae5639fb322520b4781a8ca8e061e3817cf9 AS libs
# Keep the fixed RPM pin until the base image includes it; verify both architectures before removing.
# retry absorbs transient package repo failures (HTTP 429/503) seen in CI.
RUN retry() { for n in 1 2 3 4 5; do "$@" && return 0; echo "retry: attempt $n failed: $*" >&2; [ "$n" -lt 5 ] && sleep $((n * 10)); done; return 1; }; \
    retry tdnf install -y \
    expat-2.10.0-2.azl3 \
    libgcc-13.2.0-8.azl3 \
    && tdnf clean all

# Target 1: Distroless (secure, minimal)
# skopeo inspect docker://mcr.microsoft.com/azurelinux/distroless/minimal:3.0 --format "{{.Name}}@{{.Digest}}"
# Final image must be $TARGETPLATFORM (default), not $BUILDPLATFORM — the
# kubectl-retina binary is cross-compiled for the target arch and would fail
# to run inside a wrong-arch base image.
FROM mcr.microsoft.com/azurelinux/distroless/minimal:3.0.20261207@sha256:05942a71b5c9164d6ef7d055e739732c0abec5009f2a022553eef87c90ed8363 AS distroless-target
COPY --from=libs /lib/ /lib
COPY --from=libs /usr/lib/ /usr/lib
COPY --from=libs /etc/pki/tls/ /etc/pki/tls/
WORKDIR /
COPY --from=builder /workspace/kubectl-retina .

# Target 2: Shell-enabled (operational, init container support)
# skopeo inspect docker://mcr.microsoft.com/azurelinux/base/core:3.0 --format "{{.Name}}@{{.Digest}}"
# Final image must be $TARGETPLATFORM (default), not $BUILDPLATFORM — the
# kubectl-retina binary is cross-compiled for the target arch and would fail
# to run inside a wrong-arch base image.
FROM mcr.microsoft.com/azurelinux/base/core:3.0.20261207@sha256:3d80808f5246bec33b0ba1c13c11ae5639fb322520b4781a8ca8e061e3817cf9 AS shell-target
# Keep the fixed RPM pin until the base image includes it; verify both architectures before removing.
RUN retry() { for n in 1 2 3 4 5; do "$@" && return 0; echo "retry: attempt $n failed: $*" >&2; [ "$n" -lt 5 ] && sleep $((n * 10)); done; return 1; }; \
    retry tdnf install -y \
    expat-2.10.0-2.azl3 \
    libgcc-13.2.0-8.azl3 \
    && tdnf clean all
WORKDIR /
COPY --from=builder /workspace/kubectl-retina /bin/kubectl-retina
RUN chmod +x /bin/kubectl-retina

# Default target (distroless for backward compatibility)
FROM distroless-target
