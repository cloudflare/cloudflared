# use a builder image for building cloudflare
ARG TARGET_GOOS
ARG TARGET_GOARCH
FROM golang:1.27.5 AS builder
ARG TARGET_GOOS
ARG TARGET_GOARCH
ARG GOPROXY=https://athens.cfdata.org|https://proxy.golang.org|direct
ENV GO111MODULE=on \
  CGO_ENABLED=0 \
  GOPROXY=${GOPROXY} \
  TARGET_GOOS=${TARGET_GOOS} \
  TARGET_GOARCH=${TARGET_GOARCH} \
  # the CONTAINER_BUILD envvar is used set github.com/cloudflare/cloudflared/metrics.Runtime=virtual
  # which changes how cloudflared binds the metrics server
  CONTAINER_BUILD=1

# Patch Go 1.27.5 crypto/tls to stop sending signature_algorithms_cert, fixing
# TLS 1.3 handshakes with ML-DSA-only origins. Pin GOTOOLCHAIN=local so Makefile
# uses this Go. Remove once Go includes the fix.
# Refs: https://github.com/cloudflare/cloudflared/issues/1827
#       https://github.com/golang/go/issues/81199
ENV GOTOOLCHAIN=local
COPY .ci/patches/go-1.27.5-tls-no-sig-algs-cert.patch /tmp/
RUN cd "$(go env GOROOT)" \
  && git apply /tmp/go-1.27.5-tls-no-sig-algs-cert.patch \
  && rm /tmp/go-1.27.5-tls-no-sig-algs-cert.patch


WORKDIR /go/src/github.com/cloudflare/cloudflared/

# Download dependencies in their own layer so source-only changes reuse it.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# compile cloudflared
RUN make cloudflared

# use a distroless base image with glibc
FROM gcr.io/distroless/base-debian13:nonroot@sha256:90ec1ffea069bc956aefca8e868eaf22db7126950e25fc63913c07a5c518ec75

ARG VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/cloudflare/cloudflared"
LABEL org.opencontainers.image.version="${VERSION}"

# copy our compiled binary
COPY --from=builder --chown=nonroot /go/src/github.com/cloudflare/cloudflared/cloudflared /usr/local/bin/

# run as nonroot user
# We need to use numeric user id's because Kubernetes doesn't support strings:
# https://github.com/kubernetes/kubernetes/blob/v1.33.2/pkg/kubelet/kuberuntime/security_context_others.go#L49
# The `nonroot` user maps to `65532`, from: https://github.com/GoogleContainerTools/distroless/blob/main/common/variables.bzl#L18
USER 65532:65532

# disable autoupdate: images are updated by pulling a new tag, not by replacing the binary in place.
# set as an env var rather than an entrypoint flag, so it still applies when the entrypoint is overridden.
ENV NO_AUTOUPDATE=true

# command / entrypoint of container
ENTRYPOINT ["cloudflared"]
CMD ["version"]
