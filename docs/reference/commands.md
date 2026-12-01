
### `brine apply`

```text
Accept a plan for detached execution on the target

Usage:
  brine apply PLAN_ID --target NAME [flags]

Flags:
      --config-dir string        Private client target directory
  -h, --help                     help for apply
      --idempotency-key string   Reuse this key to recover the same operation after a lost response
      --target string            Pinned target name
```

### `brine archive`

```text
Review and retire data archives

Usage:
  brine archive [command]

Available Commands:
  credentials Renew only one retained archive binding and epoch without activating a replica
  maintain    Review retained-data verification or local deletion and inspect interrupted deletion
  sqlite      Inspect and resolve prepared SQLite removal without deleting data
  status      Read archived credential health, retained verification and local deletion state

Flags:
  -h, --help   help for archive

Use "brine archive [command] --help" for more information about a command.
```

### `brine archive credentials`

```text
Renew only one retained archive binding and epoch without activating a replica

Usage:
  brine archive credentials [command]

Available Commands:
  plan        Review archived credential renewal with current original binding/epoch policy
  set         Store bounded private S3 credential JSON on stdin in the archived namespace

Flags:
  -h, --help   help for credentials

Use "brine archive credentials [command] --help" for more information about a command.
```

### `brine archive credentials plan`

```text
Review archived credential renewal with current original binding/epoch policy

Usage:
  brine archive credentials plan ARCHIVE_ID --binding ID --epoch ID --target NAME [flags]

Flags:
      --binding string      Original archived binding ID (required)
      --config-dir string   Private client target directory
      --epoch string        Original archived epoch ID (required)
      --expires-at string   Optional issuer-supplied UTC expiry
  -h, --help                help for plan
      --target string       Pinned target name
```

### `brine archive credentials set`

```text
Store bounded private S3 credential JSON on stdin in the archived namespace

Usage:
  brine archive credentials set ARCHIVE_ID --binding ID --epoch ID --target NAME [flags]

Flags:
      --binding string      Original archived binding ID (required)
      --config-dir string   Private client target directory
      --epoch string        Original archived epoch ID (required)
  -h, --help                help for set
      --plan string         Exact reviewed archived credential plan
      --target string       Pinned target name
```

### `brine archive maintain`

```text
Review retained-data verification or local deletion and inspect interrupted deletion

Usage:
  brine archive maintain [command]

Available Commands:
  apply       Apply one exact reviewed maintenance plan in a detached operation
  plan        Review exact verify_retention, purge_archive or expire_archive intent
  resolve     Inspect and settle only an already-journaled unknown local deletion

Flags:
  -h, --help   help for maintain

Use "brine archive maintain [command] --help" for more information about a command.
```

### `brine archive maintain apply`

```text
Apply one exact reviewed maintenance plan in a detached operation

Usage:
  brine archive maintain apply ARCHIVE_ID --plan ID --target NAME [flags]

Flags:
      --config-dir string        Private client target directory
  -h, --help                     help for apply
      --idempotency-key string   Reuse the reported key to recover the same operation after a lost response
      --no-wait                  Return the accepted operation ID without waiting for verification
      --plan string              Exact reviewed maintenance plan
      --target string            Pinned target name
```

### `brine archive maintain plan`

```text
Review exact verify_retention, purge_archive or expire_archive intent

Usage:
  brine archive maintain plan ARCHIVE_ID --kind KIND --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for plan
      --kind string         verify_retention, purge_archive or expire_archive (required)
      --target string       Pinned target name
```

### `brine archive maintain resolve`

```text
Inspect and settle only an already-journaled unknown local deletion

Usage:
  brine archive maintain resolve OPERATION_ID --target NAME [flags]

Flags:
      --config-dir string        Private client target directory
  -h, --help                     help for resolve
      --idempotency-key string   Reuse the reported key to recover the same operation after a lost response
      --no-wait                  Return the accepted operation ID without waiting for verification
      --target string            Pinned target name
```

### `brine archive sqlite`

```text
Inspect and resolve prepared SQLite removal without deleting data

Usage:
  brine archive sqlite [command]

Available Commands:
  inspect     Inspect preparation and disposition progress, including before a manifest exists
  resolve     Continue retirement or safely abandon the original removal attempt

Flags:
  -h, --help   help for sqlite

Use "brine archive sqlite [command] --help" for more information about a command.
```

### `brine archive sqlite inspect`

