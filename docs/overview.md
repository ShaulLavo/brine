<p align="center">
  <img alt="A glass jar of brine on a wooden shelf with a small server rack pickled inside it. A cable runs from the jar to a laptop." src="assets/hero.webp">
</p>
<h1 align="center">Brine</h1>
<p align="center">Deploy containerized apps to a Linux server you own. Review a plan, apply it by ID, and let a coding agent drive the same commands through JSON.</p>
<p align="center"><a href="https://github.com/ShaulLavo/brine/actions/workflows/ci.yml"><img alt="Go CI status" src="https://github.com/ShaulLavo/brine/actions/workflows/ci.yml/badge.svg"></a></p>

```text
$ ./brine validate examples/offline/brine.toml --policy examples/offline/policy.toml
Valid app hello
Image: ghcr.io/team/hello@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
Domains: hello.example.com
Container port: 3000
Policy: operator-1
Environment: 1 keys (values hidden), secrets: 0 references, files: 0

$ ./brine plan examples/offline/brine.toml --offline --snapshot examples/offline/fresh-host.json --policy examples/offline/policy.toml
OFFLINE PLAN — NOT APPLYABLE
create  hello
+ image: sha256:aaaaaaaaaaaa... (linux/arm64, manifest unknown)
+ domain: hello.example.com
+ host port: 20000
+ resources: 512 MiB, 128 PIDs
~ render app service
~ routing generation: 0 -> 1
~ restart app
```

Brine is pre-1.0 and experimental. Output above is trimmed from a real run.

## Why Brine

- **One command to deploy.** `brine deploy brine.toml --target NAME --yes` reviews a plan, applies it and waits until the release passes its HTTPS health check through Caddy. Underneath, `brine plan` saves a plan on the server and `brine apply PLAN_ID` runs it after checking it is still fresh and still allowed by the operator policy.
- **Safe to retry.** Every apply carries an idempotency key, and `brine deploy` saves its own. If the connection drops, running the same command again finds the same operation instead of starting a second one.
- **Narrow credentials.** The deploy key can run one forced command, `brine host serve`. It gets no shell, no Podman socket and no root. The operator policy decides which images, domains and secrets it can use.
- **Built for agents.** `--json` prints exactly one envelope on stdout. `--no-input` forbids prompts. Exit codes separate usage errors (2), policy refusals (4), stale plans (5) and "recover first" (6).
- **Existing tools underneath.** Caddy for HTTPS, rootless Podman with Quadlet and systemd for containers, SQLite for control state, and Litestream for app databases.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/architecture.dark.svg">
  <img alt="The brine CLI on your machine talks over one restricted SSH key to brine host serve on the enrolled server. The dispatcher checks operator policy, journals intent in a control SQLite database, and launches a detached job that pulls the image, restarts the Podman app and stages a Caddy route." src="assets/architecture.light.svg">
</picture>

*Everything that changes the server goes through `brine host serve`. The detached job keeps running if your SSH session drops.*

## Quick start

You need Go 1.26 or newer, because `go.mod` declares `go 1.26.0`, and `ssh`, which `brine doctor` checks for and connected commands run. These steps run on your laptop and touch no server.

```sh
git clone https://github.com/ShaulLavo/brine
cd brine
go build -o brine ./cmd/brine
./brine doctor
./brine validate examples/offline/brine.toml --policy examples/offline/policy.toml
./brine plan examples/offline/brine.toml --offline --snapshot examples/offline/fresh-host.json --policy examples/offline/policy.toml
```

`doctor` prints `ssh` and `git` versions. The last command prints the `create` plan shown above, plus a plan hash. Offline plans are previews and cannot be applied.

There are no release binaries yet, so building from source is the only install path. Continue with [Getting started](getting-started.md) to read a plan, see a conflict plan and use the JSON mode.

## What you can do

- Preview a deploy without a server: [Getting started](getting-started.md)
- Enroll a server, then deploy, roll back and remove an app: [Deploy an app](guides/deploy-an-app.md)
- Give an app a SQLite database with backups: [Using a database](using-a-database.md)
- Fix a failed or stuck operation: [Troubleshooting](troubleshooting.md)
- Look up a command, flag or config key: [Commands](reference/commands.md), [Configuration](reference/configuration.md)

## How it works

The `brine` binary runs on your machine and also on the server. On the server, `brine host serve` reads one bounded JSON request per SSH connection, checks it against an allowlist and the root-owned operator policy, and writes one JSON response. Planning changes nothing on the server except saving the plan under its hash. `apply` journals the operation, then starts a transient systemd user unit that does the work, so a dropped connection leaves a durable record instead of a half-run script. [Architecture](ARCHITECTURE.md) walks through the layers, and [DECISIONS](DECISIONS.md) records why they look this way.

## Docs

[Getting started](getting-started.md) · [Guides](README.md#guides) · [Concepts](ARCHITECTURE.md) · [Reference](README.md#reference) · [Decisions](DECISIONS.md) · [All docs](README.md)

## Status

Pre-1.0, experimental, single maintainer. There is no release or tag yet. Details are in [Status and limits](status.md).

- **Works today:** enrollment, connected and offline planning, detached deploy, status, logs, diagnosis, reconcile, rollback, config and secret changes, start/stop/restart, stateless removal, SQLite databases with Litestream backups and restore checks.
- **Implemented, acceptance incomplete:** the remaining SQLite backup drills.
- **Not built:** the full Charm interface (`brine tui` shows a welcome screen), static drops, git previews, WebTransport publishing, migrations for existing databases. UDP is implemented, with physical delivery and interruption drills still open.
- **Platforms:** the server must be Debian 13 on amd64 or arm64. The client builds and runs on macOS arm64 and Linux. Windows is untested.
- **Evidence:** one physical Raspberry Pi (arm64) has run the deploy, rollback, recovery and reboot drills. That is not a production-readiness or zero-downtime claim.

## License, contributing, security

[MIT](../LICENSE). See [CONTRIBUTING.md](../CONTRIBUTING.md) for setup and checks, [AGENTS.md](../AGENTS.md) for coding agents, and [SECURITY.md](../SECURITY.md) to report a vulnerability.
