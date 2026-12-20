# syntax=docker/dockerfile:1
# The sandbox workspace for asre and ard agents. The agents' built-in tools and
# the Workspace setup need a shell, git, curl, Python, jq and the usual
# command-line utilities; the old workspace image happened to be the Docker
# Hardened Claude Code image carrying those. Build the same toolset on a
# neutral Docker Hardened Debian base instead.
#
# Build and publish with dhi.io credentials, then pin the resulting digest in
# the asre and ard workspace manifests in the GitOps repository:
#   docker build -f workspace/Dockerfile \
#     -t harbor.internal.dr00tb.com/library/kubernetes-agents-workspace:1.0.0 workspace
#   docker push harbor.internal.dr00tb.com/library/kubernetes-agents-workspace:1.0.0
FROM dhi.io/debian-base:trixie-dev

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      bash ca-certificates coreutils curl debianutils git gzip jq less make nano \
      openssh-client passwd procps python3 python3-pip python3-venv \
      ripgrep sudo tar tree unzip wget \
 && rm -rf /var/lib/apt/lists/* \
 && (getent group sudo >/dev/null || groupadd --system sudo) \
 && useradd --create-home --uid 1000 --shell /bin/bash agent \
 && usermod -aG sudo agent \
 && printf '%s\n' 'agent ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/agent \
 && chmod 0440 /etc/sudoers.d/agent \
 && install -d -o agent -g agent /workspace

WORKDIR /workspace
USER 1000