```text
Inspect preparation and disposition progress, including before a manifest exists

Usage:
  brine archive sqlite inspect ARCHIVE_ID --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for inspect
      --target string       Pinned target name
```

### `brine archive sqlite resolve`

```text
Continue retirement or safely abandon the original removal attempt

Usage:
  brine archive sqlite resolve OPERATION_ID --continue|--abandon --target NAME [flags]

Flags:
      --abandon                  Release the original fences only if runtime and data are unchanged
      --config-dir string        Private client target directory
      --continue                 Continue with fresh original-source verification
  -h, --help                     help for resolve
      --idempotency-key string   Reuse the reported key to recover the same operation after a lost response
      --no-wait                  Return the accepted operation ID without waiting for verification
      --target string            Pinned target name
```

### `brine archive status`

```text
Read archived credential health, retained verification and local deletion state

Usage:
  brine archive status ARCHIVE_ID --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for status
      --target string       Pinned target name
```

### `brine backup`

```text
Manage private SQLite backup credentials

Usage:
  brine backup [command]

Available Commands:
  credentials Plan and deliver externally issued S3 credentials

Flags:
  -h, --help   help for backup

Use "brine backup [command] --help" for more information about a command.
```

### `brine backup credentials`

```text
Plan and deliver externally issued S3 credentials

Usage:
  brine backup credentials [command]

Available Commands:
  plan        Plan a private credential version without reading credential values
  set         Deliver a bounded private JSON credential packet on stdin

Flags:
  -h, --help   help for credentials

Use "brine backup credentials [command] --help" for more information about a command.
```

### `brine backup credentials plan`

```text
Plan a private credential version without reading credential values

Usage:
  brine backup credentials plan APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
      --database string     Database name (required for apps with multiple databases)
      --expires-at string   Optional issuer-supplied UTC expiry (RFC3339 with Z)
  -h, --help                help for plan
      --target string       Pinned target name
```

### `brine backup credentials set`

```text
Deliver a bounded private JSON credential packet on stdin

Usage:
  brine backup credentials set APP --plan-id ID --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
      --database string     Database name (required for apps with multiple databases)
  -h, --help                help for set
      --no-wait             Return the detached operation ID without waiting for its receipt
      --plan-id string      Confirmed credential plan identity
      --target string       Pinned target name
```

### `brine config`

```text
Plan app configuration changes

Usage:
  brine config [command]

Available Commands:
  set         Edit environment, resources, domains, health or secret references

Flags:
  -h, --help   help for config

Use "brine config [command] --help" for more information about a command.
```

### `brine config set`

```text
Edit environment, resources, domains, health or secret references

Usage:
  brine config set APP KEY=VALUE... --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for set
      --target string       Pinned target name
      --unset stringArray   Remove an environment key (repeatable)
```

### `brine data`

```text
Prepare persistent data without starting an application

Usage:
  brine data [command]

Available Commands:
  init        Review and initialize never-started empty data with a verified backup
  prepare     Plan approved allocation before credentials, schema initialization and deploy
  schema      Write the derived initializer JSON for review

Flags:
  -h, --help   help for data

Use "brine data [command] --help" for more information about a command.
```

### `brine data init`

```text
Review and initialize never-started empty data with a verified backup

Usage:
  brine data init APP [flags]

Flags:
      --artifact string             Local reviewed initializer JSON exported by brine data schema
      --config-dir string           Private client target directory
      --first-release-plan string   Exact retained deployment or preparation plan
  -h, --help                        help for init
      --no-wait                     Return the accepted job ID without waiting
      --plan                        Review SQL and catalog without changing schema
      --plan-id string              Apply this initialization plan; never replay an attempted mutation
      --target string               Pinned target name
```

### `brine data prepare`

```text
Plan approved allocation before credentials, schema initialization and deploy

Usage:
  brine data prepare <brine.toml> --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for prepare
      --target string       Pinned target name
```

### `brine data schema`

```text
Write the derived initializer JSON for review

Usage:
  brine data schema <brine.toml> --database NAME [flags]

Flags:
      --database string   Declared database whose initializer to export
  -h, --help              help for schema
```

### `brine deploy`

```text
Review and run data preparation, initialization and release in order

Usage:
  brine deploy <brine.toml> --target NAME [flags]

Flags:
      --backup-credentials string   Existing 0600 JSON packet with externally issued backup credentials
      --config-dir string           Private client target directory
  -h, --help                        help for deploy
      --target string               Pinned target name
      --yes                         Approve the combined review and execute in order
```

