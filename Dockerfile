# syntax=docker/dockerfile:1
ARG BASE_IMAGE=docker.io/library/ubuntu:26.04@sha256:f3d28607ddd78734bb7f71f117f3c6706c666b8b76cbff7c9ff6e5718d46ff64
####################################################################################################
# Builder image
# Initial stage which pulls prepares build dependencies and CLI tooling we need for our final image
# Also used as the image in CI jobs so needs all dependencies
####################################################################################################
FROM docker.io/library/golang:1.27.1@sha256:3680233e3204827fbdc66088528ae6d4b3d034f51d03a99d454f6de034888244 AS builder

WORKDIR /tmp

# renovate: datasource=deb depName=git registryUrl=https://deb.debian.org/debian?suite=trixie&components=main,security&binaryArch=amd64
ARG GIT_APT_VERSION=1:2.47.3-0+deb13u1

RUN apt-get update && apt-get install --no-install-recommends -y \
    openssh-server \
    nginx \
    unzip \
    fcgiwrap \
    git=${GIT_APT_VERSION} \
    make \
    wget \
    gcc \
    sudo \
    zip && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/*

COPY hack/install.sh hack/tool-versions.sh ./
COPY hack/installers installers

RUN ./install.sh helm && \
    INSTALL_PATH=/usr/local/bin ./install.sh kustomize && \
    ./install.sh git-lfs

####################################################################################################
# Hanzo CD Base - used as the base for both the release and dev hanzocd images
####################################################################################################
FROM $BASE_IMAGE AS hanzocd-base

LABEL org.opencontainers.image.source="https://github.com/hanzoai/cd"

USER root

ENV CD_USER_ID=999 \
    DEBIAN_FRONTEND=noninteractive

# renovate: datasource=deb depName=git registryUrl=https://archive.ubuntu.com/ubuntu?suite=resolute&components=main,security&binaryArch=amd64
ARG GIT_APT_VERSION=1:2.53.0-1ubuntu1

RUN groupadd -g $CD_USER_ID hanzocd && \
    useradd -r -u $CD_USER_ID -g hanzocd hanzocd && \
    mkdir -p /home/hanzocd && \
    chown hanzocd:0 /home/hanzocd && \
    chmod g=u /home/hanzocd && \
    apt-get update && \
    apt-get dist-upgrade -y && \
    apt-get install --no-install-recommends -y \
    git=${GIT_APT_VERSION} tini ca-certificates gpg gpg-agent tzdata connect-proxy openssh-client && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/* /tmp/* /var/tmp/* /usr/share/doc/*

COPY hack/gpg-wrapper.sh \
    hack/git-verify-wrapper.sh \
    entrypoint.sh \
    /usr/local/bin/
COPY --from=builder /usr/local/bin/helm /usr/local/bin/helm
COPY --from=builder /usr/local/bin/kustomize /usr/local/bin/kustomize
COPY --from=builder /usr/local/bin/git-lfs /usr/local/bin/git-lfs

# Initialize git-lfs system configuration (/etc/gitconfig) so LFS filters are active
RUN git lfs install --system

# keep uid_entrypoint.sh for backward compatibility
RUN ln -s /usr/local/bin/entrypoint.sh /usr/local/bin/uid_entrypoint.sh

# support for mounting configuration from a configmap
WORKDIR /app/config/ssh
RUN touch ssh_known_hosts && \
    ln -s /app/config/ssh/ssh_known_hosts /etc/ssh/ssh_known_hosts

WORKDIR /app/config
RUN mkdir -p tls && \
    mkdir -p gpg/source && \
    mkdir -p gpg/keys && \
    chown hanzocd gpg/keys && \
    chmod 0700 gpg/keys

ENV USER=hanzocd

# Disable gRPC service config lookups via DNS TXT records to prevent excessive
# DNS queries for _grpc_config.<hostname> which can cause timeouts in dual-stack
# environments. This can be overridden via hanzocd-cmd-params-cm ConfigMap.
# See https://github.com/argoproj/argo-cd/issues/24991
ENV GRPC_ENABLE_TXT_SERVICE_CONFIG=false

USER $CD_USER_ID
WORKDIR /home/hanzocd

####################################################################################################
# Hanzo CD UI stage
####################################################################################################
FROM --platform=$BUILDPLATFORM docker.io/library/node:24.17.0@sha256:032e78d7e54e352129831743737e3a83171d9cc5b5896f411649c597ce0b11ea AS hanzocd-ui

WORKDIR /src
COPY ["ui/package.json", "ui/pnpm-lock.yaml", "./"]

RUN npm install -g corepack@0.34.6 && corepack enable && pnpm install --frozen-lockfile

COPY ["ui/", "."]

ARG CD_VERSION=latest
ENV CD_VERSION=$CD_VERSION
# Note: the UI bundle is architecture-independent. Keep this stage free of any
# per-target-arch inputs (e.g. TARGETARCH) so buildx builds it once and copies an
# identical dist into every per-arch image. Otherwise the bundle's contenthash
# diverges across archs and mixed-arch clusters serve mismatched asset filenames.
RUN NODE_ENV='production' NODE_ONLINE_ENV='online' NODE_OPTIONS=--max_old_space_size=8192 pnpm build

####################################################################################################
# Hanzo CD Build stage which performs the actual build of Hanzo CD binaries
####################################################################################################
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.1@sha256:3680233e3204827fbdc66088528ae6d4b3d034f51d03a99d454f6de034888244 AS hanzocd-build

ENV GOTOOLCHAIN=auto \
    GOPRIVATE=github.com/hanzokv/*,hanzo.ai/kv,hanzo.ai/kv/* \
    GONOSUMDB=github.com/hanzokv/*,hanzo.ai/kv,hanzo.ai/kv/*

WORKDIR /go/src/github.com/hanzoai/cd

COPY go.* ./
RUN mkdir -p gitops-engine
COPY gitops-engine/go.* ./gitops-engine
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=GIT_AUTH_TOKEN \
    --mount=type=secret,id=package_token \
    FORGE_TOK=""; \
    if [ -s /run/secrets/GIT_AUTH_TOKEN ]; then FORGE_TOK=$(cat /run/secrets/GIT_AUTH_TOKEN); \
    elif [ -s /run/secrets/package_token ]; then FORGE_TOK=$(cat /run/secrets/package_token); fi; \
    if [ -n "$FORGE_TOK" ]; then \
      export GIT_CONFIG_COUNT=4 \
             GIT_CONFIG_KEY_0="url.https://x:${FORGE_TOK}@git.hanzo.ai/hanzoai/kv-go.git.insteadOf" \
             GIT_CONFIG_VALUE_0="https://github.com/hanzokv/go.git" \
             GIT_CONFIG_KEY_1="url.https://x:${FORGE_TOK}@git.hanzo.ai/hanzoai/kv-go.insteadOf" \
             GIT_CONFIG_VALUE_1="https://github.com/hanzokv/go" \
             GIT_CONFIG_KEY_2="url.https://x:${FORGE_TOK}@git.hanzo.ai/hanzoai/kv.git.insteadOf" \
             GIT_CONFIG_VALUE_2="https://git.hanzo.ai/hanzoai/kv.git" \
             GIT_CONFIG_KEY_3="url.https://x:${FORGE_TOK}@git.hanzo.ai/hanzoai/kv.insteadOf" \
             GIT_CONFIG_VALUE_3="https://git.hanzo.ai/hanzoai/kv"; \
    fi; \
    go mod download

# Perform the build
COPY . .
COPY --from=hanzocd-ui /src/dist/app /go/src/github.com/hanzoai/cd/ui/dist/app
ARG TARGETOS \
    TARGETARCH
# These build args are optional; if not specified the defaults will be taken from the Makefile
ARG GIT_TAG \
    BUILD_DATE \
    GIT_TREE_STATE \
    GIT_COMMIT
RUN GIT_COMMIT=$GIT_COMMIT \
    GIT_TREE_STATE=$GIT_TREE_STATE \
    GIT_TAG=$GIT_TAG \
    BUILD_DATE=$BUILD_DATE \
    GOOS=$TARGETOS \
    GOARCH=$TARGETARCH \
    make hanzocd-all

####################################################################################################
# Final image
####################################################################################################
FROM hanzocd-base
ENTRYPOINT ["/usr/bin/tini", "--"]
COPY --from=hanzocd-build /go/src/github.com/hanzoai/cd/dist/hanzocd* /usr/local/bin/

USER root
RUN ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-server && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-repo-server && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-cmp-server && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-application-controller && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-dex && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-applicationset-controller && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-k8s-auth && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-commit-server && \
    ln -s /usr/local/bin/hanzocd /usr/local/bin/hanzocd-mirror

# The repository table travels with the binary that reads it. One home for "which
# repos sync which way", validated by the same code in CI that consumes it at run
# time — as opposed to a ConfigMap, which is a second copy that can disagree with
# the checks. common.DefaultMirrorTable names this path.
COPY --from=hanzocd-build /go/src/github.com/hanzoai/cd/mirror/repos.json /usr/local/share/cd/repos.json

USER $CD_USER_ID
