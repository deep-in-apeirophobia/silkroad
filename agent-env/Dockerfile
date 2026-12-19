# agent-env: T3 Code running headless (`t3 serve`), with Claude Code, git, gh,
# the `ap` CLI and its skill. See agent-env/README.md and docs/agent-env.md.
#
# Build context: the repository root (the image needs cli/ and skill/):
#   docker build -f agent-env/Dockerfile -t agent-env .
#
# Base images are build args so a local build can use a registry mirror
# (for example public.ecr.aws/docker/library/debian:trixie-slim).
ARG GO_IMAGE=golang:1.27-alpine
ARG BASE_IMAGE=debian:trixie-slim

# --- ap: static Go binary from cli/ -----------------------------------------
FROM ${GO_IMAGE} AS ap
WORKDIR /src
COPY cli/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ap ./cmd/ap

# --- downloads: pinned and checksummed release artifacts --------------------
FROM ${BASE_IMAGE} AS downloads
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && rm -rf /var/lib/apt/lists/*
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
ENV CURL="curl -fsSL --retry 8 --retry-all-errors --connect-timeout 20"

# T3 Code standalone server for Linux x64: a Node single-executable `t3`
# plus its web client and native modules. Checksum from the release's
# SHA256SUMS. https://github.com/pingdotgg/t3code/releases
ARG T3_VERSION=0.1.15
ARG T3_SHA256=ea80913cdfb6c823614cac110dc86b32dc7a9fb3369cedacea029ef08414e7a4
RUN $CURL -o /tmp/t3.tgz \
      "https://github.com/pingdotgg/t3code/releases/download/v${T3_VERSION}/t3-${T3_VERSION}-linux-x64.tar.gz" \
 && echo "${T3_SHA256}  /tmp/t3.tgz" | sha256sum -c - \
 && mkdir -p /opt/t3 \
 && tar -xzf /tmp/t3.tgz -C /opt/t3 --strip-components=1 \
 && rm /tmp/t3.tgz \
 && /opt/t3/t3 --version

# Claude Code native binary, from the platform package npm installs for
# @anthropic-ai/claude-code. Checksum is the registry's dist.integrity (sha512).
ARG CLAUDE_CODE_VERSION=2.1.337
ARG CLAUDE_CODE_INTEGRITY=sha512-Wce/AADPVSsX4txVsbtajQ8dHgqUZo5JP6DskT91BUHEMsnzlO4oodZMXpc8skllMfIdj6s3sd6ClGQ6ebnOAg==
RUN $CURL -o /tmp/claude.tgz \
      "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-x64/-/claude-code-linux-x64-${CLAUDE_CODE_VERSION}.tgz" \
 && expected="$(echo "${CLAUDE_CODE_INTEGRITY#sha512-}" | base64 -d | od -An -tx1 -v | tr -d ' \n')" \
 && echo "${expected}  /tmp/claude.tgz" | sha512sum -c - \
 && mkdir -p /tmp/claude && tar -xzf /tmp/claude.tgz -C /tmp/claude \
 && install -m 0755 /tmp/claude/package/claude /opt/claude \
 && rm -rf /tmp/claude /tmp/claude.tgz \
 && /opt/claude --version

# GitHub CLI. Checksum from the release's gh_<v>_checksums.txt.
ARG GH_VERSION=2.106.0
ARG GH_SHA256=a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033
RUN $CURL -o /tmp/gh.tgz \
      "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz" \
 && echo "${GH_SHA256}  /tmp/gh.tgz" | sha256sum -c - \
 && tar -xzf /tmp/gh.tgz -C /tmp \
 && install -m 0755 "/tmp/gh_${GH_VERSION}_linux_amd64/bin/gh" /opt/gh \
 && rm -rf /tmp/gh.tgz "/tmp/gh_${GH_VERSION}_linux_amd64"

# --- nix: its own stage, it needs xz ----------------------------------------
FROM downloads AS nix
RUN apt-get update \
 && apt-get install -y --no-install-recommends xz-utils \
 && rm -rf /var/lib/apt/lists/*
# The official release tarball: a closed set of /nix/store paths plus
# their database entries. The entrypoint copies it to the volume at /nix.
# Checksum from releases.nixos.org/nix/nix-<v>/nix-<v>-x86_64-linux.tar.xz.sha256.
ARG NIX_VERSION=2.36.1
ARG NIX_SHA256=f2e2db957cdd61d1553e1080e984044413cf46c714ce06ba2e2cc9b84297e678
RUN $CURL -o /tmp/nix.txz \
      "https://releases.nixos.org/nix/nix-${NIX_VERSION}/nix-${NIX_VERSION}-x86_64-linux.tar.xz" \
 && echo "${NIX_SHA256}  /tmp/nix.txz" | sha256sum -c - \
 && mkdir -p /opt/nix-seed \
 && tar -xJf /tmp/nix.txz -C /opt/nix-seed --strip-components=1 --no-same-owner \
 && rm /tmp/nix.txz \
 && basename "$(ls -d /opt/nix-seed/store/*-nix-${NIX_VERSION})" > /opt/nix-seed/nix-path

# --- runtime -----------------------------------------------------------------
FROM ${BASE_IMAGE}

# git and friends for agents; tini as PID 1 to forward signals and reap the
# processes agents leave behind. No compilers: add them per project if needed.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates git openssh-client tini \
      curl jq less procps make unzip xz-utils python3 \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 1000 agent \
 && useradd --uid 1000 --gid 1000 --home-dir /data/home --no-create-home \
      --shell /bin/bash agent

COPY --from=downloads /opt/t3 /opt/t3
COPY --from=downloads /opt/claude /usr/local/bin/claude
COPY --from=downloads /opt/gh /opt/gh/gh
COPY agent-env/gh.sh /usr/local/bin/gh
COPY --from=ap /out/ap /usr/local/bin/ap
COPY --from=nix /opt/nix-seed /opt/nix-seed
COPY agent-env/nix/nix.conf agent-env/nix/registry.json /etc/nix/
COPY skill/ap /opt/agent-env/skills/ap
COPY skill/nix /opt/agent-env/skills/nix
COPY skill/github /opt/agent-env/skills/github
COPY agent-env/entrypoint.sh agent-env/settings.json /opt/agent-env/
RUN ln -s /opt/t3/t3 /usr/local/bin/t3 \
 && chmod 0755 /opt/agent-env/entrypoint.sh /usr/local/bin/gh \
 && mkdir -p /data /tmp /nix && chown 1000:1000 /data /nix && chmod 1777 /tmp \
 && for b in /opt/nix-seed/store/"$(cat /opt/nix-seed/nix-path)"/bin/*; do \
      ln -s "/nix/store/$(cat /opt/nix-seed/nix-path)/bin/${b##*/}" /usr/local/bin/; done

# T3CODE_HOME also lets `kubectl exec ... t3 pair` find the running server.
# T3 otherwise guesses the machine kind from the node's DMI data.
ENV HOME=/data/home \
    T3CODE_HOME=/data/t3 \
    T3CODE_ENVIRONMENT_MACHINE_KIND=server \
    T3_PORT=3773 \
    TMPDIR=/tmp \
    LANG=C.UTF-8 \
    NIX_SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    DISABLE_AUTOUPDATER=1

USER 1000:1000
WORKDIR /data
EXPOSE 3773
VOLUME ["/data"]
ENTRYPOINT ["/usr/bin/tini", "--", "/opt/agent-env/entrypoint.sh"]