### `brine diagnose`

```text
Gather a bounded read-only troubleshooting report

Usage:
  brine diagnose [APP] --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for diagnose
      --target string       Pinned target name
```

### `brine doctor`

```text
Check client dependencies and optional read-only target readiness

Usage:
  brine doctor [--target NAME] [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for doctor
      --target string       Pinned target name
```

### `brine enroll`

```text
Enroll through the operator's own admin SSH access

Usage:
  brine enroll <ssh-destination> [flags]

Flags:
      --config-dir string                  Private client target directory
      --deploy-key string                  Path to the operator-supplied Ed25519 public deploy key
      --finish                             Verify an existing enrollment and finish its private client target config
  -h, --help                               help for enroll
      --host-binary string                 Matching-architecture Linux brine binary
      --identity string                    Private key path (defaults to --deploy-key without .pub)
      --quiesce string                     Update quiescence: store or runner (all apps stop) (default "store")
      --replace-unrecorded-binary string   Exact observed SHA256 of an unrecorded installed binary
      --target-name string                 Name of the pinned client target
      --undo                               Remove only verified enrollment-owned resources
      --update                             Review and apply an exact-artifact update, or resume it
      --update-abort                       Abort the pending update using its retained candidate and capture
      --yes                                Still requires terminal stdin and typed target-name confirmation
```

### `brine init`

```text
Generate a local app spec from explicit flags in an existing directory. Machine, no-input and nonterminal invocations preview without writing unless --yes is supplied. Human terminals review with a, then y. Existing identical files are unchanged; other paths are never overwritten. A target checks only its existing local pin. No image, host policy or deployment is verified.

Usage:
  brine init [DIRECTORY] --name NAME --image REPOSITORY@sha256:DIGEST --container-port PORT --domain DOMAIN [flags]

Flags:
      --config-dir string    Private client target directory
      --container-port int   Explicit container HTTP port
      --domain stringArray   Explicit domain, repeat for each domain
      --health-path string   HTTP health path (default "/")
  -h, --help                 help for init
      --image string         Explicit OCI image pinned by sha256 digest
      --name string          Explicit app name
      --target string        Pinned target name
      --yes                  Authorize only local brine.toml creation
```

### `brine logs`

```text
Read a bounded, best-effort redacted app log tail

Usage:
  brine logs APP [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for logs
      --since string        Earliest timestamp (RFC3339)
      --tail int            Maximum log entries (1-1000) (default 100)
      --target string       Enrolled target name (required)
```

### `brine permissions`

```text
Manage registry, domain, UDP and secret-reference permissions through operator admin SSH

Usage:
  brine permissions [command]

Available Commands:
  apply
  plan
  show
  status

Flags:
      --admin string        Operator admin SSH destination; never the restricted deploy credential
      --config-dir string   Private client target directory
  -h, --help                help for permissions
      --target string       Pinned enrolled target

Use "brine permissions [command] --help" for more information about a command.
```

### `brine permissions apply`

```text
Usage:
  brine permissions apply [flags]

Flags:
  -h, --help                     help for apply
      --idempotency-key string   Stable 32-hex permission operation key
      --plan-id string           Reviewed permission plan ID

Global Flags:
      --admin string        Operator admin SSH destination; never the restricted deploy credential
      --config-dir string   Private client target directory
      --target string       Pinned enrolled target
```

### `brine permissions plan`

```text
Usage:
  brine permissions plan [flags]

Flags:
      --allow-domain stringArray        Allow an exact domain (repeatable)
      --allow-registry stringArray      Allow an exact REGISTRY/REPOSITORY prefix (repeatable)
      --allow-secret-ref stringArray    Allow an exact logical secret reference for --secret-app (repeatable; never a value)
      --allow-udp-grant stringArray     Allow an exact UDP grant from a JSON file (repeatable)
      --app string                      Optional app label for the audit record; does not grant app-specific authority
  -h, --help                            help for plan
      --revoke-domain stringArray       Revoke an exact domain (repeatable)
      --revoke-registry stringArray     Revoke an exact REGISTRY/REPOSITORY prefix (repeatable)
      --revoke-secret-ref stringArray   Revoke an exact logical secret reference for --secret-app (repeatable)
      --revoke-udp-grant stringArray    Revoke the UDP grant for an app without live reservations (repeatable)
      --secret-app stringArray          Exact app for secret-reference changes; supply once with secret-ref flags

Global Flags:
      --admin string        Operator admin SSH destination; never the restricted deploy credential
      --config-dir string   Private client target directory
      --target string       Pinned enrolled target
```

