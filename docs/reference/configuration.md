# Configuration reference

Brine reads three kinds of configuration: the app definition (`brine.toml`), the operator policy, and the client target directory. Both TOML files are strict. Unknown fields, duplicate keys, wrong types and key names with different case are refused. Each file is limited to 1 MiB. Source: `internal/spec/spec.go`, `internal/spec/data.go`, `internal/policy/policy.go`.

Validate an app against a policy with `brine validate brine.toml --policy policy.toml`. Samples are in `examples/offline/`.

## App definition (`brine.toml`)

One file describes one app. `schema_version` is the only supported version, `1`.

### Top-level keys

| Key | Type | Required | Rule |
| --- | --- | --- | --- |
| `schema_version` | integer | yes | Must be `1`. |
| `name` | string | yes | Lowercase app name beginning with a letter, 1 to 63 bytes. It may contain lowercase letters, digits and hyphens inside, and must end with a lowercase letter or digit. |
| `image` | string | yes (unless `[build]` is set) | Explicit registry and repository, pinned with `@sha256:` and a 64-hex digest. A tag is allowed before the digest. Mutually exclusive with `[build]`. |
| `build` | table | no (client-only) | Build and push locally with Podman during `brine deploy`. Rejected by the host parser. See [`[build]`](#build). |
| `container_port` | integer | yes | 1024 to 65535. |
| `domains` | array of strings | yes | At least one. ASCII DNS names with two or more labels. No IP addresses, no `xn--` labels, no duplicates. Folded to lowercase. |
| `udp` | table | no | Planning only. See [`[udp]`](#udp). |
| `health` | table | no | See [`[health]`](#health). |
| `resources` | table | no | See [`[resources]`](#resources). |
| `environment` | table of strings | no | See [`[environment]`](#environment-and-secrets). |
| `secrets` | table of strings | no | See [`[environment]`](#environment-and-secrets). |
| `files` | array of tables | no | See [`[[files]]`](#files). |
| `runtime` | table | with databases | See [`[runtime]`](#runtime). |
| `databases` | array of tables | no | See [`[[databases]]`](#databases). |
| `schema_compatibility` | array of tables | no | See [`[[schema_compatibility]]`](#schema_compatibility). |
| `restore_invariants` | array of tables | no | See [`[[restore_invariants]]`](#restore_invariants). |

### `[build]`

Client-only table accepted by `brine deploy` and `brine validate`. Mutually exclusive with `image`. The host parser strictly rejects `[build]`; `brine deploy` builds and pushes on the client and sends wire TOML with `image` pinned by digest without modifying `brine.toml` on disk.

| Key | Type | Default | Rule |
| --- | --- | --- | --- |
| `repository` | string | required | Lowercase OCI registry and repository (`host/path`), without tag, digest, scheme, credentials, whitespace or control characters. |
| `context` | string | `.` | Clean relative directory path inside the `brine.toml` directory. No `..`, absolute path or control characters. |
| `dockerfile` | string | `Dockerfile` | Clean relative file path inside the `brine.toml` directory. Not `.`, no `..`, absolute path or control characters. |

### `[udp]`

| Key | Type | Rule |
| --- | --- | --- |
| `container_port` | integer | Required. 1024 to 65535. |
| `exposure` | string | Required. Exactly `public` or `tailnet`. |

One table is accepted for stateless and SQLite apps.
HTTP configuration remains required. The operator must grant the exact app and
exposure. Every UDP plan currently conflicts with `udp_execution_unavailable`;
no publication, lifecycle or remote reachability is enabled.

### `[health]`

| Key | Type | Default | Range |
| --- | --- | --- | --- |
| `path` | string | `/` | Absolute, clean HTTP path. No `%`, `\`, `?` or `#`. |
| `expected_status` | integer | `200` | 100 to 599. |
| `startup_deadline_seconds` | integer | `30` | 1 to 3600. |
| `timeout_seconds` | integer | `3` | 1 to 300, and not more than `startup_deadline_seconds`. |

### `[resources]`

| Key | Type | Rule |
| --- | --- | --- |
| `memory_mb` | integer | Positive 32-bit integer. Required when the table is present. |
| `pids_limit` | integer | Positive 32-bit integer. Required when the table is present. |

An omitted `[resources]` table resolves to the operator policy ceilings. Requests above a ceiling are refused.

### `[environment]` and `[secrets]`

`[environment]` maps variable names to literal string values. `[secrets]` maps variable names to Podman secret reference names, never values.

- Variable names match `[A-Za-z_][A-Za-z0-9_]*`. Names that start with `BRINE_` are reserved in both tables.
- A name cannot appear in both tables.
- Environment values may not contain `${`, NUL, or control characters other than tab, CR and LF. They must be valid UTF-8.
- A secret reference matches `[a-zA-Z0-9][a-zA-Z0-9_-]{0,252}`. The operator policy must list it under `allowed_secrets` for the app.

Set a secret value with `brine secret set APP NAME --target NAME`, which reads stdin.

### `[[files]]`

Each entry puts one small file into the container, read-only. Use it for a config file the image expects at a fixed path.

```toml
[[files]]
path = "/etc/waffle-relay/relay.json"
source = "relay.json"
```

| Key | Type | Rule |
| --- | --- | --- |
| `path` | string | Absolute, canonical container path of letters, digits, `.`, `_`, `@`, `+`, `-` and `/`. Not `/`, and not under `/proc`, `/sys`, `/dev` or `/run/secrets`. Not `/etc/hosts`, `/etc/hostname`, `/etc/resolv.conf` or `/run/.containerenv`. It cannot repeat, nest inside or contain another file's path or a database `mount_path`. |
| `source` | string | Path relative to the directory holding `brine.toml`. No `..`, no absolute path and no symlinks. Only the client reads it. |

- At most 16 files, 64 KiB each and 128 KiB per app.
- The file is mode 0444, so any container user can read it, including a distroless `nonroot` user. The app cannot change it.
- The content is part of the plan and the release. Changing a byte is a new release that restarts the app, and `brine rollback` restores the exact earlier bytes. Plans show each file's path and SHA-256, never its content.
- Files are public configuration. They are kept in the control database and in every plan. Never put a password, token or private key in one: use `[secrets]`. Brine refuses a file that contains a PEM private key.

### `[runtime]`

| Key | Type | Rule |
| --- | --- | --- |
| `uid` | integer | 1 to 65535. |
| `gid` | integer | 1 to 65535. |

Required when `[[databases]]` is present. It names the container user that owns the database files.

### `[[databases]]`

SQLite database declarations, at most 16. Each entry maps to storage the operator policy admits. See [Using a database](../using-a-database.md) for the workflow and the injected `BRINE_DB_<NAME>_*` variables.

| Key | Type | Required | Rule |
| --- | --- | --- | --- |
| `engine` | string | no | Only `sqlite` for an app with a container. |
| `name` | string | yes | `[a-z][a-z0-9-]{0,62}`. Unique, and unique after upper-casing with `-` mapped to `_`. |
| `persistent_root` | string | yes | Clean absolute path. Must lie under a policy `persistent_roots` entry. |
| `mount_path` | string | yes | Clean absolute container path. Mount paths of two databases cannot nest or match. |
| `filename` | string | yes | `[A-Za-z0-9][A-Za-z0-9._-]{0,127}`. |
| `backup_destination` | string | yes | Names a policy `backup_destinations` entry. Same grammar as `name`. |
| `sync_interval` | string | no | A positive Go duration. Default `1m`. The policy `backup` table bounds it. |
| `schema` | string | no | Schema file path, relative to `brine.toml`. |
| `marker` | string | no | Schema marker, only with `schema`. Default is derived as `sha256:` plus 12 hex digits. |


### `[[schema_compatibility]]`

Optional, at most 16, at most one per database.

| Key | Type | Rule |
| --- | --- | --- |
| `database` | string | A declared database name. |
| `accepts` | array of strings | 1 to 128 unique, valid markers. Stored sorted. |
| `startup` | string | Only `preserve`. |

Without an entry, Brine accepts only the current schema file's marker and uses `startup = "preserve"`.

### `[[restore_invariants]]`

Optional typed checks that `brine restore test` runs on a restored copy. At most 64.

| `kind` | Required keys | Notes |
| --- | --- | --- |
| `row_count` | `database`, `table`, `count` | No `column`. |
| `non_null` | `database`, `table`, `column` | |
| `integer_range` | `database`, `table`, `column`, `minimum`, `maximum` | |

### Example

```toml
schema_version = 1
name = "hello"
image = "ghcr.io/team/hello@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
container_port = 3000
domains = ["hello.example.com"]

[health]
path = "/healthz"
expected_status = 200
startup_deadline_seconds = 30
timeout_seconds = 3

[resources]
memory_mb = 256
pids_limit = 128

[environment]
APP_ENV = "production"
```

## Operator policy

The operator owns this file. On an enrolled server it is `/etc/ssh/brine/operator-policy.toml`, root-owned. Enrollment installs a default only when none exists. The default allows no registries, domains or secrets, and sets app ports 20000 to 20999, a 512 MiB memory ceiling, a 128 PID ceiling, a 1 GiB disk reserve and `caddy_port = 443`. `brine permissions` edits registries, domains, UDP grants and exact per-app secret-reference grants. Every other key needs a manual edit as root.

### Top-level keys

| Key | Type | Default | Rule |
| --- | --- | --- | --- |
| `schema_version` | integer | none, required | Must be `1`. |
| `version` | string | none, required | Operator revision token, `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`. |
| `resources.memory_mb` | integer | none, required | Positive 32-bit ceiling. |
| `resources.pids_limit` | integer | none, required | Positive 32-bit ceiling. |
| `app_ports.min`, `app_ports.max` | integer | `20000`, `20999` | At least 1024, ordered. |
| `minimum_free_disk_bytes` | integer | `1073741824` | Positive. Planning requires at least this much free disk. |
| `caddy_port` | integer | unset | Deployment currently requires `443`. |
| `persistent_roots` | array of strings | none | Clean absolute non-root paths that do not overlap. |
| `allow_archive_purge` | boolean | `false` | Permits reviewed archive purge. |

### Allow lists

| Key | Shape | Rule |
| --- | --- | --- |
| `allowed_registries` | array of `{host, repository_prefixes}` | `host` is an exact ASCII registry host with an optional port. A prefix matches that repository and its descendants. A host with no prefixes allows nothing. Aliases are not expanded: `docker.io/library/alpine` and `docker.io/alpine` are different. |
| `allowed_domains` | array of strings | Exact names or `*.suffix`. A wildcard matches one or more subdomain labels, never the apex. |
| `allowed_secrets` | table of app name to array of references | An absent app may use no secrets. References are case-sensitive. `permissions plan --secret-app APP --allow-secret-ref REF` grants one pair; `--revoke-secret-ref REF` removes it. `--app` is audit-only. |
| `udp_grants` | array of `{app, exposure, bind_address, client_address, host_ports}` | One exact per-app grant, with a specified literal bind address and at most 64 unprivileged ports outside the HTTP range. `permissions plan --allow-udp-grant FILE` accepts strict JSON up to 4096 bytes. `--revoke-udp-grant APP` refuses live or unreadable reservations. See [UDP planning](../CONTRACTS.md#udp-planning-and-authority). |

An empty or missing allow list denies everything.

### Backup and data tables

| Key | Shape | Notes |
| --- | --- | --- |
| `backup_destinations` | array of `{reference, endpoint, region, bucket, base_prefix, path_style, credential_ref}` | S3-compatible destinations. `reference` is what an app's `backup_destination` names. References must be unique. |
| `backup_retention` | array of `{destination, endpoint, bucket, base_prefix, verification_id, verified_at, freshness_seconds, no_object_expiration}` | Evidence that a destination keeps objects. Must match a declared destination. |
| `backup` | `{min_sync_interval, max_sync_interval, snapshot_interval, min_snapshot_interval, max_snapshot_interval}` | Go durations. Defaults `10s`, `1h`, `6h`, `1h`, `24h`. Min sync at least `10s`, max sync at most `1h`, snapshots between `1h` and `24h`. |
| `data_initialization` | `{max_backup_age_seconds, max_restore_test_age_seconds, recovery_window_seconds}` | Bounds for first initialization: at most 86400, 300 and 2592000. All positive when present. |

### Example

```toml
schema_version = 1
version = "operator-1"
allowed_domains = ["*.example.com"]

[[allowed_registries]]
host = "ghcr.io"
repository_prefixes = ["team"]

[resources]
memory_mb = 512
pids_limit = 128

[allowed_secrets]
hello = ["hello-token"]
```

This is `examples/offline/policy.toml` with the unrelated lines removed.

## Client target directory

`brine enroll` writes the pinned target (SSH destination, host key pin, client identity) to a private directory on the client. Every connected command reads it.

| Platform | Default location |
| --- | --- |
| Linux | `$XDG_CONFIG_HOME/brine/targets`, or `~/.config/brine/targets` |
| macOS | `~/Library/Application Support/brine/targets` |

Pass `--config-dir DIR` to use another directory. Keep the same `--target` and `--config-dir` for the whole workflow. The default comes from Go's `os.UserConfigDir`.

## Machine mode and terminal output

| Flag or variable | Effect |
| --- | --- |
| `--json` | One JSON envelope on stdout. |
| `--jsonl` | One JSON envelope per line. Cannot be combined with `--json`. |
| `--no-input` | Fail with `input_required` instead of prompting. `--json` and `--jsonl` imply it. |
| `NO_COLOR` (non-empty) | Removes styling from human output. |
| `SSH_AUTH_SOCK` | When set, the SSH agent socket is passed through to OpenSSH for every command that opens an SSH connection. |

The envelope fields, error codes and exit codes are in [CONTRACTS](../CONTRACTS.md#machine-modes).
