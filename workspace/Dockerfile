# syntax=docker/dockerfile:1
# The sandbox workspace for asre and ard agents. The agents' built-in tools and
# the Workspace setup need a shell, git, curl, Python, jq and the usual
# command-line utilities; the old workspace image happened to be the Docker
# Hardened Claude Code image carrying those. Build the same toolset on a
# neutral Docker Hardened Debian base instead.
#
# The workspace-image GitHub Actions workflow builds and pushes this image to
# ghcr.io/dr00tb/kubernetes-agents-workspace on changes to this directory and
# weekly (Sunday) to pick up base image and package security updates. Update
# the pinned digest in the GitOps workspace manifests after a rebuild.
# Locally (with dhi.io credentials):
#   docker build -f workspace/Dockerfile \
#     -t ghcr.io/dr00tb/kubernetes-agents-workspace:latest workspace
#   docker push ghcr.io/dr00tb/kubernetes-agents-workspace:latest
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
