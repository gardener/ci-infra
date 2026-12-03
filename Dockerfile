# ----------------
# Build container
# ----------------
FROM golang:1.27.4 AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=$GOPROXY
LABEL stage=intermediate
# Copy entire repository to image
COPY . /code
WORKDIR /code
# Build go executables into binaries
RUN mkdir /build && GOBIN=/build \
    GO111MODULE=on CGO_ENABLED=0 GOOS=$(go env GOOS) GOARCH=$(go env GOARCH) go install ./...

# --------------------------
# Executable container base
# --------------------------

FROM gcr.io/distroless/static-debian12:nonroot AS base_nonroot

FROM alpine:3.24.4 AS ssl_git_runner
# Install SSL ca certificates
RUN apk add --no-cache ca-certificates git
# Create nonroot user and group to be used in executable containers
RUN addgroup -g 65532 -S nonroot && adduser -u 65532 -S nonroot -G nonroot
USER 65532

# ----------------------
# Executable containers
# ----------------------

FROM ssl_git_runner AS cherrypicker
LABEL app=cherrypicker
WORKDIR /
COPY --from=builder /build/cherrypicker /cherrypicker
ENTRYPOINT [ "/cherrypicker" ]

FROM ssl_git_runner AS job-forker
LABEL app=job-forker
WORKDIR /
COPY --from=builder /build/job-forker /job-forker
ENTRYPOINT [ "/job-forker" ]

FROM ssl_git_runner AS release-handler
LABEL app=release-handler
WORKDIR /
COPY --from=builder /build/release-handler /release-handler
ENTRYPOINT [ "/release-handler" ]

FROM base_nonroot AS branch-cleaner
LABEL app=branch-cleaner
WORKDIR /
COPY --from=builder /build/branch-cleaner /branch-cleaner
ENTRYPOINT [ "/branch-cleaner" ]

FROM base_nonroot AS peribolos-checkconfig
LABEL app=peribolos-checkconfig
WORKDIR /
COPY --from=builder /build/peribolos-checkconfig /peribolos-checkconfig
ENTRYPOINT [ "/peribolos-checkconfig" ]

FROM base_nonroot AS commenter
LABEL app=commenter
WORKDIR /
COPY --from=builder /build/commenter /commenter
ENTRYPOINT [ "/commenter" ]

FROM base_nonroot AS protect-restricted-prow-labels
LABEL app=protect-restricted-prow-labels
WORKDIR /
COPY --from=builder /build/protect-restricted-prow-labels /protect-restricted-prow-labels
ENTRYPOINT [ "/protect-restricted-prow-labels" ]

FROM base_nonroot AS kubeconfig-ca-updater
LABEL app=kubeconfig-ca-updater
WORKDIR /
COPY --from=builder /build/kubeconfig-ca-updater /kubeconfig-ca-updater
ENTRYPOINT [ "/kubeconfig-ca-updater" ]

FROM ssl_git_runner AS owners-aliases-bumper
LABEL app=owners-aliases-bumper
WORKDIR /
COPY --from=builder /build/owners-aliases-bumper /owners-aliases-bumper
ENTRYPOINT [ "/owners-aliases-bumper" ]

FROM ssl_git_runner AS renovate-presubmit-generator
LABEL app=renovate-presubmit-generator
WORKDIR /
COPY --from=builder /build/renovate-presubmit-generator /renovate-presubmit-generator
ENTRYPOINT [ "/renovate-presubmit-generator" ]
