FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /coordinator ./cmd/coordinator

FROM ubuntu:26.04 AS worker
ARG OPENCODE_VERSION=2.4.5
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends bash ca-certificates curl git openssh-client ripgrep tini \
    && rm -rf /var/lib/apt/lists/* \
    && case "$TARGETARCH" in amd64) arch=x64;; arm64) arch=arm64;; *) exit 1;; esac \
    && curl -fsSL "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE_VERSION}/opencode-linux-${arch}.tar.gz" -o /tmp/opencode.tar.gz \
    && tar -xzf /tmp/opencode.tar.gz -C /usr/local/bin opencode && rm /tmp/opencode.tar.gz \
    && useradd -m -u 1001 opencode && install -d -o 1001 -g 1001 /data
COPY --from=build /coordinator /usr/local/bin/opencode-coordinator
COPY --chmod=755 worker-entrypoint.sh /worker-entrypoint.sh
ENV HOME=/data XDG_CONFIG_HOME=/data/.config XDG_DATA_HOME=/data/.local/share XDG_STATE_HOME=/data/.local/state XDG_CACHE_HOME=/data/.cache OPENCODE_DISABLE_AUTOUPDATE=1 OPENCODE_CONFIG_PROJECT_DISABLE=1
USER 1001:1001
WORKDIR /data
EXPOSE 4096 4097
ENTRYPOINT ["/worker-entrypoint.sh"]

FROM gcr.io/distroless/static-debian13:nonroot AS coordinator
COPY --from=build /coordinator /coordinator
EXPOSE 8080 9090
ENTRYPOINT ["/coordinator"]
