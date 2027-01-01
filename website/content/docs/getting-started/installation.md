---
title: "Installation"
description: "How to install the Denkeeper binary on Linux and macOS."
date: 2025-01-01T00:00:00+00:00
lastmod: 2027-01-02T00:00:00+00:00
draft: false
weight: 10
toc: true
---

## Quick install

The fastest way to install Denkeeper is the one-liner script. It detects your OS and architecture, downloads the latest release, verifies the SHA256 checksum, and installs to `/usr/local/bin`:

```bash
curl -fsSL https://denkeeper.io/install.sh | sh
```

To pin a specific version:

```bash
curl -fsSL https://denkeeper.io/install.sh | sh -s -- --version v0.52.8
```

The script honours two environment variables: `INSTALL_DIR` to install into another existing directory instead of `/usr/local/bin` (it falls back to `sudo` only when that directory isn't writable), and `GITHUB_TOKEN` to avoid GitHub API rate limits when resolving the latest release:

```bash
mkdir -p "$HOME/.local/bin"
curl -fsSL https://denkeeper.io/install.sh | INSTALL_DIR="$HOME/.local/bin" sh
```

If that directory is not on your `PATH`, add it (`export PATH="$HOME/.local/bin:$PATH"`) or run the binary by its full path.

## Homebrew (macOS)

```bash
brew install Temikus/denkeeper/denkeeper
```

## Linux packages

`.deb` and `.rpm` packages are published with each release. They include a systemd service unit and create a `denkeeper` system user automatically.

### Debian / Ubuntu

```bash
# On ARM, replace amd64 with arm64
VERSION=$(curl -fsSL https://api.github.com/repos/Temikus/denkeeper/releases/latest | grep '"tag_name"' | sed 's/.*"\(v[^"]*\)".*/\1/')
curl -fsSL "https://github.com/Temikus/denkeeper/releases/download/${VERSION}/denkeeper_${VERSION#v}_linux_amd64.deb" -o denkeeper.deb
sudo dpkg -i denkeeper.deb
```

### RHEL / Fedora

```bash
# On ARM, replace amd64 with arm64
VERSION=$(curl -fsSL https://api.github.com/repos/Temikus/denkeeper/releases/latest | grep '"tag_name"' | sed 's/.*"\(v[^"]*\)".*/\1/')
curl -fsSL "https://github.com/Temikus/denkeeper/releases/download/${VERSION}/denkeeper_${VERSION#v}_linux_amd64.rpm" -o denkeeper.rpm
sudo rpm -i denkeeper.rpm
```

After installing via `.deb` or `.rpm`, follow the post-install instructions printed to your terminal to configure and start the service.

## Docker

Multi-architecture images are published to GitHub Container Registry:

```bash
docker pull ghcr.io/temikus/denkeeper:latest
```

Run with a bind-mounted config:

```bash
mkdir -p ~/.denkeeper
docker run -d \
  --name denkeeper \
  --user "$(id -u):$(id -g)" \
  -v ~/.denkeeper:/data \
  -e DENKEEPER_DATA_DIR=/data \
  ghcr.io/temikus/denkeeper:latest
```

The container reads config from the `DENKEEPER_CONFIG` env var (default `/data/denkeeper.toml`). Override with `-e DENKEEPER_CONFIG=/path/to/config.toml`. The image does not set `DENKEEPER_DATA_DIR`, so pass `-e DENKEEPER_DATA_DIR=/data` (or set `data_dir` in the config) to keep the database, personas and skills on the mounted volume. The image runs as UID 65534 by default; `--user` runs it as you so it can write to your host-owned `~/.denkeeper`. Create that directory first, as above: if it is missing, Docker creates it owned by root and the container cannot write to it.

## Helm (Kubernetes)

A Helm chart is available in the repository:

```bash
helm install denkeeper deploy/helm/denkeeper/ \
  --set secrets.llmAnthropicApiKey=sk-ant-... \
  --set secrets.telegramToken=123456:ABC...
```

The chart supports Ingress, PVC persistence, secrets management (or `existingSecret` for external secret managers), and security-hardened pod defaults. See [`deploy/helm/denkeeper/values.yaml`](https://github.com/Temikus/denkeeper/blob/main/deploy/helm/denkeeper/values.yaml) for all options.

## From source

Requires Go 1.26+ and Node.js 24+ (for the web dashboard build). The repository pins its toolchain with [mise](https://mise.jdx.dev/); `just` recipes shell out through it:

```bash
git clone https://github.com/Temikus/denkeeper.git
cd denkeeper
just build-full   # builds web UI then the binary
./pkg/bin/denkeeper version
```

## Verify your installation

```bash
denkeeper version
```

This prints the version, commit, build date, Go version, and platform. Note that it is a subcommand — there is no `--version` flag.

Next: [First run](/docs/getting-started/first-run/) to create your configuration.
