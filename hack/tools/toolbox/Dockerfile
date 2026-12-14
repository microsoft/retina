# skopeo inspect docker://mcr.microsoft.com/oss/go/microsoft/golang:1.26 --format "{{.Name}}@{{.Digest}}"
FROM mcr.microsoft.com/oss/go/microsoft/golang:1.26@sha256:e54d93f16133d1d4faafd0ab86d077de8b0493d90e3bf0162ae082e6fc688128 AS build
ADD . .
WORKDIR /go/toolbox/
RUN GOOS=linux go build -o server .

# skopeo inspect docker://mcr.microsoft.com/mirror/docker/library/ubuntu:24.04 --format "{{.Name}}@{{.Digest}}"
FROM mcr.microsoft.com/mirror/docker/library/ubuntu:24.04@sha256:c35e29c9450151419d9448b0fd75374fec4fff364a27f176fb458d472dfc9e54
RUN apt-get update
RUN apt-get install -y \
    axel \
    bridge-utils \
    bpftrace \
    curl \
    dnsutils \
    ebtables \
    git \
    iproute2 \
    iptables \
    iputils-ping \
    iperf3 \
    jq \
    linux-tools-common \
    linux-tools-generic \
    nano \
    ncat \
    net-tools \
    netperf \
    nmap \
    python3 \
    ssh \
    sudo \
    tcpdump \
    traceroute \
    unzip \
    vim \
    wget

RUN curl -LO "https://dl.k8s.io/release/$(curl -L -s https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl"
RUN curl -LO "https://dl.k8s.io/$(curl -L -s https://dl.k8s.io/release/stable.txt)/bin/linux/amd64/kubectl.sha256"
RUN install -o root -g root -m 0755 kubectl /usr/local/bin/kubectl
RUN ln -s /usr/local/bin/kubectl /usr/local/bin/k && rm ./kube*

RUN wget https://github.com/microsoft/ethr/releases/latest/download/ethr_linux.zip
RUN unzip ethr_linux.zip

COPY --from=build /go/toolbox/server .
CMD ["./server"]
