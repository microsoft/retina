# pwru is built from a pinned source commit with this repo's Go builder, so
# its standard library tracks the golang base image instead of the upstream
# release cadence. Upstream publishes binaries only on tags.
# skopeo inspect docker://mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0 --format "{{.Name}}@{{.Digest}}"
FROM mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0@sha256:7dce499e7fb95ce573568ebeb4a09386c72c017f9fb8cf218438499cc57d81e9 AS pwru-build
RUN tdnf install -y make git clang llvm gcc glibc-static gawk file flex bison tar diffutils
# https://github.com/cilium/pwru/releases/tag/v1.0.12
ARG PWRU_COMMIT=f1d6cf8898953ac1560401e181f3ac5f0e33b486
RUN git clone https://github.com/cilium/pwru /pwru && git -C /pwru checkout "$PWRU_COMMIT"
WORKDIR /pwru
# pwru's pinned commit still resolves golang.org/x/net v0.57.0, which is
# affected by CVE-2026-78669 and CVE-2026-78661. Bump it in pwru's own module before building;
# the retina modules are already on a fixed version via the root go.mod.
# pwru vendors its dependencies, so the vendor tree must be regenerated to
# stay consistent with the updated go.mod.
RUN GOFLAGS=-mod=mod go get golang.org/x/net@v0.62.0 \
    && GOFLAGS=-mod=mod go mod vendor
ARG GOARCH=amd64
RUN set -eux; \
    case "$GOARCH" in \
        amd64) LIBPCAP_ARCH="x86_64-unknown-linux-gnu" ;; \
        arm64) LIBPCAP_ARCH="aarch64-unknown-linux-gnu" ;; \
        *) echo "Unsupported arch: $GOARCH" && exit 1 ;; \
    esac; \
    # GOEXPERIMENT=none disables the Microsoft Go OpenSSL crypto backend,
    # which dlopens libcrypto at startup and crashes inside a statically
    # linked binary. pwru does not need FIPS crypto.
    # CC=clang: the ADO pipeline builds arm64 under QEMU, and gcc cc1
    # crashes there with an internal compiler error. clang does not.
    GOEXPERIMENT=none CC=clang make TARGET_GOARCH="$GOARCH" LIBPCAP_ARCH="$LIBPCAP_ARCH"; \
    file pwru | grep -q 'ELF'; \
    # the binary must start; a broken crypto backend or link crashes here
    ./pwru --version

# skopeo inspect docker://mcr.microsoft.com/azurelinux/base/core:3.0 --format "{{.Name}}@{{.Digest}}"
FROM mcr.microsoft.com/azurelinux/base/core:3.0.20261128@sha256:d0364d7a968b9f88631fd0c84b007339d9598b5fcdb2e9bfda0a8c898f7ba742

# Keep fixed RPM pins until the base image includes them; verify both architectures before removing.
RUN tdnf install -y \
	bind-utils \
	conntrack \
	cri-tools \
	curl \
	ebtables-legacy \
	ethtool \
	expat-2.10.0-1.azl3 \
	gpgme-1.23.2-3.azl3 \
	iperf3 \
	iproute \
	ipset \
	iptables \
	iputils \
	jq \
	krb5-1.21.3-8.azl3 \
	ldns-utils \
	less \
	nano \
	net-tools \
	nftables \
	nmap \
	nmap-ncat \
	openssh \
	openssl-3.3.7-9.azl3 \
	openssl-libs-3.3.7-9.azl3 \
	pcre2-10.48-1.azl3 \
	popt-1.19-2.azl3 \
	procps-ng \
	sysstat \
	socat \
	sqlite-libs-3.44.0-5.azl3 \
	tcpdump \
	wget \
	zlib-1.3.2-2.azl3 \
	tar \
	file \
	bpftool \
	bpftrace \
	ig \
	&& tdnf clean all \
	# cri-tools also installs critest, a CRI conformance suite binary as large
	# as crictl itself and with no use in a debug shell. Remove it in the same
	# layer so the image does not store it.
	&& rm /usr/bin/critest

# Create the entrypoint script to mount debugfs and tracefs
SHELL ["/bin/bash", "-c"]

RUN echo $'#!/bin/bash\n\
if ! mountpoint -q /sys/kernel/debug; then\n\
mount -t debugfs none /sys/kernel/debug\n\
fi\n\
if ! mountpoint -q /sys/kernel/tracing; then\n\
mount -t tracefs tracefs /sys/kernel/tracing\n\
fi\n\
exec "$@"' > /usr/local/bin/entrypoint.sh;

# Set the host root directory for IG
ENV HOST_ROOT=/host

RUN chmod +x /usr/local/bin/entrypoint.sh

# Point crictl at the containerd socket, which is exposed under /run when the
# shell is started with --mount-host-filesystem. Override with
# `crictl --runtime-endpoint` on clusters running a different CRI implementation.
RUN echo $'runtime-endpoint: unix:///run/containerd/containerd.sock\n\
image-endpoint: unix:///run/containerd/containerd.sock\n\
timeout: 10' > /etc/crictl.yaml

# crictl logs opens the kubelet's log files at /var/log/pods itself; the CRI
# API does not stream log content. The files exist only on the host, so
# resolve the path through the read-only /host mount. The link dangles
# harmlessly when --mount-host-filesystem is not set.
RUN ln -s /host/var/log/pods /var/log/pods

# Set the entrypoint
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]

COPY --from=pwru-build /pwru/pwru /usr/local/bin/pwru
RUN file /usr/local/bin/pwru | grep -q 'ELF' && /usr/local/bin/pwru --version

CMD ["/bin/bash", "-l"]
