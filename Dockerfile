# syntax=docker/dockerfile:1
# CastTrace API image: a static Go binary on a distroless base (no shell, runs as non-root).
#
#   docker buildx build --platform linux/arm64 -t casttrace-api .
#
# The build stage runs on the build machine's own architecture and cross-compiles, so building an
# ARM64 image on an Apple-silicon Mac (or an x86 one on an Intel Mac) needs no emulation.

FROM --platform=$BUILDPLATFORM golang:1-alpine AS build
WORKDIR /src
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=arm64
ARG VERSION=dev
# go.sum pins the PostgreSQL driver; if it is missing (go mod tidy not run yet) it is resolved here.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    if [ ! -f go.sum ]; then go mod tidy; fi && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/casttrace ./cmd/casttrace

FROM gcr.io/distroless/static-debian12:nonroot
# Amazon RDS certificate authorities, so DATABASE_URL can use sslmode=verify-full.
ADD --chmod=644 https://truststore.pki.rds.amazonaws.com/global/global-bundle.pem /etc/ssl/rds/global-bundle.pem
COPY --from=build /out/casttrace /casttrace
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/casttrace"]
CMD ["serve"]
