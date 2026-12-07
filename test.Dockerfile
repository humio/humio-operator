# syntax=docker/dockerfile:1.7-labs
FROM golang:1.26.10-alpine

RUN apk add bash

WORKDIR /var/src

# Download modules in their own layer, keyed only on go.mod/go.sum, so source changes reuse it.
COPY go.mod go.sum ./
RUN go mod download

# Create and populate /var/src with the source code for the humio-operator repository
COPY --exclude=tmp --exclude=bin ./ /var/src

RUN bash -c "rm -rf /var/src/tmp/*"
RUN bash -c "source /var/src/hack/functions.sh && install_ginkgo"

# Compile the e2e suites at image build time so `ginkgo run` in the test pod starts from a warm
# build cache instead of compiling client-go and controller-runtime for every suite at test time.
# `go test -c` only compiles (no BeforeSuite runs); ginkgo builds suites through `go test -c` too,
# so it hits this cache. Binaries go to a throwaway dir: only the build cache matters.
RUN for pkg in $(go list ./internal/controller/suite/...); do go test -c -o /tmp/suite-bins/ "$pkg" || exit 1; done && rm -rf /tmp/suite-bins