### `brine permissions show`

```text
Usage:
  brine permissions show [flags]

Flags:
  -h, --help   help for show

Global Flags:
      --admin string        Operator admin SSH destination; never the restricted deploy credential
      --config-dir string   Private client target directory
      --target string       Pinned enrolled target
```

### `brine permissions status`

```text
Usage:
  brine permissions status [flags]

Flags:
  -h, --help                     help for status
      --idempotency-key string   Stable 32-hex permission operation key

Global Flags:
      --admin string        Operator admin SSH destination; never the restricted deploy credential
      --config-dir string   Private client target directory
      --target string       Pinned enrolled target
```

### `brine plan`

```text
Preview a non-applyable offline plan. Use --target NAME for connected planning on an enrolled host. Image platform is an offline assumption from the snapshot, not a registry verification.

Usage:
  brine plan <brine.toml> --target NAME | --offline --snapshot <snapshot.json> --policy <policy file> [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for plan
      --offline             Require local snapshot planning; never contact infrastructure
      --out string          Existing directory for the private, hash-named offline plan file
      --policy string       Explicit operator policy TOML file
      --snapshot string     Target snapshot JSON file
      --state string        Committed Brine release state JSON file (required for installed apps)
      --target string       Pinned target name
```

### `brine reconcile`

```text
Inspect interrupted operations and safely settle their outcomes

Usage:
  brine reconcile --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
      --dry-run             Preview recovery without writing events or applying effects
  -h, --help                help for reconcile
      --target string       Pinned target name
```

### `brine remove`

```text
Plan removal without deleting local or remote data. SQLite removal consumes reviewed preparation points, starts nothing and retains its archive for 30 days after commit. Early purge requires a separate reviewed plan.

Usage:
  brine remove APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for remove
      --target string       Pinned target name
```

### `brine resolve`

```text
Resolve deployment recovery; SQLite tasks use brine archive sqlite resolve

Usage:
  brine resolve OPERATION_ID --target NAME [flags]

Flags:
      --config-dir string        Private client target directory
  -h, --help                     help for resolve
      --idempotency-key string   Reuse this key to recover the same operation after a lost response
      --target string            Pinned target name
```

### `brine restart`

```text
Plan to restart the app's owned unit

Usage:
  brine restart APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for restart
      --target string       Pinned target name
```

### `brine restore`

```text
Verify remote backups in isolation without changing live application data. SQLite prepare stops the app writer and may stop the replica. It holds a data fence. Abandon releases that fence and starts no service.

Usage:
  brine restore [command]

Available Commands:
  abandon     Release an unused SQLite preparation's fence without starting anything
  prepare     Stop writers and verify an exact fenced SQLite recovery point
  status      Observe SQLite backup health with bounded read-only remote probes
  test        Restore into an isolated private workspace and check declared data invariants

Flags:
  -h, --help   help for restore

Use "brine restore [command] --help" for more information about a command.
```

### `brine restore abandon`

```text
Release the fence of an unused or failed SQLite preparation after checking that the stopped source is locally unchanged and settled. Abandon starts nothing. The app and its replica start again only on the next explicit start, deploy or reboot, through their normal startup permits.

Usage:
  brine restore abandon PREPARATION_ID --target NAME [flags]

Flags:
      --config-dir string        Private client target directory
  -h, --help                     help for abandon
      --idempotency-key string   Reuse the reported key to recover the same operation after a lost response
      --no-wait                  Return the accepted operation ID without waiting for verification
      --target string            Pinned target name
```

### `brine restore prepare`

