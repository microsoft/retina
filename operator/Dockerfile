# skopeo inspect docker://mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0 --format "{{.Name}}@{{.Digest}}"
FROM --platform=$BUILDPLATFORM mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0@sha256:c21e507dbb276741c05adfa6cf216b73fbd9a54641b6cfe83e2a072a77b5bc0c AS builder

# systemcrypto without cgo — required for arm64 cross-compile from amd64 host.
# Becomes redundant with Go 1.27+ (auto-selected when CGO_ENABLED=0).
ENV GOEXPERIMENT=ms_nocgo_opensslcrypto

ARG VERSION
ARG APP_INSIGHTS_ID

WORKDIR /workspace
COPY . .

# retry absorbs transient package repo and Go module proxy failures seen in CI.
RUN retry() { for n in 1 2 3 4 5; do "$@" && return 0; echo "retry: attempt $n failed: $*" >&2; [ "$n" -lt 5 ] && sleep $((n * 10)); done; return 1; }; \
    retry tdnf install -y jq libgcc-13.2.0-8.azl3

# Default linux/architecture.
ARG GOOS=linux
ENV GOOS=${GOOS}

ARG GOARCH=amd64
ENV GOARCH=${GOARCH}

# make manifests and go build fetch modules implicitly, with no retry. Download
# them first so a transient proxy failure is retried here.
RUN retry() { for n in 1 2 3 4 5; do "$@" && return 0; echo "retry: attempt $n failed: $*" >&2; [ "$n" -lt 5 ] && sleep $((n * 10)); done; return 1; }; \
    retry go mod download

# make manifests runs controller-gen, a build-time host tool that must be
# compiled for and executed on the build host, not the target arch. Unset the
# cross-compile env for this step so `go tool` doesn't produce an arm64 binary
# and then fail to exec it on the amd64 builder.
RUN env -u GOOS -u GOARCH make manifests
RUN --mount=type=cache,target="/root/.cache/go-build" \
	GOOS=$GOOS GOARCH=$GOARCH go build \
	-ldflags "-X github.com/microsoft/retina/internal/buildinfo.Version="$VERSION" \
	-X "github.com/microsoft/retina/internal/buildinfo.ApplicationInsightsID"="$APP_INSIGHTS_ID"" \
	-a -o retina-operator operator/main.go

##################### controller #######################
# skopeo inspect docker://mcr.microsoft.com/azurelinux/distroless/minimal:3.0 --format "{{.Name}}@{{.Digest}}"
# Final image must be $TARGETPLATFORM (default), not $BUILDPLATFORM — the
# retina-operator binary is cross-compiled for the target arch and would fail
# to run inside a wrong-arch base image.
FROM mcr.microsoft.com/azurelinux/distroless/minimal:3.0.20261207@sha256:05942a71b5c9164d6ef7d055e739732c0abec5009f2a022553eef87c90ed8363
WORKDIR /
COPY --from=builder /lib /lib
COPY --from=builder /usr/lib/ /usr/lib
COPY --from=builder /etc/pki/tls/ /etc/pki/tls/
COPY --from=builder /workspace/retina-operator .
USER 65532:65532

ENTRYPOINT ["/retina-operator"]
