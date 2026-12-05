# Brine

Brine deploys containerized apps to a Linux server you own through reviewed plans and an agent-friendly CLI.

Brine is experimental. Each version bump publishes release binaries for Linux and macOS, but no release exists yet, so build from source for now.

## Install

From a release, once one exists (Linux amd64 shown; see [releases](docs/releases.md) for the other platforms and attestation checks):

```sh
gh release download --repo ShaulLavo/brine --pattern brine-linux-amd64 --pattern SHA256SUMS
sha256sum --ignore-missing -c SHA256SUMS && install -m 0755 brine-linux-amd64 ~/.local/bin/brine
```

## Quick start

Install Go 1.26 or newer and `ssh`, then run:

```sh
git clone https://github.com/ShaulLavo/brine
cd brine
go build -o brine ./cmd/brine
./brine validate examples/offline/brine.toml --policy examples/offline/policy.toml
```

See the [overview](docs/overview.md), [getting started guide](docs/getting-started.md), [documentation](docs/README.md), and [status and limits](docs/status.md).

[MIT license](LICENSE) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md)