```text
This command STOPS the app's writers, then obtains and independently verifies an exact remote recovery point for one SQLite database. A durable data fence is recorded before writers stop and remains held after success. While it is held, the app's and the replica's startup permits refuse, so both stay stopped, including across a reboot, until the preparation is abandoned.

The replica is stopped as part of preparation and is never started or restarted by it. Use --supersedes PREPARATION_ID to replace an unconsumed preparation under the same fence without starting anything; it re-verifies retained coverage, takes a new barrier from a replica that is still running, or captures a new snapshot of an unchanged stopped source.

For an unreleased source, pass both --declaration-plan PLAN_ID and --credential-version N. A successor may inherit those exact references. Neither option activates replication.

A prepared point is admissible for ten minutes, clipped by recorded retention. Its fence never expires on its own. Check it with: brine restore test APP --point PREPARATION_ID.

Usage:
  brine restore prepare APP --target NAME [flags]

Flags:
      --config-dir string         Private client target directory
      --credential-version uint   Exact delivered credential version for an unreleased SQLite source
      --database string           SQLite database name (required when more than one is present)
      --declaration-plan string   Exact retained declaration plan for an unreleased SQLite source
  -h, --help                      help for prepare
      --idempotency-key string    Reuse the reported key to recover the same operation after a lost response
      --no-wait                   Return the accepted operation ID without waiting for verification
      --supersedes string         Unconsumed preparation ID to replace under the same fence
      --target string             Pinned target name
```

### `brine restore status`

```text
Inspect SQLite replica service, remote access, remote restore watermark, credential expiry, lifecycle evidence and independently verified history. A running service or remote watermark is not proof of durability. Local position, lag and possible loss remain unknown. This command never stops writers, starts replication or prepares a recovery point.

Usage:
  brine restore status APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
      --database string     SQLite database name (required when more than one is present)
  -h, --help                help for status
      --target string       Pinned target name
```

### `brine restore test`

```text
Restore into an isolated private workspace and check declared data invariants

Usage:
  brine restore test APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
      --database string     Database name (required for apps with multiple databases)
  -h, --help                help for test
      --no-wait             Return the detached operation ID without waiting for its receipt
      --point string        Durable immutable restore-point ID
      --target string       Pinned target name
      --txid string         Exact nonzero hexadecimal Litestream transaction ID
```

### `brine rollback`

```text
Plan a rollback without changing app or data

Usage:
  brine rollback APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for rollback
      --release string      Stored release ID (default: previous known-good)
      --target string       Pinned target name
```

### `brine secret`

```text
Store unbound app secret versions

Usage:
  brine secret [command]

Available Commands:
  set         Read a secret value from stdin and store an immutable unbound version

Flags:
  -h, --help   help for secret

Use "brine secret [command] --help" for more information about a command.
```

### `brine secret set`

```text
Read a secret value from stdin and store an immutable unbound version

Usage:
  brine secret set APP NAME --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for set
      --target string       Pinned target name
```

### `brine start`

```text
Plan to start the app's owned unit

Usage:
  brine start APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for start
      --target string       Pinned target name
```

### `brine status`

```text
Read app releases and health, or poll an operation

Usage:
  brine status [APP] --target NAME [flags]

Flags:
      --after-cursor uint   Return events after this sequence number
      --config-dir string   Private client target directory
  -h, --help                help for status
      --operation string    Accepted operation ID
      --target string       Pinned target name
```

### `brine stop`

```text
Plan to stop the app's owned unit

Usage:
  brine stop APP --target NAME [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for stop
      --target string       Pinned target name
```

### `brine tui`

```text
Browse enrolled targets, app status, operation timelines and bounded, redacted log tails. Use --spec FILE to plan a stateless HTTP release, or --operation ID to resume observation without a committed app. Database, managed-engine and UDP specs use deploy instead. Review release, restart, stop, start or previous known-good rollback plans, then confirm with a and y to apply. Uncertain acceptance retains the same plan and key for explicit recovery. Use d on apps, app details or a validated operation to read diagnosis. In diagnosis, r refreshes the captured scope, esc or q goes back, and x exits locally with a six-finding-code summary and the original diagnose command after terminal cleanup. Suggestions are never executed. Quitting never cancels a host job. Without --target it starts on the target picker.

Usage:
  brine tui [flags]

Flags:
      --config-dir string   Private client target directory
  -h, --help                help for tui
      --operation string    Existing operation ID to observe, even without a committed app
      --spec string         Local stateless HTTP app spec to plan and review
      --target string       Pinned target name
```

### `brine validate`

```text
Validate an app against an explicit policy without contacting a host

Usage:
  brine validate <brine.toml> --policy <policy file> [flags]

Flags:
  -h, --help            help for validate
      --policy string   Explicit operator policy TOML file
```

### `brine version`

```text
Show the CLI version

Usage:
  brine version [flags]

Flags:
  -h, --help   help for version
```
