FROM --platform=$BUILDPLATFORM golang:1.27.1-trixie AS build

WORKDIR /usr/src

# The build stage runs on the builder's own platform and cross-compiles for
# the target: the hunspell binding needs cgo, so that takes the target's
# libhunspell from Debian multiarch and a gcc that emits code for it.
# Compiling under emulation instead would work, but takes many times as long.
ARG TARGETOS TARGETARCH
RUN case "$TARGETARCH" in \
      amd64) echo x86_64-linux-gnu > /tmp/triplet ;; \
      arm64) echo aarch64-linux-gnu > /tmp/triplet ;; \
      *) echo "unsupported architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac && \
    triplet=$(cat /tmp/triplet) && \
    dpkg --add-architecture "$TARGETARCH" && \
    apt-get update && apt-get upgrade -y && \
    apt-get install -y \
      "gcc-$(echo "$triplet" | tr _ -)" \
      "libhunspell-dev:$TARGETARCH" && \
    rm -rf /var/lib/apt/lists/*

ADD go.mod go.sum ./
RUN go mod download && go mod verify

ADD . ./

RUN CGO_ENABLED=1 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    CC="$(cat /tmp/triplet)-gcc" \
    go build -o /build/spell ./cmd/spell

FROM debian:trixie-slim

RUN apt-get update && apt-get upgrade -y && \
    apt-get install -y libhunspell-1.7-0 ca-certificates && \
    rm -rf /var/lib/apt/lists/*

COPY --from=build /build/spell /usr/local/bin/spell

# API server
EXPOSE 1080

# Debug/profiling server
EXPOSE 1081

ENTRYPOINT ["spell", "run"]
