# Brine v1 contracts

**Status: Approved design target; implementation is tracked per task.** See [DECISIONS.md](DECISIONS.md) for where state lives, transport, Caddy, secrets and ports, and the phase plans for shipped behavior and remaining acceptance gates. Connected planning and stateless deployment/recovery are implemented; `tui` browses targets, apps, bounded logs and operations, and reviews and confirms bounded lifecycle plans. Bounded stateless HTTP release entry and direct operation resume are implemented. Read-only diagnosis and explicit diagnostic exit are implemented. Local initialization creates one app spec after explicit approval. Local success, failure, disconnect and resume tests cross the same Store, jobs, dispatcher and release executor for TUI and machine commands, with synthetic external adapters. Physical deployment parity and full UI acceptance remain open. Do not infer that every contract below is shipped.

## Local initialization

`brine init [DIRECTORY]` requires `--name`, a digest-pinned `--image`,
`--container-port`, and at least one `--domain`. The directory must exist.
`--health-path` defaults to `/`; health status, startup deadline, and probe
timeout default to 200, 30 seconds, and 3 seconds.

Init generates only `brine.toml`. Machine modes, `--no-input`, and nonterminals
preview without writing. `--yes`, or a successful terminal review with `a` then
visible `y`, authorizes only this local creation. Deliberate back or quit returns
`cancelled` with exit 0; interruption returns exit 130. Failed terminal I/O cannot
approve creation. Identical regular files return `unchanged`; different files,
symlinks, directories, and special files return conflict with exit 5. Unreadable
paths return an operational error. Init never overwrites an existing path.

The command holds the selected directory, stages a private same-directory file,
syncs and closes it, and publishes without replacement. It removes its staging
file on handled exits. A process crash can leave `.brine-init-*.tmp`; init never
removes another invocation's files. Failure after publication preserves the spec
and returns failure. An exact rerun returns `unchanged`.

The schema-1 envelope adds only command-local data: ordered fields `status`,
`file`, `content`, `target`, and `next_commands`. Status is `preview`, `created`,
`unchanged`, or human `cancelled`. JSONL emits one final envelope. An explicit
`--target` checks only an existing local pin and appears in next commands, never
in TOML or global defaults. Without a selection, `NAME` in the next plan command
is an unbound placeholder. Init does not build an app, contact a registry or host,
check host policy, enroll a target, or deploy. Human output offers `tui --spec`
for interactive review and the existing machine plan command. Machine
`next_commands` retains the deterministic plan command.

## App-owned UDP and WebTransport (D10)

The UDP-only delivery owns policy-approved UDP allocation,
publishing, inventory and lifecycle recovery. The app owns its game protocol,
authentication and any app-managed TLS. Plain UDP requires no certificate,
WebTransport declaration or echo-health interface. Its endpoint facts contain
the approved client address, port, protocol and exposure, not a guessed
WebTransport URL. Publication and runtime lifecycle execution remain unavailable.

Optional TLS file delivery is a later extension.
`file_secrets` binds immutable app-scoped certificate/key versions.
App-managed hashes leave short-lived certificate rotation and trusted browser
`serverCertificateHashes` delivery to the app, with no Brine key injection or
claim of normal public trust. WebTransport browser/draft interoperability is
application evidence, separate from UDP deployment readiness.

Default readiness combines existing HTTP health with ownership of the exact expected UDP mapping/listener. Protocol-session verification and remote UDP reachability are separate facts and remain unverified unless actually probed. Optional WebTransport health requires an explicit bounded echo contract or a supported app-specific protocol; ordinary-health Rust servers do not implement it merely to deploy. The optional nonce exchange and refusal budgets are still to be specified. A successful HTTP/3 GET never substitutes for that opted-in protocol check. Shared UDP 443 and private previews remain separately gated.

### UDP planning and authority

The strict optional `[udp]` table has two required fields, `container_port`
and `exposure`. Ports are 1024 through 65535. Exposure is exactly `public`
or `tailnet`. The parser rejects arrays, unknown fields and host bind overrides. Omission means no UDP intent and no new
canonical desired or plan fields for an uninvolved HTTP-only app.

An exact per-app `[[udp_grants]]` policy entry supplies `app`, `exposure`,
`bind_address`, `client_address` and `host_ports = { min, max }`. The bind
address is a canonical, specified IPv4 or IPv6 literal, never a wildcard,
multicast, mapped IPv6 or zoned address. The client address is a canonical IP
literal or lowercase DNS name and is never resolved. Ranges contain at most
64 unprivileged ports and cannot overlap the HTTP app range or 80, 443 and
2019. Grants on the same address cannot overlap. No grant or a different
exposure gives `policy.udp_denied`, using machine error `policy_refused`.

`permissions plan --allow-udp-grant FILE` accepts one strict JSON grant per
file, bounded to 4096 bytes. `--revoke-udp-grant APP` removes only that app's
grant. The existing operator-admin plan/apply channel reviews exact before
and after policy hashes. Revocation checks durable reservations both at plan
and apply time under the runner mutation lock. A live or unreadable
reservation refuses. The restricted deploy credential gains no grant-editing
authority. The internal `host udp-grant-check` helper only reads the enrolled
runner's existing control state and cannot edit policy or reservations.
It reads a bounded, WAL-aware private copy without opening live SQLite files
or reacquiring the mutation lock held by the operator. A missing database
proves no reservations only in an owned private empty directory or one
containing only its empty, private, regular mutation lock. Residual WAL, SHM,
unknown contents and unreadable state refuse admission without repair.

Connected plans carry `udp` with an optional `next` allocation, `keep` active
row ID and `retire` old reservation. Allocations bind family, exact address,
host port, container port, exposure, client address and grant hash. The lowest
free covered port is selected unless the existing endpoint remains covered
or rollback supplies an exact endpoint. Stopped apps retain their claims.
A name without a live head cannot explain a namesake socket. Ownership also
requires the active row's incarnation, measured mapping and committed unit
hashes. Unknown observations refuse. IPv4 wildcard sockets cover IPv4;
IPv6 wildcard and `*` conservatively cover both families.

Raw snapshots require `udp_sockets` and `local_addresses` observations, and
each app requires `udp_publication`. UDP inventory uses bounded
`ss -H -lunpe`; local addresses use bounded `ip -j addr show`. The collector
attributes UDP only after proving one process's stable start time,
cgroup and repeated FD-to-UDP-inode identity. PID/FD or a process name without
`ino:` never proves ownership. The measured pasta publication must match the
unchanged owned unit and its exact plan marker, the live head's committed unit
hashes and immutable incarnation, and its single active reservation. Staged,
releasing, headless and earlier-incarnation claims cannot explain a socket.
`UsedPorts` remains the
conservative TCP/UDP numeric union used by HTTP admission. A socket that `ss`
prints as `host%device` keeps the device in `interface`, separate from its
address, so overlap checks still use the address and distinct devices stay
distinct. The host is `*`, IPv4 or bracketed IPv6; a zone inside the brackets
is not `ss` output and is unknown. A device-bound socket never proves app
ownership. Mapped IPv6 addresses become IPv4, and observed
multicast sockets remain visible. An unparsed UDP address makes UDP evidence
unknown without discarding numeric occupancy or TCP ownership facts. These
observation rules do not widen the stricter grant or publication addresses.
UDP admission never treats a TCP owner as proof for UDP. Offline UDP planning needs explicit
Brine state with `udp.incarnations` and `udp.reservations`; omission is unknown,
not an inferred empty reservation set. HTTP-only decision facts omit all UDP
measurements and state. UDP decision facts retain only overlapping candidates
and whether the grant's bind address is present, so unrelated socket churn
does not change freshness.

Control schema 34 records an immutable founding plan hash in each release
head, without allocating persistent app data. Updates retain it. A removed
head ends the incarnation; a later create founds another one. The migration
backfills existing heads from their current release's plan. UDP reservation
rows are retained, have immutable identity and unique live endpoints, permit
only the approved staged/active/releasing/released transitions, and do not
advance control generation. Planning reads them separately from snapshot
observations.

Apply prepares an exact operation-owned claim before staging the unit. A move
also marks the previous endpoint as releasing. The release transaction releases
the old row before activating the claim, or asserts the retained active row.
Stop keeps the active reservation. Start and restart require HTTP health and the
same local UDP proof. Stateless removal proves the endpoint absent before
atomically deleting the live head and releasing its claim.

Precommit UDP readiness binds genuine kernel/runtime observations to the
operation family's prepared claim, resolved incarnation, stored allocation and
newly rendered unit hash. It never activates a row early or turns an uncommitted
claim into status ownership. Every freshness comparison undoes only that
family's exact expected preparation and reservation-derived collector facts.
Foreign claims, actual units and real sockets remain in the comparison.

Compensation proves the previous publication ready and the replacement endpoint
absent before reverting reservations. A missing, foreign or unknown observation
keeps the operation in recovery with its claims intact. An interrupted SQLite
transaction is inspected before continuation. An identical preparation or
reversion is idempotent; released rows never become active again. A new claim
inserts a new row. Historical rollback restores the selected release's exact
endpoint under the current grant or conflicts without choosing another port.

Persistent removal remains a two-step workflow. First apply a reviewed release
that removes `[udp]`; this proves the endpoint absent and settles its claim.
Then use the existing archive retirement workflow. Retirement admission and
its final transaction refuse every staged, active or releasing UDP reservation.
Released history does not block retirement. This restriction does not block
ordinary SQLite deployments, writer-schema reads or safe archive abandonment,
and adds no data-deletion or UDP authority to the archive workflow.

These source contracts do not claim physical delivery on either architecture.
Brine changes no firewall, DNS, Tailscale, certificate or application protocol.

### Isolated UDP rendering and runtime parsing

The renderer binds `Desired.UDP` to `Plan.UDP.Next` and exactly one
`Quadlet.UDP` payload. The endpoint family, canonical bind address, host range,
container port, client address, exposure and canonical grant hash must agree.
The reconstructed spec includes the UDP declaration. Invalid or missing intent,
duplicate payloads and mismatched allocations refuse rendering.

The unit keeps its existing loopback TCP `PublishPort` line byte-for-byte and
adds one explicit `/udp` line. IPv6 bind addresses use brackets. No network
mode override, capabilities, host sockets or credentials are added. HTTP-only
units remain unchanged.

Live inspection requires the exact running container name and systemd unit
label, exactly one loopback TCP mapping and at most one canonical UDP mapping.
UDP requires observed `pasta` networking. Duplicate bindings, extra published
ports, unsupported protocols and invalid addresses refuse the observation.
Unbound image `EXPOSE` entries allocate no host port. Pinned unit parsing accepts
only the renderer's TCP and bracketed-IPv6 or IPv4 UDP grammar. TCP ownership
requires both mappings to match the measured runtime, not just the HTTP port.
Status ownership remains committed-only; operation-bound apply proofs use the newly rendered unit.
Any unsettled app or global mutation hides the committed UDP head from ordinary
reads. A `recovery_required` receipt never changes, so it counts as settled once
the deployment review gate accepts its successors and no other operation still
holds a staged or releasing UDP reservation. A terminal host-wide reconcile
hides nothing: the affected app operations carry its unresolved effects.
An accepted operation's freshness reads exempt only its own proved
deploy or resolution chain for that plan and app, so it sees the head it was
planned against. Foreign, concurrent and global mutations still hide it.

### Local UDP readiness and retained endpoints

Status and diagnosis share the same local evaluator. Ready requires the exact
publication, matching unit hashes, known unit activity, the bind address on the
host and exactly one owned UDP socket with no extra overlapping socket. HTTP
health remains separate, and overall app readiness requires both. Missing or
truncated observations never become ready. Duplicate sockets that cannot be
represented independently make socket evidence unknown, not a deduplicated proof.
A known inactive unit, unchanged committed units, measured publication absence
and no overlapping socket report stopped while retaining the active reservation.
Failed or transitional unit states alone do not prove stopped publication absence.
An empty container listing never overrides a successful inspect that reports a
running container, retained bindings or incomplete data. Listing-based absence
is considered only when inspect is unavailable; truncated inspect remains unknown.

The local states are `ready`, `not_ready`, `stopped` and `unknown`. Their closed
reasons are `mapping_missing`, `mapping_mismatch`, `network_mode_unsupported`,
`socket_missing`, `socket_foreign`, `bind_address_absent` and
`observation_unknown`. UDP status exposes the committed endpoint, incarnation,
reservation rows and unsettled owner. Release records retain their UDP allocation.
Absent UDP status fields are omitted for HTTP-only apps. Remote UDP is always
`unverified`; no readiness probe sends UDP or checks the application protocol.

Read-only historical discovery inspects at most 64 released reservation rows per
app, plus one overflow row. It validates immutable identities and never feeds
released rows into planning ownership. Removed heads and older incarnations
remain discoverable, including claims released before any release committed.
Inventory discovers those app identities even without units or retained secrets.
A never-committed app with only released claims still needs complete measured
runtime and historical endpoint absence or legitimate reuse evidence. Live
unsettled claims and incomplete history or socket evidence cannot prove absence.
An endpoint legitimately explained by a different current live reservation is
not an old app's unexplained remnant. Bind-address availability is a separate
readiness fact, not a reason to reattribute a current socket to history.
Inventory also refuses retired-runtime
absence when historical endpoint evidence is incomplete or unexplained.
A `brine-NAME` container, service or listener counts against app `NAME` unless it
belongs to a committed app that is itself called `brine-NAME` and has its own
marked unit. Only the container with both that app's container name and its
service label belongs to it; any other container with the label still counts.
Proving that a released UDP endpoint is absent uses the same container rule.
Diagnosis recommends only status, logs and operator inspection, never socket
cleanup or network-policy changes.

The arm64 Pi kernel `6.18.39+rpt-rpi-v8` lacks `CONFIG_INET_UDP_DIAG` and its
`udp_diag` module. Its actual `ss -H -lunpe` output includes UDP PID/FD but no
inode and therefore refuses local readiness. Existing mapping, HTTP and TCP
proofs are not affirmative UDP ownership. A diagnostic-capable arm64 setup,
amd64 ownership and real public or tailnet delivery remain physical prerequisites.
No module, kernel, package, taint or reboot change is part of these observations.

## App database environment

Apps need no Brine SDK. They use any standard-format SQLite build or driver
and open the container path Brine supplies. Each declared database receives:

| Variable | Value |
| --- | --- |
| `BRINE_DB_<NAME>_ENGINE` | `sqlite` |
| `BRINE_DB_<NAME>_PATH` | The declared mount path joined with the filename, such as `/data/app.db` |
| `BRINE_DB_<NAME>_ACCEPTS` | Accepted schema markers, sorted and comma-separated |

`<NAME>` is the database name upper-cased with `-` mapped to `_`. Database
names remain lower-case letters, digits and hyphens under the existing grammar;
duplicate names and mapped-name collisions are refused. The spec reserves every
`BRINE_` name in both `[environment]` and `[secrets]`, even without databases.
App environment files are not supported and the generated app unit never reads
one. The image's defaults are superseded by explicit container environment
settings. Read-only means Brine-owned deployment input, not an OS restriction
on a process changing its own environment.

The values derive from normalized database declarations and compatibility sets.
Both sources and generated values are canonical desired-hash material; changing the name, mount
path, filename or accepted markers changes the desired hash. Generated values
appear in the plan's `database_environment` field and in JSON and human plan
presentations, including conflict and no-op deployment plans. Ordinary user
environment values remain redacted. Quadlet renders the generated variables as
explicit, escaped `Environment` assignments. Missing schema compatibility still
refuses deployment at admission; these settings do not initialize or migrate a
database and do not weaken D11/D12 startup checks.

Local spec, policy, plan, presentation and Quadlet tests establish this contract.
The SQLite fixture now requires `BRINE_DB_MAIN_PATH`. Container environment and
SQLite behavior on physical hardware remain unverified; no hardware drill has run.

## Command surface

### Local validation and offline planning

`validate` and `plan --offline` read only local regular files. Neither performs network, SSH, subprocess, runtime, proxy or control-database operations. Both require exactly one app path and a nonempty explicit `--policy`. Specs and policies are bounded to 1 MiB each; snapshots and committed-state files to 16 MiB each. Invalid arguments, unreadable inputs, malformed snapshots and malformed committed state return `invalid_usage` with exit 2. A refused spec returns `spec_invalid` with exit 2 and the field it names. Policy decode or enforcement refusals return `policy_refused` with exit 4. Diagnostics never echo input values or paths.

`validate` human output summarizes the normalized name, digest-pinned image (or `[build]` repository, context and Dockerfile), domains, container port, policy version and environment/secret counts. Its machine `data` is the normalized desired configuration, with `environment` replaced by a sorted array of names, never literal values. Health/resource defaults, policy hash/version, app port range and secret references remain visible. For a `[build]` spec, `validate` checks the `[build]` fields and verifies `build.repository` against `allowed_registries` offline without invoking Git, Podman or a host; `data.build` carries the normalized build config and `image` is omitted.

### Client build mode

`brine.toml` may declare a client-only `[build]` table instead of `image`. `image` and `[build]` are mutually exclusive; omitting both is invalid. The host parser (`spec.Parse`) strictly rejects `[build]` as an unknown field.

`[build]` accepts three exact keys: `repository` (required lowercase OCI registry and repository without tag, digest, scheme or credentials), `context` (optional clean relative path inside the `brine.toml` directory, default `.`) and `dockerfile` (optional clean relative file path inside the `brine.toml` directory, default `Dockerfile`). Unknown keys, `..` traversal, absolute paths and control characters are refused with `spec_invalid`.

When `brine deploy` reads a `[build]` spec, it probes the host build source first and refuses a mismatched host with `host_version_mismatch` and the `brine upgrade` command before checking Git or running Podman. It then reads the host architecture from `inventory` (`amd64` or `arm64`, mapped to `linux/amd64` or `linux/arm64`), resolves symlinks on the Git root, `context` and `dockerfile`, verifies `context` and `dockerfile` live inside the Git repository with no uncommitted, staged or untracked changes under those paths (`build_context_dirty`, exit 2), and checks a private `0600` client build cache under `<configDir>/builds/` keyed by `(target, app, git SHA, platform, repository, git-root-relative context, git-root-relative dockerfile)`.

Publishing a new image to a registry is an external side effect. On a cache miss without `--yes`, machine modes, `--no-input` and non-terminals refuse with `input_required` (exit 2) before invoking Podman, and an interactive terminal requires explicit `yes` confirmation before building and pushing. With `--yes` (or interactive approval), Brine exports the committed `HEAD` snapshot of the build inputs with `git archive` into a fresh private temporary directory (excluding Git-ignored files), runs `podman build --platform linux/<arch> --iidfile <tmp> -f <dockerfile> <context>` against that exported snapshot, validates the immutable image ID, runs `podman push --digestfile <tmp> <imageID> docker://<repository>:<git-sha>` using the local Podman login, validates the `sha256:` digest, removes all temporary export, image-ID and digest files on all paths, and saves the build record atomically. On a cache hit for the same commit, Git-root-relative inputs, platform and target, Brine skips `git archive`, `podman build` and `podman push`, reuses the pinned digest directly, and allows `--no-input` / `--json` preview without `--yes`. Git-ignored files never enter the build context and never invalidate a cache hit.

Brine rewrites the TOML in memory (removing `[build]` and setting `image = "<repository>@sha256:<hex>"`) without modifying `brine.toml` on disk, resolves `[[files]]` and database `schema` files against the original `brine.toml` path, and feeds the wire spec into the deploy engine. A rerun on the same commit reuses the cached digest and hits the deploy engine's existing no-op path. When a deploy commits, `brine deploy` prints the operation ID, pinned image digest and routed HTTPS health status (already verified by the host before commit) in both human and JSON (`data.outcome`) output.

`plan` without `--target` or enabled `--offline` refuses with `offline_required` and exit 2 before reading files. `plan --target NAME` uses connected planning on an enrolled host; the remaining details in this section describe offline previews. A supplied snapshot is never treated as a connected host. The image digest comes from the validated app; an installed app's matching digest retains its observed platform. Otherwise Linux and the snapshot architecture are explicit offline assumptions, not verified registry metadata. No manifest is fetched. The selected platform manifest observation is always `unknown`, even when an installed app supplies the platform.

`--state` reads the separate `plan.BrineState` JSON schema, including every normalized previous release input. Its decoder rejects unknown, missing, duplicate, case-aliased and null fields, as well as trailing JSON. Without `--state`, an affirmatively empty, generation-zero snapshot permits an empty bound state for a fresh-host preview. Other snapshots receive unbound empty state and produce a conflict; the CLI never invents installed release history from the new desired app. Use the example committed-state file for the installed-app no-op case.

Create, update, no-op and conflict are all successful read-only planning results, with exit 0 and `ok: true`. A conflict has `data.kind: "conflict"` and diagnostics, not executable changes. This distinguishes a completed analysis that found obstacles from a failed invocation or the category-5 refusal to reuse corrupt stored evidence. Callers must inspect `kind`, not infer deployment readiness from exit 0.

Machine plan `data` is exactly `planview.JSON`'s redacted projection, including its hash and diff, never the `planfile.Offline` envelope or retained literal environment values. `--out` does not change that projection. Human output prominently begins with `OFFLINE PLAN — NOT APPLYABLE`, renders the planview diff, and prints the complete plan hash plus a quoted file path when written.

Only `plan --offline --out <existing directory>` persists anything. It writes one private, hash-named offline plan through `planfile.Write`, without creating a directory or control database. Temporary files used for atomic publication are removed. Creation time and tool version remain outside the fingerprint. Sequential retries verify and reuse an existing hash-named, regular 0600 file without rewriting its original metadata; malformed, tampered, non-private or nonregular existing evidence refuses with `conflict` and exit 5. Other output I/O failures use exit 1. The file retains literal settings for fingerprint verification and is not a log or safe public presentation. It never grants apply authority.

## Machine modes

`--json` emits exactly one newline-terminated JSON object on stdout for each invocation, including command and flag errors. Stdout must be writable for this guarantee. Human help requested with a machine flag is returned as a string in `data.help`. Without a machine flag, commands retain human output.

`--jsonl` emits one compact JSON envelope per line. One-shot commands other than `logs` and app `status` emit exactly one line containing the final result, identical to `--json`. `logs` emits one `log` envelope per entry, then a `complete` invocation result (including an empty tail). Future streaming commands may emit progress envelopes followed by one final invocation result. Every line uses the version 1 envelope below, with event payloads inside `data`; there is no surrounding array, pretty printing, blank line or unstructured status text. This foundation defines framing, not future event names or payload schemas. A final accepted result does not mean the background operation has finished.

`--json` and `--jsonl` together are a usage error with exit 2 and one `invalid_usage` JSON envelope on stdout, even when help is requested. An explicit `--json=false` or `--jsonl=false` disables that flag; the last value of each flag wins. Flags after `--` are positional arguments. Malformed machine-flag values still get an error envelope, even when a later false value disables that flag. Machine flags are recognized before parsing so an earlier unknown flag cannot suppress the envelope.

`__complete` and `__completeNoDesc` use Cobra's shell-completion protocol. Their arguments describe another command line, so machine flags inside that command line do not change the protocol response.

`--no-input` forbids all prompts. JSON and JSONL also forbid prompts without requiring `--no-input`. Read-only commands that need no input still succeed. Commands must route every prompt through `internal/cli.RequestInput`, which checks the flags and injected input/output streams before running the prompt callback. If input is needed but forbidden, or either stream is not a terminal, it returns typed `input_required` with exit 2 before printing or reading anything. Callers must supply explicit arguments instead; no automatic answer or authorization is implied. Allowed prompt callbacks receive the injected context, stdin and stderr. The helper checks cancellation before asking. `deploy` uses this guard for its explicit combined-review confirmation.

Terminal detection uses the injected stream's `Fd()` when available, never an unrelated process stdout. Streams without a terminal file descriptor are nonterminals. Human stdout contains no ANSI sequences when redirected, even if `CLICOLOR_FORCE` is set. A nonempty `NO_COLOR` also removes styling from human command output. Styled human renderers use `internal/cli.humanTheme` to derive their theme from the injected stdout terminal and `NO_COLOR`, instead of emitting styles for redirected output. The plain-output writer is a defensive backstop. It keeps escape-parser state across writes so split escape sequences cannot leak, and preserves text bytes even when UTF-8 is invalid or truncated. It drops standalone C0 and C1 terminal controls except LF, CR and TAB, including vertical tab and form feed; it is not a lossless control-character filter. JSON and JSONL never include ANSI styling, spinners or prompts, on terminals or pipes. Safe diagnostics go to stderr and never include raw subprocess output or argument values.

`tui` refuses enabled `--json`, `--jsonl` and `--no-input` with `tui_interactive` and exit 2. An invalid `--target` name or a `--config-dir` with control characters is `invalid_usage`, exit 2, checked before the terminal. It also refuses nonterminal output or input with `tui_terminal_required` and exit 2 before starting its runner or reading any target file. With `--target`, an unreadable or mismatched target file is `transport_invalid_target` before the runner starts, except that `--spec` validates its local input before loading the target pin during planning. The existing process-input fallback remains allowed when stdout is a terminal, the process's own stdin is redirected, and a controlling terminal is available; the runner opens that terminal itself and closes it on exit, and never closes a stream it was given. Explicitly injected nonterminal input never falls back to a host device. `NO_COLOR` removes TUI text styling, not the cursor-control sequences needed for interaction. Requesting help does not start the TUI.

The exported TUI runner accepts explicit inputs only when they provide read/write/close file capabilities, a descriptor and a name, which the pinned input adapter needs to interrupt a blocked read. Unsupported borrowed readers are refused before starting the program and are never closed. Descriptor-bearing wrappers retain raw mode and terminal-size detection. See the [agent workflow guide](guides/agents.md) for noninteractive automation.

The TUI lists enrolled target names without opening their private files, then reads app status and bounded, redacted logs through the same client helpers as machine commands. It plans restart, stop, start and rollback to the previous known-good release. The review shows the exact returned plan, lifecycle or rollback details, value-free configuration differences and conflicts. A lifecycle response must match the requested action in both machine and TUI callers. Conflict and no-op plans cannot apply. Applying requires `a` followed by `y`, and the complete confirmation must fit before `y` is enabled. Configuration edits, secret edits, removal and init remain outside the TUI.

`tui --spec FILE` starts connected planning and review of a bounded stateless HTTP app spec, including on an empty host. `--operation ID` starts the existing cursor observer without requiring a committed app. These entries are mutually exclusive. Empty flags, malformed IDs, control characters and positional arguments refuse with `invalid_usage` before terminal or target access. An absent target still opens the picker, even with a single enrolled target. Selecting a target opens the requested entry, not an unrelated app read.

The release adapter reads the bounded source once per plan. It parses syntactic declarations and refuses databases and UDP before artifact reads, target-pin loading or host calls. Fixed guidance directs these specs to `deploy`. Full CLI `plan` and `deploy` keep their existing artifact resolution and workflows. The release review retains the exact connected plan and an input-derived summary of image, container port, domains, health and sorted environment key names, including fields unchanged by an update. It owns the summary slices and retains no raw spec, environment values or artifact bytes. Before issue, `r` explicitly reads the source again. After issue, navigation and recovery never substitute changed file contents into the retained review.

Before issuing apply, the session retains the original target and config selection, app, exact plan, once-generated idempotency key and request identity separately from navigation. Browsing and refresh cancel only read requests. Late acceptance and every possibly post-issue acceptance error retain that original record. `u` opens it, and explicit `a`, `y` recovery reuses the same plan and key without re-planning. Until the accepted operation is validated terminal on its original selection with its history drained, no new plan or mutation can replace the record. Read-only browsing remains available. Quitting, EOF, read/write failure and short write attempt original-context recovery guidance on stderr after terminal cleanup. An undrained terminal page retains the issued identity and an observation command. A direct operation entry binds its operation ID, app, plan ID, kind and original selection on the first valid page. Later pages with crossed identity refuse before replacing events, cursor or app scope. Kinds with empty app or plan fields remain valid. Issued release observations additionally require the expected deploy kind, app and plan. Nothing cancels, relaunches or automatically repeats host work.

Errors show only the stable code and catalog message. EOF, terminal read errors, output write errors and short writes end the session as `internal_error`, exit 1. Signals and context cancellation stay `interrupted`, exit 130. Existing plan freshness, authorization and detached operation execution are unchanged.

From an app's last operation, `t` or Enter opens read-only operation observation through the shared strict `operation` page reader. It drains full 128-event pages immediately, then polls once per second while the screen is active. Transport failures wait 2 and 4 seconds between reads, then pause after the third failure. Other read errors pause immediately. `r` resumes at the retained cursor. `launch_unknown` is nonterminal uncertainty: after draining pages, observation pauses with manual refresh and quoted `reconcile --dry-run` guidance, never automatic reconciliation or relaunch. The view retains at most 1024 events and reports older events it discarded; incomplete history never establishes automatic recovery eligibility. App-list and issued-plan observations refresh app status once after terminal history is drained. Direct `--operation` entry does not require that app read. Leaving the screen or quitting cancels only the client read, never the host job; stale pages and ticks cannot change another view or target. After terminal restoration, an unsettled observation prints its operation ID and copyable status and TUI-resume commands on stderr, with its cursor and original target/config selection. A full terminal page followed by a failed or interrupted continuation retains this guidance until history is drained. It describes incomplete history, not a still-running terminal job. Launch uncertainty retains its explicit diagnostic guidance on exit. App details and operation history can be scrolled with the arrow keys. These views do not establish full Phase 05 deployment parity or diagnosis acceptance.

The response envelope is version 1. All five fields are always present:

| Field | Type | Meaning |
| --- | --- | --- |
| `schema_version` | integer | Always `1` for this contract. |
| `command` | string | Canonical command path, such as `brine version`. Unknown commands use `brine`, never the unrecognized argument. |
| `ok` | boolean | `true` for success or an accepted operation, `false` for failure. |
| `data` | command-specific JSON value or null | Success payload. Always `null` on failure. |
| `error` | object or null | Always `null` on success. On failure, contains exactly `code`, `message`, and `retryable`. |

Error `code` is a stable string from the table below. `message` is a fixed safe string selected by that code, not a formatted underlying error. `retryable` is a boolean. A retryable conflict requires fresh state and a new plan or a released lock. It does not authorize blindly retrying an irreversible operation with an unknown outcome.

Example version response:

~~~json
{"schema_version":1,"command":"brine version","ok":true,"data":{"version":"0.1.77","source":"0.1.77+0123456789abcdef0123456789abcdef01234567","revision":"0123456789abcdef0123456789abcdef01234567","modified":false},"error":null}
~~~

`version` is `cli.Version`. `source` is the version, `+` and the Git revision Go stamped at build time, and is the identity client and host compare. It is `null` when the build has no revision (`revision: null` or `""`) or came from a modified tree (`modified: true`); such a build claims no source.

Example usage failure:

~~~json
{"schema_version":1,"command":"brine","ok":false,"data":null,"error":{"code":"invalid_usage","message":"Invalid command or arguments. Use --help for usage.","retryable":false}}
~~~

A refused `brine.toml` returns `spec_invalid` with `error.details`: the spec `field` path, a stable `reason` code such as `spec.required` or `spec.invalid_type`, and a fixed `problem` naming the expected shape. The parser owns all three strings; spec values and unknown field names never appear in them. Human output prints the same three values on stderr. Other unreadable inputs, such as a missing file, stay `invalid_usage`.

~~~json
{"schema_version":1,"command":"brine plan","ok":false,"data":null,"error":{"code":"spec_invalid","message":"The app spec is invalid; error.details names the field and the problem.","retryable":false,"details":{"field":"domains","reason":"spec.required","problem":"required array of ASCII DNS domain strings is missing"}}}
~~~

A response that accepts a background operation says **accepted**, not **deployed**. Ctrl-C disconnects the observer, not the server-side operation.

### Local client doctor

`brine doctor` without `--target` checks the **local client machine only**. That local form never connects to a target, changes files, installs software, or checks remote host readiness. Host inventory and readiness belong to the connected commands. Per D1, Podman, systemd, Caddy, Litestream, and Tailscale are not local client requirements.

The local client requires `ssh`, the system OpenSSH executable used for transport. `git` is optional for working with app source repositories. Missing or failed optional tools do not fail doctor. A missing required tool or a failed required version probe returns `dependency_missing` and exit 3. This identifies a missing or unverified dependency, not a minimum supported version policy.

A successful response has `data.scope = "local_client"`, `data.remote_host_readiness = false`, `data.platform` with the client OS, and an ordered `data.checks` array. The envelope carries `schema_version`; the payload does not repeat it. Paths and raw subprocess output are omitted.

Each check always includes these fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `name` | string | `ssh` or `git`, in that order. |
| `required` | boolean | `true` for `ssh`; `false` for optional `git`. |
| `available` | boolean | Whether PATH lookup found an executable, independent of probe success. |
| `version` | string | Parsed version, or an empty string if the probe failed. |
| `reason` | string | Empty on success; otherwise `not_found`, `timeout`, `unparseable`, or `exit_error`. |

Version probes use separate executable and argument values: `ssh -V` and `git --version`. Each has a two-second timeout and captures at most 4096 combined stdout and stderr bytes. Only a recognized version token is rendered. OpenSSH writes its version to stderr; stderr is captured rather than passed through.

On Unix, each probe starts in its own process group. Cancellation or deadline expiry kills the group, including descendants that remain in it. Pipe draining remains bounded to 100 milliseconds. Non-Unix platforms retain immediate-process cancellation; descendant termination is not guaranteed there. Process groups are cleanup, not a sandbox: a program can deliberately leave its group.

Probes use a fresh account-derived environment with fixed `/usr/bin:/bin` child PATH and no inherited runtime, configuration or loader overrides. Doctor still trusts the executable selected by its client PATH lookup; absolute executable paths are not an authorization boundary. Raw output stays private. All local runner entry points share this environment policy and process-group cancellation; host probes get account-derived user-bus variables and an accessible account-home working directory.

Human output identifies the local scope and shows each tool's requirement and version or failure reason. Failure JSON follows the shared envelope contract and carries `data: null`, `command: "brine doctor"`, and the fixed safe dependency error. It therefore contains no local report or per-tool detail. Partial results on failure, explicit local-scope fields on failures, and a safe message naming the missing tool require a later versioned contract extension.

## Error codes and exit categories

| Code | Exit | Retryable | Safe message |
| --- | --- | --- | --- |
| `logs_ownership_refused` | 4 | false | Logs are readable only for an observed Brine-owned app unit. |
| `logs_truncated` | 1 | false | The log output was truncated; request a smaller tail. |
| `logs_limit_exceeded` | 1 | false | The log response exceeds its bounded tail or byte limit; request a smaller tail. |
| `logs_invalid_journal` | 1 | false | The journal response is malformed. |
| `logs_inventory_failed` | 1 | false | Log collection failed while checking app ownership in host inventory. |
| `logs_inventory_timeout` | 1 | false | Log collection timed out while checking app ownership in host inventory. |
| `logs_journal_failed` | 1 | false | Log collection failed while running journalctl as the enrolled runner; inspect its journal access and command exit. |
| `logs_journal_timeout` | 1 | false | Log collection timed out while running journalctl as the enrolled runner. |
| `logs_journal_unavailable` | 3 | false | Unit journal logs require journalctl and readable journals. Use app logs for container output; ask the operator to inspect unit logs without widening deploy credentials. |
| `logs_container_failed` | 1 | false | Log collection failed while inspecting or reading the owned app container with Podman. |
| `logs_container_timeout` | 1 | false | Log collection timed out while inspecting or reading the owned app container with Podman. |
| `logs_container_unavailable` | 3 | false | App logs require Podman and the managed k8s-file log driver; inspect the app unit and container configuration. |
| `logs_invalid_container` | 1 | false | The container log response is malformed. |
| `persistent_archive_required` | 4 | false | Removal refused. The archive workflow requires supported SQLite bindings. |
| `removal_preparation_required` | 5 | false | Removal needs a current SQLite preparation for every written database. Run brine restore prepare, or inspect and resolve the existing preparation, then plan removal again. |
| `host_recovery_pending` | 5 | false | Another app or a host-wide operation needs recovery, so nothing changed. Run brine reconcile. After it succeeds, retry with a new idempotency key: apply the plan, or a fresh plan if it is stale; for a resolution, resolve the original source operation. |
| `udp_withdrawal_required` | 5 | false | Apply a reviewed release without UDP before preparing or removing this app. |
| `archive_multi_epoch_unsupported` | 4 | false | SQLite removal does not support multiple replica epochs. |
| `removal_bounds_required` | 4 | false | SQLite removal requires explicit sqlite_archive_removal policy bounds. |
| `plan_stale` | 5 | false | The removal plan expired. Prepare again if needed and review a new removal plan. |
| `continue_unavailable` | 6 | false | This archive preparation cannot continue. Inspect it and use brine archive sqlite resolve with --abandon when safe. |
| `app_not_found` | 2 | false | The app has no committed Brine release. |
| `release_not_found` | 2 | false | The rollback release is not known for this app. |
| `rollback_no_op` | 5 | false | The rollback target is already current or requires no changes. |
| `internal_error` | 1 | false | The operation failed. |
| `invalid_usage` | 2 | false | Invalid command or arguments. Use --help for usage. |
| `spec_invalid` | 2 | false | The app spec is invalid; error.details names the field and the problem. |
| `dependency_missing` | 3 | false | A required dependency is missing or incompatible. |
| `policy_refused` | 4 | false | The operation was refused by policy. |
| `restore_test_failed` | 1 | false | The isolated restore test failed; error.details names the check and its reason. |
| `policy_registry_denied` | 4 | false | The image registry or repository is not allowed by operator policy. |
| `registry_credentials_required` | 3 | false | The image registry refused anonymous access or the stored login. Store a login with brine registry-login, then plan again. |
| `backup_admission_refresh_required` | 4 | false | Backup credential delivery refused: the operator policy changed. An explicit approved admission refresh is required before continuing. |
| `conflict` | 5 | true | The plan is stale or another operation holds the lock. |
| `recovery_required` | 6 | false | Manual recovery is required before continuing. |
| `deploy_step_failed` | 1 | false | A preparation or release step ended failed or rolled back. Inspect its operation, fix the cause, then run the same deploy again. |
| `interrupted` | 130 | false | The client was interrupted. |
| `tui_interactive` | 2 | false | tui is interactive; remove --json, --jsonl and --no-input |
| `tui_terminal_required` | 2 | false | tui requires terminal input and output. |
| `offline_required` | 2 | false | Choose --target NAME for connected planning, or use --offline with --snapshot and --policy. |
| `input_required` | 2 | false | Interactive input is required; supply explicit arguments or use an interactive terminal. |
| `dispatch_invalid_request` | 2 | false | The dispatcher request is invalid. |
| `dispatch_unsupported_schema` | 3 | false | The dispatcher protocol version is incompatible. |
| `dispatch_operation_refused` | 4 | false | The dispatcher operation is not allowed. |
| `dispatch_root_refused` | 4 | false | The host dispatcher cannot run as root. |
| `transport_invalid_target` | 2 | false | The SSH target configuration is invalid. |
| `transport_failure` | 1 | false | The SSH transport failed; reconcile before retrying any mutation. |
| `transport_invalid_response` | 1 | false | The SSH dispatcher response is invalid. |
| `host_version_mismatch` | 3 | false | This client and the host run different Brine builds, so nothing ran. error.details names both builds and the brine upgrade command that installs this client's build on the host; or install the host's build here. |
| `upgrade_refused` | 5 | false | The host upgrade changed nothing and reopened admission. error.details names the step and any unsettled operations with their reconcile commands; settle them, then run brine upgrade again. |
| `upgrade_rolled_back` | 6 | false | The host upgrade failed at the step in error.details and restored the previous binary and control store. Admission is open again; fix the cause, then run brine upgrade again. |
| `upgrade_unverified` | 6 | false | The host upgrade committed, but the step in error.details failed afterwards. Do not roll back: deploys may already use the new store. Run brine upgrade again to finish, then brine diagnose. |
| `enrollment_refused` | 4 | false | Enrollment refused by host inventory; error.details names each refused host fact. |
| `build_context_dirty` | 2 | false | The [build] context or Dockerfile is not in a clean Git repository. Commit or clean uncommitted changes under the build inputs, then deploy again. |
| `build_failed` | 1 | false | Building or pushing the container image with Podman failed. Check the Dockerfile, local Podman login and network, then deploy again. |

| Exit | Category |
| --- | --- |
| 0 | Success or accepted operation. |
| 1 | Internal or operational failure, including unclassified errors and stdout write failures. |
| 2 | Validation or usage error, including unknown commands, unknown flags, unexpected arguments, and TUI machine-flag refusal. |
| 3 | Incompatible or missing required dependency. |
| 4 | Refused by policy. |
| 5 | Stale plan or lock conflict. |
| 6 | Manual recovery required. |
| 130 | Interrupted client, including context cancellation and SIGINT. |

The domain error model lives in `internal/result` and has no Cobra or Charm dependency. Error causes remain available for internal inspection but are never rendered. Wrapped context cancellation takes priority over other categories. `internal/cli.Execute` owns the complete invocation response, including Cobra failures. `NewRootCommand` constructs a command tree for embedded use but does not own final error presentation. `main` maps the returned error to the exit status.

## Bounded app logs

`brine logs APP --target NAME --tail N [--since RFC3339]` reads the enrolled target configuration from the same client directory as `enroll`. `--config-dir` overrides that directory. Tail defaults to 100 and must be between 1 and 1000. `--since` accepts only an RFC3339 timestamp with fixed-width date/time fields, a dot for fractional seconds (up to nanosecond precision), and timezone hours/minutes in range. The runner parses it with `time.RFC3339` and passes normalized UTC to Podman as a separate argument. Journal expressions, paths and extra options are refused.

The read-only dispatcher operation is `logs`, with exact-case `args` fields `app`, `tail` and optional `since`. The runner checks inventory before reading logs. Apps with unknown ownership, no matching container unit or ambiguous matching units return `logs_ownership_refused`. Only the inventory-recorded `<app>.container` or Brine-prefixed `brine-<app>.container` is accepted. The service and `systemd-<unit-base>` container names are derived internally; requests cannot supply either name or a log path. A bounded `podman --remote=false inspect --type container --format <fixed-template> <derived-container>` returns only the immutable container ID, name, `PODMAN_SYSTEMD_UNIT` label and log-driver type. Invalid IDs, name or label mismatches refuse before reading any messages. Reading uses the verified immutable ID so replacing a container name between inspection and reading cannot select a different container. The driver must be `k8s-file`; no journal-driver fallback or global journal access is granted.

Every rendered app Quadlet sets `LogDriver=k8s-file` and `LogOpt=max-size=10485760` (10 MiB). Rootless Podman chooses its own per-container log path under the runner's container storage, and conmon creates the private file with mode 0600. The size option discards the previous file and starts a new file at the limit; it is not an archive or multi-file retention policy. Small record/header overhead and the writer's chunk size are not a hard filesystem quota. These are container-lifetime logs and disappear when Podman removes the container. Brine sets no host-wide Podman default, journal storage setting, journal-group membership or external log path.

The runner executes typed arguments equivalent to `podman --remote=false logs --timestamps --tail <tail> [--since <UTC>] <verified-container-id>`, without follow mode. A ten-second deadline covers inventory, container inspection and reading together. It does not switch users, mutate state or invoke a shell. Both stdout and stderr are app log streams on successful Podman completion. The shared executor captures at most 256 KiB per stream; their combined raw bytes and the serialized sanitized array must each fit 128 KiB. Extra records, byte overflow and capture truncation fail closed without partial logs. Truncation returns `logs_truncated`; malformed timestamped container output returns `logs_invalid_container`. No raw failure output, inspection metadata or underlying error text is presented.

The host response and client `--json` result contain an array of `{timestamp, priority, message}`. Podman 5.4's [timestamped log serialization](https://github.com/containers/podman/blob/v5.4.2/libpod/logs/log.go) is parsed as a leading RFC3339 timestamp, one separating space and the remaining message. Empty messages and a final unterminated partial line are supported. Podman's embedded timestamp prefixes on partial chunks remain part of the rendered message. Both streams are merged by timestamp, with stable stdout-before-stderr ordering for equal timestamps. Timestamps are normalized to UTC RFC3339 with available nanoseconds. Container stdout maps to priority 6 and stderr to 3; these values describe the stream, not an application-supplied syslog severity. An empty tail is `[]`. Human output renders one timestamped line per entry and escapes embedded newlines. ANSI escapes and control characters are stripped from messages before presentation.

Inventory failures and deadlines retain `logs_inventory_failed` and `logs_inventory_timeout`. Container inspection/read failures return `logs_container_failed`; deadlines return `logs_container_timeout`. A missing Podman executable or unsupported log driver returns `logs_container_unavailable`, with a fixed instruction to inspect the app unit and container configuration. Cancellation still returns `interrupted`.

Unit lifecycle logs remain a separate, ownership-checked journal source in diagnostic `unit_logs` facts. The runner executes `journalctl --user -u <derived-unit> -n <tail> -o json --no-pager --all`. Readable persistent split journals are supported. Journal execution failures and deadlines retain `logs_journal_failed` and `logs_journal_timeout`; malformed records retain `logs_invalid_journal`. A missing journalctl executable, or exit 1 with the observed fixed stderr `No journal files were opened due to insufficient permissions.`, returns `logs_journal_unavailable`. The fixed message directs the operator to inspect unit logs without widening deploy credentials. A volatile or non-split journal can be unavailable while app `logs` remain readable; failure of one source does not replace or discard the other source's result. Diagnostic facts preserve returned collection codes; a probe that expires before its reader answers remains `probe_timeout`.

`--jsonl` uses version 1 envelopes with `command: "brine logs"`. Each entry has `data: {"event":"log","line":{...}}`. The final result has `data: {"event":"complete","count":N}`. There are N entry lines plus one final invocation-result line, including one completion line for an empty tail. Validation or operational failure produces one failure envelope and no partial entry stream. The client buffers this bounded response before publishing it; this is not a live follow stream.

Redaction is **best-effort**, not a promise that unknown secret values can be identified. Brine never retrieves plaintext Podman secret values to build a redaction list. Quoted values are matched with escape awareness, including escaped quotes and backslashes. Patterns cover secret-looking assignment/JSON keys, bearer credentials, URL passwords, token-like strings of at least 32 characters, and private-key blocks (including blocks spanning returned entries). The client validates and sanitizes structured messages again. False positives are intentional. Arbitrary prose secrets, unusual encodings, or private-key tails whose opening marker is outside the requested window may evade these patterns. Applications must not log secrets.

The scrubbed Debian 13 volatile-journal fixture records the actual exit 1 and permission-denial stderr. Failing-first tests reproduce the app-log failure with that fixture, then prove Podman app logs remain available independently of unreadable journals. Podman output fixtures follow the pinned 5.4 serialization and are synthetic, not captured deployed-app logs. The older Debian journal JSON fixture is a scrubbed system journal record because the operator's initial user-unit queries had no entries. These fixtures and generator goldens do not replace post-merge verification of a deployed app, runtime file-size enforcement or restricted dispatcher access on the device.

## App status and rollback planning

These endpoints use trusted `HostApps` dependencies, like the existing detached-job endpoints. The production host composition supplies the target store, inventory and policy; missing dependencies still fail closed. Tests cover the service, SQLite store and dispatcher/client chain with fixtures. They do not claim a real deployment or rollback on a host.

`brine status [APP] --target NAME` reads committed Brine apps. Omitting APP returns all committed apps, sorted by name. An empty host returns `{"apps":[]}`. An explicit app without a committed release returns `app_not_found`. The existing root `status` command still accepts `--operation ID`; that mode cannot also take APP. `--after-cursor` requires operation mode. Both modes use the same pinned target configuration and optional `--config-dir`.

The read-only dispatcher operation is `status`, with exactly `args: {"app":""}` for all apps or a validated app name. Its `data` has an `apps` array. Each record contains `app`, `current`, nullable `previous`, nullable `last_operation`, `health` and `drift`. Releases expose `id`, `plan_id`, full `image_digest`, `port` and `domains`. Human output abbreviates image digests to 12 hex digits. The last operation includes failed and unfinished attempts and uses the existing safe operation record, without requester or idempotency key. No literal environment values, secret values, Podman secret IDs or artifact contents appear.

Inventory optionally records `unit_active` for each app. It is a boolean observation from a bounded `systemctl --user show <derived-owned-service> --property=ActiveState --value` call. Old snapshots may omit it; unknown or unavailable measurements remain unknown. The planner excludes this volatile observation from decision facts, so changing service activity does not change a plan hash.

Health contains `unit_active` and `direct`. Direct health is `healthy`, `unhealthy` or `not_checked`. Status makes at most three direct probes, each with a 500 ms deadline, only for active apps with a matching measured committed port and no affirmative artifact drift. It skips probes when less than 500 ms remains in the request context. Each GET uses the committed health path on the fixed loopback listener, without proxies, credentials, redirect following or body reads. A failed attempt is unhealthy, not unchecked. Additional apps and unverified listeners are not checked. This is a current observation, not a deployment commit or routed-health proof.

Drift has `state` equal to `in_sync`, `drifted` or `unknown`, plus sorted differing `fields`. It compares app presence, image/platform, allocated port, Quadlet hashes, required immutable secret bindings, selected Caddy file hash and live served domains against the committed release. Retained extra secret versions are not drift. Domain comparisons use only live routes affirmatively attributed to this app; routes belonging to other apps or lacking app attribution never become this app's domain differences. Without an attributed route measurement, domain drift stays unknown and does not alone suppress a health probe. An affirmatively absent managed Caddy configuration or missing committed file is a `caddy` difference, meaning the managed route is missing, while an unobservable configuration remains unknown. Unknown measurements never claim equality; affirmative differences still report drift when other facts are unknown. Status saves no plans and changes no operation or release state.

App `--json` emits one report envelope. App `--jsonl` emits one `data: {"event":"app","app":<record>}` envelope per app, then `data: {"event":"complete","count":N}`. An empty host emits only completion. Operation status retains its single-envelope JSONL contract. Host responses stay bounded single JSON objects; JSONL is client presentation, not a host stream.

`brine rollback APP [--release RELEASE_ID] --target NAME` returns a plan, never an implicit apply. Dispatcher args are exactly `app` and `release_id`; an empty release ID selects the previous known-good release. Explicit IDs are looked up within the named app's immutable history. An unknown release returns `release_not_found`; the current release or a computed no-op returns `rollback_no_op`. Neither refusal writes a plan.

The service loads the selected release's exact desired input through `LoadPlan(release.PlanID)`, applies the current operator policy to it, collects live inventory and current `BrineState`, runs the normal planner with the selected release's image metadata, and saves the resulting plan through `SavePlan`. Every setting the release recorded stays as recorded. A release that the current policy no longer allows is refused before a plan is saved, with `policy_registry_denied` for its image registry or repository and `policy_refused` for anything else. A recorded UDP endpoint outside the current grant is saved as a `udp_denied` conflict instead. Ownership, drift and port selection remain the normal planner's rules. Secret binding does not pick the newest retained version: the plan binds exactly the immutable versions, by environment, reference, version name and Podman ID, that the selected release recorded, and marks itself `secret_exact`. A recorded version that is no longer retained, or is observed under another ID, leaves that secret unbound and the plan is a `secret_missing` conflict; no other version substitutes. Admission, apply and recovery rebuild the plan from fresh inventory with the same recorded versions, so retained newer versions do not make it stale. Applying still requires `brine apply PLAN_ID`, including freshness and current operator-policy checks under the host lock. The response has `plan_id`, `release_id`, `compatibility`, `kind`, the usual old-to-new `diff`, and `conflicts`. Both JSON and JSONL emit one envelope. A conflict is a completed planning result with no executable changes, not permission to apply.

Compatibility is `stateless_compatible` only when both exact desired inputs have the frozen v1 stateless shape and schema version 1, matching the executor's rule. The Go conversion deliberately stops compiling if `policy.Desired` gains fields. Any unknown or schema-boundary compatibility returns `recovery_required` before saving. Persistent-data compatibility follows the approved D12 [Schema migrations contract](#schema-migrations), whose implementation is not complete. App rollback never rewinds SQLite data, restores a database, rotates release heads or launches an operation while planning.

### Config, secret and lifecycle operations

These commands use injected `HostConfig` and `HostSecrets` services. Production wiring and physical-host evidence are not complete. Planning does not change a running app.

`brine config set APP KEY=VALUE... --target NAME` starts from the current release's exact stored desired input through `LoadPlan(release.PlanID)`. A bare key sets an environment variable; `environment.KEY` is explicit. Repeat `--unset KEY` to remove environment keys. Other accepted assignments are `resources.memory_mb`, `resources.pids_limit`, `health.path`, `health.expected_status`, `health.startup_deadline_seconds`, `health.timeout_seconds` and `secrets.ENV=REFERENCE`. `domains.add=DOMAIN` and `domains.remove=DOMAIN` edit domains. No image, executable, path, unit or arbitrary field assignment is accepted. Up to 128 edits are allowed, each key at most 256 bytes and value at most 32 KiB; the transport's total request bound still applies.

The service rebuilds a strict spec and applies the current operator policy to the final edited configuration. This permits reducing an old resource limit after an operator lowers its ceiling. It then plans against fresh inventory and committed state and saves the plan. Environment values stay only in the store's private desired input, never executable plan bytes, diffs, responses or events. Domain ownership, resource ceilings, health validation and app-scoped secret references use the same validation as a new spec.

The mutating dispatcher operation `config_set` takes exactly `app` and `edits`, with each edit containing exactly `key`, `value` and `action`. Actions are empty or `set` for assignments, `unset` for environment keys, and `add`/`remove` for domains. `lifecycle` takes exactly `app` and `action`, one of `restart_app`, `stop_app`, `start_app` or `remove_app`. Both return `plan_id`, `kind`, `diff`, `conflicts` and optional `lifecycle`. Human output shows the safe diff or lifecycle action and the apply command. JSON and JSONL each emit one envelope. A conflict plan has no effects. Apply still requires `brine apply PLAN_ID` and fresh checks under the host mutation lock.

Restart/stop/start lifecycle plans have exactly one typed action and retain the committed configuration and immutable secret bindings. A newly stored unbound secret cannot rotate a restart. The executor refuses hidden configuration edits and non-deploy operation records. `stop_unit` joins the closed step allowlist; stop journals intent before touching the owned user unit. Already-stopped is success with no stop effect. Unknown stops require manager-job settlement plus independent unit/container evidence; unresolved actions end in `recovery_required`. Reconcile continues an interrupted restart, stop or start from its last step, for every app. Only a restart or start may bring the app up. Recovery compares the plan with the release apart from what the operator policy contributes, so a release deployed under an older policy is accepted. It refuses when the policy changed after the command was planned, and reads the policy again right before a recovered start: if it changed since, the app stays stopped and the operation ends `failed`. If the app came back through a reboot before recovery repeats a restart's reload, the operation also ends `failed`, with the app running. Resolve never starts or stops an app for these commands, because other commands may have run since. It settles a restart or start only while the app runs and passes its checks, and otherwise refuses; run `brine start` first. It closes the receipt of a stop in every case but one: a command interrupted before its first step was recorded cannot be resolved. So a successful resolve of a stop does not mean that the app is stopped; `brine stop` stops it. Start/restart reuse `reload_units`, `start_unit` and `check_direct`. Restart/stop/start never install artifacts, change routing, advance release heads or touch app data. Removal has the separate ownership-bound effects below. Lifecycle deployment-state edges add preparing-to-starting, quiescing-to-succeeded/failed, starting-to-failed and checking-to-succeeded/failed.

`brine secret set APP NAME --target NAME` reads a nonempty value of at most 32 KiB from stdin, preserving its bytes. It accepts neither a value argument nor a value flag. Dispatcher `secret_set` takes exactly `app`, `reference` and `value`; value is canonical base64 solely for stdin transport. The handler clears decoded byte buffers best-effort and never returns the value or raw runtime diagnostics. Values reach Podman only through the typed adapter's bounded stdin path, not argv or child environment.

The secret service acquires the host mutation lock and reloads app-scoped operator secret policy before creating a planless operation. It works before the first app release. Its immutable name is `brine.<app>.<ref>.v<n>`; app and reference forbid dots, so ownership splits into exactly four parts. References allow ASCII letters, digits, underscores and hyphens, beginning with a letter or digit. The complete generated name must fit 253 bytes including the largest uint64 version. Inventory parses this format without consulting the store. The typed Podman secret-name parser, planner and Quadlet renderer share this naming rule. No real host secrets exist yet, so the format change needs no secret migration.

A `secret_set` operation has empty `plan_id`, validated `app` and `secret_ref`, and no value field. Its only state edges are `queued -> preparing -> succeeded|failed|recovery_required`; detached jobs and the deploy executor refuse it. Deploy operations still require a plan ID. Idempotency is unique per authenticated requester/key across both kinds. A matching secret retry inspects the recorded assignment and never creates it again. The CLI generates a fresh correlation ID per call and does not automatically retry an uncertain response; direct protocol clients must retain the request ID to recover the same operation.

The closed `secret_version` event contains only `name` and `outcome`, with outcome `intent`, `completed` or `unknown`. The name must satisfy the exact dotted grammar and match the operation's app/reference. Allocation takes the maximum version from live Podman names and all durable assignments, including failed or uncertain attempts. It journals intent before creation, so a delayed unknown creation cannot make a later operation reuse its name. After a timeout or crash, read-only existence checks can prove completion; absent or unreadable evidence becomes recovery-required rather than a blind create retry. The returned `operation_id`, `version_name` and `bound:false` describe storage only. A later config or initial deployment plan must explicitly bind the reference before apply. Old versions stay available for retained releases.

## Restricted dispatcher and client transport

`brine host serve` is hidden and always speaks JSON, independent of presentation flags. Command resolution selects dispatcher setup before interpreting presentation flags, including leading global flags such as `brine --json host serve`. Every argument after `serve` is ignored. It refuses effective UID 0 before reading stdin. Before clearing the environment, it captures only the authentication marker set by enrollment's root-owned forced command and the byte length of `SSH_ORIGINAL_COMMAND`. Only that byte length appears on stderr. That variable never selects an operation or contributes response text. A pipe read deadline limits incomplete requests to five seconds. Regular files, which do not support read deadlines, are read through a bounded buffer with a five-second timer and cancellation signal. Unsupported deadlines on other input types are still refused. The dispatcher separately bounds request reading to fifteen seconds and closes closable input on cancellation. Ordinary calls have a fifteen-second deadline covering request reading and processing; inventory implementations must honor cancellation. Enrollment must still enforce D7. Clearing the environment inside a binary cannot undo code run by a login shell or dynamic loader before it starts.

The dispatcher reads stdin through EOF, with a **2 MiB** bound including whitespace. It accepts exactly one UTF-8 JSON object with these required, exact-case fields:

~~~json
{"schema_version":1,"op":"ping","request_id":"example-1","args":{}}
~~~

Every request except `ping` also carries a required `source`, the sending client's source identity (1-256 bytes, no spaces or control characters):

~~~json
{"schema_version":1,"op":"inventory","request_id":"example-2","args":{},"source":"0.1.78+<revision>"}
~~~

Only the `ping` request is frozen. It never carries `source`, so every host version accepts it unchanged; a ping with `source` is refused. The production dispatcher runs any other request only when its `source` equals the host binary's own source, and refuses it with `host_version_mismatch` before the runtime factory opens the store or takes any admission lease. A host binary that claims no source runs nothing but `ping`. A host that predates the field refuses the unknown key as an invalid request, so a client that pinged a matching build never reaches a host that has since changed build.

Duplicate or unknown fields, case aliases, null fields, wrong types, missing fields, trailing data and a second request are refused before dispatch. `request_id` is caller-supplied correlation input, limited to 1-128 ASCII letters, digits, hyphens and underscores. It does not grant authority. For `secret_set` only, trusted host code scopes this ID with the authenticated requester as its idempotency key; other operations keep their own contracts. The result envelope is unchanged and does not echo this ID. Each SSH call carries one request and its one response.

The immutable operation registry declares `ping`, `inventory`, `logs` and app `status` as `read_only`. Rollback planning is `mutating` because it saves a plan in the control store, but it changes no app, unit, route or data. `ping` and `inventory` have separate typed empty argument decoders. Both require `args: {}`. `ping` returns `data: {"server_version":"<binary version>","protocol_versions":[1],"source":"<version>+<revision>","build":"<sha256>"}`. The v1 ping request is frozen; it is the only request without `source`. `source` is the binary's source identity and is absent when the binary claims none; `build` is the SHA-256 of the running executable. Clients decode the ping response tolerantly: they ignore fields they do not know and accept a host that answers with `server_version` only, so a host of any version still names its version. `inventory` calls `dispatch.Inventory.Collect(context.Context) (target.Snapshot, error)` and returns the validated snapshot. Without that provider it returns `dependency_missing`; live collection is a separate task. Connected `plan` is `mutating` because it saves verified intent. Its only argument is `{"spec":"<strict app TOML>"}`. It returns `plan_id`, `kind`, `diff` and `conflicts`, without literal environment values. `brine plan ./brine.toml --target NAME` sends this request; offline inputs and local policy flags cannot be mixed with connected planning. The registry also declares `apply` as `mutating` and `operation` as `read_only`, with the contracts below. `apply` remains refused without trusted host authorization and configured job dependencies. The production binary wires the store, executor and operator policy through `internal/host`. Missing dependencies or a missing trusted requester still refuse mutations.

Responses use the existing `result.Envelope`, with `command` equal to `brine host <operation>`. Pre-dispatch refusals use `brine host serve`. They have a **4 MiB** bound including the terminal newline. `logs` JSONL framing is a client presentation of the single bounded host response. These host operations are not streams. Future streaming operations must declare and test JSONL explicitly; callers cannot request a stream through argv. Wrong request schemas exit 3, unknown operations exit 4, malformed or oversized input exits 2, and root invocation exits 4. Other failures use the existing categories above.

`transport.LoadTarget` reads a client-side file with a **16 KiB** bound. Its required fields are `name`, `destination`, `identity_path` and `pinned_host_key`; decoding rejects unknown fields, aliases, duplicates, nulls and trailing data. Names are lowercase ASCII labels. Destinations are Host aliases or explicit `user@host` values with an ASCII username. Host and alias values contain ASCII letters, digits, underscores, dots and hyphens, without a leading hyphen, URI scheme or inline SSH options. An explicit root username is refused; the server independently refuses effective UID 0 even when an alias supplies the user. Numeric dotted host labels are accepted. Custom ports and proxy hops come from the trusted user SSH configuration, not request fields. Identity paths are clean absolute Unix paths containing only ASCII letters, digits, underscores, dots, slashes and hyphens. The initial pin format is one `ssh-ed25519 <base64>` public key without a comment, with its SSH binary structure validated. Inline IPv6 literals, other host-key algorithms and paths containing whitespace or SSH expansion tokens are not accepted in this initial transport. Host aliases can resolve IPv6 destinations and custom ports through SSH configuration.

The caller supplies an existing or newly created private `KnownHostsDir` outside the repository. Each target has a mode-0600 `<name>.known_hosts` file in a mode-0700 directory. The pin uses the fixed host-key alias `brine-pin`. Existing pins must match byte-for-byte; they are never replaced automatically. Final-component symlinks and unsafe file modes are refused. Local configuration, its parent directories and identity files are trusted operator-owned input, not a sandbox against another process running as the same client user.

The client selects the system `ssh` from `/usr/bin:/bin`, then uses `localexec` with separate arguments, request bytes on stdin, a fresh account-derived environment and separately bounded stdout/stderr. Only the explicitly selected `SSH_AUTH_SOCK` is forwarded for agent support; ambient PATH, runtime, configuration and loader overrides are not inherited. D1's trusted client SSH configuration, Host aliases, configured ports, proxy hops and agent support are preserved. Command-line safety options take precedence over scalar configuration values: `BatchMode=yes`, `StrictHostKeyChecking=yes`, the pinned `UserKnownHostsFile`, `GlobalKnownHostsFile=none`, `ForwardAgent=no`, `ClearAllForwardings=yes`, `IdentitiesOnly=yes`, `RequestTTY=no` and `PermitLocalCommand=no`. The explicit identity is supplied with `-i`; `--` precedes the destination. DNS host-key trust and key updates are disabled. OpenSSH `IdentityFile` entries are additive, so an explicit identity plus `IdentitiesOnly=yes` is not an exclusive identity allowlist. Configured identities may also use the agent. The server's restricted key and D7 protections, not the client's configuration, establish the remote authorization boundary.

Connection establishment is limited to five seconds, keepalive failure to one five-second interval, and ordinary complete calls to fifteen seconds or the caller's earlier deadline. Planning-class requests (`plan`, `lifecycle`, `rollback`, `deploy_state`, `deploy_checkpoint` and `data_prepare_plan`) collect inventory, and resolve the registry image where they need one, so the host gives them one minute of work and the client adds the request, cleanup and connection budgets around it. Registry resolution keeps its own 45-second cap inside that minute. Stdout and stderr each have a **4 MiB** bound; any overflow fails the call, even when a valid response prefix exists. Raw diagnostics are not presented. Client-generated `transport_failure` envelopes add `error.details` with the dispatcher `operation`, a fixed `reason` (`deadline_exceeded`, `output_limit`, `ssh_exit_255` or `runner_failure`), and an optional `ssh_stderr_tail`. The tail retains at most the final 2 KiB and 16 lines of captured SSH stderr, replacing every line with a fixed recognized failure phrase or `[redacted]`. It never includes remote banners, addresses, paths, fingerprints or key material. Canceled observers remain `interrupted`. Responses are decoded strictly at every declared nesting level, including inventory snapshots, and the error code, fixed message, retryability and SSH exit category must agree. Exit 255 is transport failure. Calls never retry automatically. A timeout or lost connection is not proof of a remote mutation's outcome.


Operator enrollment and live restricted-key/PAM/startup-file verification are described below. The initial protocol and fake-SSH tests alone do not establish the full production boundary.

### Detached apply and operation polling

These endpoints are tested with injected store/executor interfaces and fake host processes. The production host composition now supplies those dependencies and operator-policy authorization. Neither these tests nor the command's presence prove a working deployment or a real systemd disconnect drill.

`apply` requires exactly `args: {"plan_id":"sha256:<64 lowercase hex>","idempotency_key":"<key>"}`. The key is 1-128 ASCII letters, digits, hyphens or underscores, starting with a letter or digit. The requester comes from trusted host code, never JSON. The store atomically binds each requester/key pair to one plan and one operation. A matching duplicate returns that operation ID without another launch, including after a failure, uncertain launch or interrupted dispatcher. Reusing a key for a different plan conflicts. A queued record left between intent and launch requires reconciliation, not automatic relaunch.

The operation record and a typed launch-intent event precede systemd-run. Once recorded, observer cancellation does not cancel the bounded launch and journal work. Success returns `data: {"status":"accepted","operation_id":"<id>"}`, never `deployed`. A known launch failure records `failed` and a value-free failure event before returning an error. An uncertain launch performs a bounded unit-existence probe outside the observer's canceled context. A loaded unit confirms acceptance only; a missing unit might already have been collected and cannot prove failure. Unresolved launches record `launch_unknown` unless execution has already advanced. They return the recorded operation ID for polling and require reconciliation before any retry. Launch reporting never overwrites a state already advanced by the executor.

The unit name is `brine-op-<operation-id>`. Operation IDs use the same colon-free label grammar as idempotency keys. Only a store-issued operation ID reaches the fixed `/usr/local/bin/brine host run-op <id>` command. Plan hashes, executable paths, unit properties, environment and argv are not accepted from requests. The finite user service has `Type=exec`, `Restart=no`, `--collect`, a 900-second runtime limit, a 30-second stop limit, 512 MiB memory, 100% CPU quota, 128 tasks and private umask. Its working directory is the enrolled `/home/brine/.local/state/brine`; stdin and process output are disconnected from SSH. The launcher sets the account-derived runtime directory and user-bus address. Launch/probe subprocesses use the bounded local execution adapter and return typed errors without raw diagnostics.

The hidden `host run-op` refuses root and invalid operation IDs. systemd starts it before the launcher journals `launch completed` and closes its store, so the worker opens the control store as a writer and waits on SQLite locks as a write does. If it then cannot compose its runtime, it records a value-free `worker_start_failed` failure whose `stage` is `control_store`, `runner_storage`, `policy` or `runtime` (the dependency that refused) together with the transition of a queued or launch-unknown deploy, resolution or reconcile record to `failed`. The event and the transition commit in one conditional store write (`FailOperation`); if the launcher, reconcile or another worker moved the record first, the worker writes nothing. Nothing has changed at that point, so the retry is the same request under a new idempotency key. Task operations keep their own completion records and stay queued for `brine reconcile`. A worker that fails its first control-store open or cannot read its own operation exits before it can journal anything; that record stays queued or launch-unknown until `brine reconcile` settles it. The worker waits up to one minute for the host mutation lock, or the job's earlier deadline, to serialize behind another mutation. The bound is injectable through `Runner.LockWaitTimeout` for tests, never through request input. On timeout, cancellation or acquisition error, it uses a separate five-second journal context to append a value-free `lock_unavailable` failure and conditionally transition `queued` to `failed`. A state conflict causes a re-read without overwriting another runner's progress. Reusing the same idempotency key returns the existing failed operation without relaunching it. After acquiring the lock, it settles only its own app's other interrupted operations ([D16](DECISIONS.md#d16-a-deploy-recovers-only-its-own-app)). If another app's or a host-wide operation needs recovery, it changes nothing else, appends one `recovery_blocker` event per blocking operation (at most 32, each with `operation_id` and `app`, empty for host-wide), appends a `host_recovery_pending` failure and transitions its own queued or launch-unknown record to `failed`. A run that never left those states staged no UDP reservation, so its terminal edge checks only its own reservations; a resolution source keeps its staged reservation for a later resolution. Foreign queued, launch-unknown and still-running operations do not block. Only `brine reconcile` settles other apps. It then re-reads the operation and loads its exact plan and retained desired input from the target store, then calls the executor. Only queued or launch-unknown operations can enter this path. The executor owns freshness checking and terminal state. The runner never invents success if an executor returns without a terminal record; it journals a fixed failure code and marks failed before external effects or recovery-required after execution has advanced. Finished states and another lock holder cannot start a second execution.

`operation` requires exactly `args: {"operation_id":"<id>","after_cursor":0}`. It returns `data: {"operation":<record>,"events":[<event>],"next_cursor":<sequence>}`. Records contain ID, kind, app, secret reference, plan ID, state and creation/update timestamps; requester and idempotency key are omitted. Each poll returns at most 128 append-only events with increasing per-operation sequences. `next_cursor` is the last returned sequence, or the supplied cursor when the page is empty. A `recovery_required` deploy, resolve or `secret_set` record adds `resolved_by: {"id","state"}` once its resolve family has another member. The family is read from its shared root, as the host review gate reads it, so a sibling resolve counts. One family winner is chosen before the shown record is considered: a settled member (`succeeded` or `rolled_back`), otherwise the most recently inserted member. Insertion order, never wall-clock time, picks it. Every other member names that winner; the winner itself has no `resolved_by` and keeps its own recovery guidance. Terminal receipts stay immutable, so the source record itself never shows this. A `recovery_required` record and a `succeeded` resolve add `lifecycle`, the plan's lifecycle command (such as `stop_app`), when their plan has one. Events use the closed, value-free schemas in `internal/ops`; free text, raw logs, credentials and environment values are refused. The journal remains authoritative after transient-unit collection or reboot.

`brine apply PLAN_ID --target NAME [--idempotency-key KEY]` uses the existing pinned SSH transport. Without an explicit key, it generates a random 128-bit key and prints that generated, nonsecret correlation ID on stderr before contacting the host. An explicit key is not echoed. Reuse the generated or explicit key to recover the same operation after a lost response. A fresh invocation without that key is a distinct operation, not an automatic retry. Client files stay in the enrollment target directory, with the same optional `--config-dir` override; no local operation database is created.

`brine status --operation ID --target NAME [--after-cursor N]` makes one read-only poll. Human output shows the operation state and next cursor. JSON and JSONL each emit one envelope, not a stream yet. Ctrl-C cancels only this observer's transport call. Neither command sends a stop or cancel request for the host unit.

### Operator permission changes after enrollment

`brine permissions` uses a separate operator-admin SSH channel. Every command
requires `--target NAME --admin SSH_DESTINATION`; `--config-dir` selects the existing
private target directory. The exact target host-key pin is also applied to this
admin connection. The root-only fixed `host permissions` helper verifies the
existing enrollment identity. The restricted deployment key cannot select it.
The commands support `--json`, `--jsonl` and `--no-input`; authorization comes from
existing admin credentials and the reviewed plan, not an enrollment prompt.

- `permissions show` returns the current policy hash, registry and domain lists,
  UDP grants and the `allowed_secrets` map of app names to logical
  references.
- `permissions plan` accepts repeatable `--allow-registry REGISTRY/REPOSITORY`,
  `--revoke-registry REGISTRY/REPOSITORY`, `--allow-domain DOMAIN` and
  `--revoke-domain DOMAIN`. Repository entries authorize that exact prefix and its
  descendants under existing policy semantics. Domain edits address exact entries;
  they do not remove a separately existing wildcard. `--app NAME` is optional audit
  metadata. The result contains a retained plan ID, enrollment identity, before and
  after byte hashes, both permission views, requested actions and a no-op flag.
- `permissions plan --secret-app APP --allow-secret-ref REF` grants one exact
  app/reference pair. `--revoke-secret-ref REF` revokes only that pair. Reference
  flags repeat, but `--secret-app` must appear exactly once when either is used
  and cannot appear without a reference change. `--app` remains audit metadata
  and never supplies the secret scope. References are case-sensitive logical
  names, never secret bytes, paths, environment assignments or Podman version IDs.
  Apps follow the existing app-name grammar, references follow the existing
  secret-reference grammar and the derived Podman name must fit its 253-byte limit.
  Wildcards, path-like names, mixed action fields, duplicate pairs and contradictory
  allow/revoke pairs refuse before privileged execution. Existing grants and absent
  revocations are no-ops. Other apps and references remain unchanged.
- `permissions apply --plan-id ID --idempotency-key KEY` requires the reviewed
  64-hex plan ID and a stable 32-hex operation key. It checks current policy bytes
  under root-owned locks, journals intent, atomically replaces only the policy and
  reads it back before recording success. Reusing a key returns the same operation;
  reusing it for another plan conflicts. No-op plans preserve the original bytes.
- `permissions status --idempotency-key KEY` inspects that same journal and actual
  policy. Known-after readback durably completes a lost acknowledgement without
  rewriting policy; known-before remains pending. A third hash requires recovery
  and is never overwritten. A pending operation fences a different apply.

Plans and operations live under root-owned private `/var/lib/brine-permissions`;
policy remains root-owned at `/etc/ssh/brine/operator-policy.toml`. The enrollment
journal's original file provenance is untouched, so unenrollment still preserves
operator-managed policy. Request fields are closed and bounded; resource limits,
ports, disks and data permissions cannot be edited by this command.
Typed policy editing preserves all other fields, including secret grants during registry or domain edits. A new reviewed inverse
allow/revoke plan performs rollback. This changes future deployment permission;
it does not stop an application, remove its data, mutate a provider or undo a release.

Secret changes use the existing closed permission-action union. The only new
variants are the following JSON objects:

```json
{"kind":"allow_secret","secret":{"app":"hello","reference":"hello-token"}}
```

```json
{"kind":"revoke_secret","secret":{"app":"hello","reference":"hello-token"}}
```

Each `secret` object requires exactly `app` and `reference`. Both review views and
`permissions show` include `allowed_secrets`, an object whose values are arrays of
logical references. The existing 128-action and bounded request/response limits
still apply. The journal contains reference names and policy bytes, never secret
values. `secret set` still requires the current app-scoped grant; it cannot grant
itself permission. Revocation does not delete stored secret versions or stop a
running app. Future operations recheck the current policy.

Build and install the same revised Brine source on the client and enrolled host
before using these actions. No policy schema or control-database migration is
required. This change adds no binary installer, release, credential or sudo grant.

If the admin connection disappears, inspect status using the same key. Resume the
same reviewed apply only when its actual before-state is still known; never invent
a second key to bypass an unresolved operation. These local journal tests are not
evidence of a permissions change on a real enrolled server.

### Registry logins

`brine registry-login REGISTRY --username USER --target NAME --admin SSH_DESTINATION`
stores one login for a private registry. It uses the same pinned operator-admin
SSH channel and enrollment identity check as `permissions`, through the root-only
fixed `host registry-login` helper. The restricted deployment key cannot select it.
It is not a permissions action: the permissions path never carries secret values
(D8), and a login grants no registry. Registries still need `permissions plan
--allow-registry` before a deploy can use them.

- `REGISTRY` is one exact registry host with an optional port, as it appears
  before the first slash of an image reference: `ghcr.io`, `docker.io`,
  `registry.example:5000`. Paths, schemes and uppercase are refused. Docker Hub
  is always `docker.io`; its aliases `index.docker.io` and
  `registry-1.docker.io` are refused, and images that name them use the
  `docker.io` login, as Podman treats all three as one registry.
- The password or token is read from piped stdin, bounded to 8 KiB, with one
  trailing newline dropped. A terminal on stdin, an empty value, a control
  character or a colon in the username is refused before connecting. The value
  never appears in argv, environment, output or errors, and travels to the
  helper inside its stdin request.
- The helper merges the login into `/etc/brine/registry-auth.json`, Podman's auth
  file format (`{"auths":{"REGISTRY":{"auth":"base64(user:password)"}}}`), and
  keeps other registries' logins. It stages the new file root-only (mode 0600)
  while writing it, hands it to the runner's group with mode 0640 only once it
  is complete, then renames it into place. Each login first removes staging
  copies an interrupted login left. The runner can read the file but not
  change it or its directory.
- The result is `{"registry","username","changed"}`. `changed` is false when the
  same login was already stored. Running the command again with a new value
  rotates the login; a lost response is settled by running it again.
- Enrollment undo removes the file and any staging copies with `/etc/brine`.

This file is the only registry credential source on the host. The planning
resolver reads it for manifest and config fetches. Every runner Podman command
that reaches a registry always receives an explicit `--authfile`: `podman pull`
and `podman manifest inspect` at apply, inventory's running-image check, and
the data preparation mapping image pull. The file is this one when it holds a
login for the image's registry, or an empty `{"auths":{}}` file in the runner's
runtime directory (`/run/user/UID`) when the file is missing or has no login for
that registry. Generated Quadlets set `Pull=never`, so starting a unit never
pulls; apply has already pulled and verified the image. Podman therefore never
reads its own default auth files, which the resolver never sees. A missing file means anonymous
access, as before. A file that is not a root-owned
single-link mode-0640 regular file under root-owned, non-writable parents, or
that holds anything but `auth` entries for exact registries, fails planning and
pulls instead of falling back to anonymous access.

The resolver authenticates as the runner's Podman does. It pings the
registry's `/v2/`, reads its `WWW-Authenticate` headers with the same parser
Podman uses (one challenge per header, scheme and parameter names in any case,
parameters in any order, extra parameters ignored) and answers the first
`basic` or `bearer` challenge for every later request. `basic` sends the login
to the registry origin. `bearer` takes a token from the challenge's `realm`
with the login, and the realm must be HTTPS on the registry origin, or Docker
Hub's fixed `https://auth.docker.io/token` for Docker Hub. Any other realm
fails planning before a request carries the login. The resolver follows no
redirect except a blob redirect, and drops the login on one that leaves the
registry origin.

Podman pings and exchanges tokens itself, so right before it uses a stored
login Brine pings the registry's `/v2/` again, with no redirects, and applies
the same realm rule. A refusal fails the command before Podman runs. The
registry origin is trusted with the login it issued, and two residuals are
accepted (D8). The origin can change its realm between that check and Podman's
own ping. And Podman's HTTP client forwards the login on a redirect to the same
host or a subdomain, on any port and scheme. Store read-only scoped tokens, not
account passwords.
A registry that refuses anonymous access or the stored login returns
`registry_credentials_required`. Digest verification is unchanged.

## App definition

Strict versioned `brine.toml` for one trusted OCI web app. Unknown fields fail, app names/domains are canonicalized and validated, environment keys are checked, and image references must contain a digest. Disallow free-form Quadlet snippets, arbitrary shell hooks, host path mounts, raw proxy JSON, arbitrary Podman flags, and target endpoint injection.

**Illustrative, not runnable** until the placeholder digest is replaced with a real digest from a fixture image:

~~~toml
schema_version = 1
name = "hello"
image = "ghcr.io/example/hello@sha256:<64-hex-digest>"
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

[secrets]
SESSION_KEY = "hello-session-key"  # Podman secret name, never a value
~~~

Delivered `[[files]]` are not host path mounts: their bytes come from the client, are bound into the plan, and are mounted read-only from a Brine-owned store (D15, [Delivered app files](#delivered-app-files)).

Secrets are **references** to Podman secrets owned by the runner user on the target (D5); never render secret values into plan output or git. Target policy controls allowed registries, domains, ports, secret IDs, persistence roots and public exposure. Resource settings are enforced by the adapter rather than blindly passed through.

## Delivered app files

**Governed by D15.** `[[files]]` entries have exactly `path` and `source`; the [configuration reference](reference/configuration.md#files) lists the path and size rules. The client reads `source` beside `brine.toml` through the same confined, symlink-refusing open as schema files. Host dispatch never opens a client path.

Connected plan requests, including `deploy_checkpoint`, carry a required `files` array of exact `{"path","content"}` objects whose content is the canonical padded standard base64 string, `[]` when none are declared. `null`, objects, numeric byte arrays, line breaks and any other non-canonical encoding are refused. The host matches delivered paths one-to-one with declared paths, recomputes each SHA-256, and applies the size limits and the PEM private-key refusal (`spec.file_secret`). There is no fallback for a request without `files`.

`policy.Desired.files` holds `{path, sha256, content}` sorted by path and is omitted when empty, so desired bytes of apps without files are unchanged. Content is hash material for `DesiredHash`, `ConfigHash` and the plan hash, and it is retained with each stored plan; releases reference their plan. The plan's Quadlet payload keeps `path` and `sha256` and drops `content`. The typed diff adds `files` entries `{path, from, to}` with digests, omitted when unchanged; presentations show the path and short digest only. Deploy resume identity includes file digests.

The runner store is `/home/brine/.local/share/brine/files/<app>/<sha256 hex>`, directories 0700, entries 0444. The store is a reserved runner path: no persistent root may equal, contain or sit inside it. Units mount each entry with `Volume=<entry>:<path>:ro`. Every store operation walks the path one directory at a time from the runner home and refuses a symlink or non-directory at any level. Publication writes a temporary file, clears any access ACL, fsyncs it, renames it into place and fsyncs the directory. Every publication fsyncs each path directory into its parent, also when the directory already exists. Through the open descriptors it makes the store and app directories mode 0700 and clears their default ACLs, and it refuses either directory when another user owns it. An entry is kept only when it is sealed (a regular, single-link, runner-owned file with mode 0444 and no access ACL, inside private runner-owned store and app directories) and its bytes match its digest; otherwise it is replaced. Publication and inventory share that read. The control database stays authoritative. Stateless removal treats these read-only store mounts as non-data.

Lifecycle:

- `stage_unit` publishes the desired files before staging the unit. No step name changes.
- Every unit start republishes the files its desired input mounts first: `start_unit` in a deploy, including a resumed one, `rollback_start` with the previous release's input, and `start_unit` in start and restart. This repairs store drift and any store loss in a crash.
- After a release commits, the app directory keeps only the new and previous releases' digests, so automatic compensation can restore the previous unit. Pruning is best effort.
- Rollback plans from the target release's stored desired input and republishes its exact bytes, including entries already pruned.
- Unit removal, stateless or archived, then removes the app's entries and its directory when empty. That cleanup is best effort and never fails the removal.
- Cleanup unlinks only regular files with store entry or temporary names. It never recurses and leaves anything else in place.
- Inventory reports each runner app's `files` observation, outside plan hash material: every entry name with `sealed`, `unreadable`, and the content `hash` of a sealed entry. Entries are observed one by one. `status` adds `files` to `drift.fields` when a digest the current release references is missing, unsealed, or has different content, even if another entry is unreadable. Unreadable required entries without proven drift make `files` unknown.

## Plan and durable state

A plan binds desired spec hash, target identity, observed generation, image index digest, selected platform manifest observation and platform, policy version, secret-reference versions, artifact digests, resource predicates and change summary. Identical canonical decision facts generate identical hashes. Expiry and other timestamps live outside hash material. Plan acceptance is not a general authorization grant.

### Pure planner contract, schema 1

`internal/plan.Build(Input)` accepts `policy.Desired`, `target.Snapshot`, caller-supplied pinned image metadata and `plan.BrineState`. It performs no I/O and reads no clock. The returned plan owns its memory. Treat it as immutable after hashing. Expiry, creation time, approval, transport provenance and offline/not-applyable status belong in a caller-owned envelope, never inside the hashed plan. Offline provenance must remain explicitly not applyable when presentations and files are added.

`target.Snapshot` is the single inventory contract. `LiveCaddyFiles` records the domains actually served by each root or imported file, including files outside the Brine generation. Each file has a stable identifier, an observed app association and an explicit domains observation. Exact Brine-rendered files in the measured current generation use their filename; other files use opaque identifiers. Inventory first proves whole disk-adapted/live JSON equivalence. Before attributing generation files, it applies the same D4 root lexer as enrollment and publication: the fixed generation import must be unique, top-level and a standalone physical line. Imports inside snippets, site blocks, named routes or imported files cannot establish app provenance. Inventory then matches each standalone import's complete route occurrences against the whole configuration. Unmatched occurrences remain root-owned, including overlapping domains and catchalls. An app association requires the selected generation's measured file hash and byte-for-byte reconstruction with the Brine renderer, not just a filename. Unresolvable source imports or unmatched routes leave live provenance unknown. Planning still binds that observation to the committed release's filename, hash and domains. `PortOwners` records app associations, process names and systemd units for bound listeners. Empty app associations mean unrelated or unattributed software, never ownership permission. A used existing app port without affirmative ownership conflicts. Domain ownership is never guessed from a filename. Known empty arrays are affirmative observations, not defaults; unknown required observations conflict.

Listener inventory covers IPv4 and IPv6 on every local address, including wildcard and non-loopback binds. `UsedPorts` includes TCP `LISTEN` sockets and UDP `UNCONN` sockets with an unspecified peer (`*:*`, `0.0.0.0:*` or `[::]:*`), never connected client sockets. `PortOwners` contains TCP listener ownership only. An unconnected UDP client bind cannot be distinguished from a UDP server by these kernel facts, so it conservatively occupies its port. UDP occupancy must not be explained away by ownership of a TCP socket on the same port.

Deployment admission and its decision hash use one port projection. It preserves observation status but retains only the inclusive desired `app_ports` range, fixed Caddy HTTP/HTTPS/admin ports 80, 443 and 2019, and the planned app's observed or committed port if retained outside a revised range. Caddy enrollment independently binds ports 80 and 443; host policy requires HTTPS port 443. Both `UsedPorts` and `PortOwners` use this scope. Unconnected UDP client churn outside that scope remains visible in raw inventory but cannot stale a plan. A new TCP or UDP listener anywhere in the allocation range changes freshness and prevents allocation of that port. Future UDP app publication must retain this admission evidence and add protocol-specific ownership proof rather than hiding UDP.

Committed release state is separate from inventory. `plan.BrineState` comes from the target control database under D1 and binds its target identity and generation to the snapshot. A mismatch produces a `stale_brine_state` conflict. Its non-null `Releases` array contains `CurrentRelease` records with the release ID, previous normalized desired configuration, expected image, stable host port, immutable secret bindings and committed Quadlet/Caddy artifact digests. A known empty release array means no committed releases. Inventory app records no longer contain current release IDs. Missing state is not fabricated from new desired inputs.

Host-port admission reserves every committed release's stable port, even when its app is stopped, failed, absent from runtime inventory or has unknown runtime facts. A known observed port also remains unavailable, including a port that differs from the committed reservation. Unknown or unsupported port facts for another committed app do not block new-app admission; unknown port facts for an unrecorded app still refuse. These reservations are admission evidence, not running/stopped evidence or replacement authority. Planning changes to the failed app itself still requires its own measured port, image and artifacts; the committed reservation cannot fill those unknown facts. Only retirement of the live app record releases its reservation.

Data preparation alone creates no host-port reservation. An incarnation with no release history is omitted from durable port ownership; any observed namesake runtime still requires affirmative absence evidence. A settled archive retirement of a published release binds control inventory to that release's saved deployment target, just as a settled app-removal receipt does. Archive-only history needs no unrelated removal receipt to prove absence. Inventory clears the retired port only after proving empty owned Quadlets, no namesake or owned container, and no unexplained TCP or UDP remnant on its historical ports. Preparing a fresh incarnation under the same app name does not reactivate the old reservation. Unreadable or contradictory runtime evidence remains unknown and refuses that app's own plan.

App Quadlets use `SuccessExitStatus=143` together with `RestartForceExitStatus=143` and `Restart=on-failure`. Podman's monitor reports a container terminated by SIGTERM as numeric exit 143. During an explicit systemd stop, 143 is clean and systemd suppresses automatic restart, leaving the service inactive rather than failed. A spontaneous exit 143 still forces restart, with repeated crashes reaching systemd's start limit and a failed unit. Other nonzero exits remain failures. Every persistent-app restart repeats `writer-permit` and `writer-attempt` before the writer starts. Quiescence still holds its durable fence and requires settled manager jobs and no live writer; a queued restart cannot bypass these gates. No `reset-failed` repair is performed.

The host replica service directly execs pinned Litestream 0.5.17, without Podman's exit-status translation. Litestream catches SIGTERM, closes replication and exits zero on successful shutdown; shutdown errors exit nonzero. Its unit keeps `Restart=on-failure` with no additional successful numeric exit codes, and every restart repeats `replica-permit` and the post-lock permit check. App stop does not stop or restart this independent service.

A secret-only app inventory record does not grant authority to replace a Caddy file. Replacing an existing namesake generation file requires a matching committed Caddy artifact record. The live app association, served domains, generation file hash and committed artifact must agree; otherwise the planner emits a conflict with no changes. This includes drift between the selected files on disk and the config actually served by Caddy.

Observed addresses are normalized at the target boundary. Plain hostnames, HTTP(S) authorities and optional numeric ports compare by lowercase hostname without a terminal DNS dot. IPv4, IPv6, wildcard hostnames and catch-all listeners remain explicit claims. Schemes and ports do not exempt a hostname from ownership conflicts. Credential-bearing URLs, paths, queries, fragments and invalid hostnames are rejected. Duplicate canonical domains in a file are rejected. Wildcard claims cover their immediate subdomains; catch-all claims cover every desired domain.

Deployment requires known systemd 257, Podman 5.4, Caddy 2.6 and a packaged passt revision, known-true cgroup v2 and lingering, and a known non-root runner user. Distribution revision suffixes are accepted within those pinned version lines. Passt uses the Debian `0.0~git<date>.<revision>` package-version family, with optional distribution suffixes. Missing required runtimes, unknown readiness, unsupported observations or incompatible versions/capabilities produce conflicts with no changes. Litestream remains optional for the v1 app spec, which requests no persistence or backup behavior.

Operator policy accepts the top-level `minimum_free_disk_bytes` integer, default `1073741824` bytes, or 1 GiB. An explicit value must be positive and fit a TOML integer. Policy canonicalization and `policy.Desired` retain the resolved minimum, so changing it changes the policy and desired hashes. `Desired.CanonicalBytes()` resolves an omitted zero Go field to the same default without mutating its input. Known free disk at or above the minimum is sufficient. Known free disk below it produces `insufficient_disk` at `free_disk_bytes`; unknown or unsupported disk produces `unknown_facts` or `unsupported_target` at that field. Every disk conflict has no changes, including for an otherwise no-op plan. This minimum is a reserve floor, not an image-size estimate or a promise that later writes cannot run out of space.

The planner uses `plan.Image`, separate from inventory's `target.Image`. Its fields serialize in order `digest`, `platform`, `manifest_digest`. `digest` names the exact index digest pinned in the desired image, or the single-image digest when no index exists. `platform` records OS and architecture. `manifest_digest` is an explicit `target.Observation[string]` for the selected platform manifest. Its only accepted forms are `{"status":"known","value":"sha256:<64 lowercase hex digits>"}` and `{"status":"unknown"}`. Missing status, absent/unsupported status, a known observation without a valid digest, and an unknown observation with a value are input errors. The same shape and validation apply to committed release images, pull-image changes and image diffs. Unknown is valid preview evidence, never apply authority. The pure planner never fetches a manifest or infers its digest from the index digest. For a single-image pin, a verified manifest digest can equal the pin. Missing metadata or a different digest is an input error, not permission to resolve an image online. A platform mismatch produces a conflict. Secrets bind to the highest positive numeric version with the exact name `brine.<app>.<ref>.v<n>` in that app's inventory. Bindings include the environment name, logical reference, immutable Podman name and Podman ID. No secret values are accepted or resolved. Precreated secrets can live in an app inventory record with no committed release in `BrineState`.

Running-app inventory verifies the container's running state, exact name, systemd ownership label and image ID against the unit's selected manifest pin and index pin. Running and stopped observations share the local stored-image verifier. Collection is fully local and never requests a registry manifest. Repository-qualified local digest associations must prove both pins against the same image ID and platform. This covers both single-manifest pins (identical index and selected pins) and multi-platform index/platform aliases. It keeps a healthy app's image observation independent of registry latency and of the different request and detached-worker time budgets. If the index association is missing, inventory remains unknown even when a registry manifest could resolve it; insufficient or contradictory local evidence stays unknown. Image lookup never treats a generated unit comment or committed release as measured image evidence.

Stopped-app lifecycle inventory requires an exactly inactive Brine-owned container unit, validated pinned index/manifest references and platform, and local Podman image lookups whose stored IDs, platform and repository-qualified digest associations agree. The stored primary digest need not equal the lookup reference: index and platform pins may alias the same image. If local metadata does not retain the index association, inventory remains unknown without contacting the registry. Unrelated repositories or unresolved/contradictory pins remain unknown. A retained container must be stopped and agree with the unit name, systemd ownership label and stored image ID; a proven absent container is also allowed. Transitional, failed, contradictory or unreadable evidence remains unknown. The validated unit's loopback publication retains its allocation without claiming a live listener. Any foreign listener on that port conflicts; an inactive unit cannot claim ownership of a listener. Start and repeated stop plan against these independently observed facts and still revalidate artifact/image/port agreement with the committed release at apply preflight.

Port allocation keeps an existing app port, even when a later policy range changes. Otherwise it selects the lowest policy-range port absent from listeners, used ports and all app reservations. No-op requires a matching committed configuration fingerprint, the expected image, the app's container unit and Caddy file, and unchanged recorded artifact hashes. The previous configuration fingerprint is computed from the committed release, never from the new desired input. A secret-only record with no committed release permits creation only when it claims no unrelated runtime or Caddy artifacts. Recorded artifact drift conflicts.

Changes have typed payloads in this order: allocate a port if needed, pull and verify the image, bind existing secret versions in environment-name order, render Quadlet, stage the complete next Caddy generation, restart the app. The Caddy payload preserves every unrelated file and replaces only the owned app file. Before staging any whole-generation change, the planner checks every committed Caddy artifact against the selected generation and live file observations, including apps not being changed. A missing file, changed hash, wrong live app association or changed served domains produces an artifact-drift conflict with no changes. Matching committed files and unmanaged files remain in the preserved set. Staging is intent, not publication. Later apply phases own whole-config validation, quiescing, health checks, activation, publication and rollback. A conflict has no changes.

Fingerprints use lowercase `sha256:<hex>` over compact Go `encoding/json` output. There are no maps in hash material. Set fields sort on defensive copies. Desired domains sort lexically; desired environment and secret entries sort by environment name. Snapshot apps, units, secrets and Caddy files sort by name; used ports sort numerically. Live Caddy files sort by identifier and their normalized domains sort lexically. Port owners sort by port, app, process and unit. Brine releases sort by app; previous desired sets use the desired sort order, units sort by name and secret bindings sort by environment name. Diagnostics sort by code then field and duplicates collapse. Changes retain execution order.

- `DesiredHash` hashes exactly `policy.Desired.CanonicalBytes()`, without a trailing newline. This includes the normalized app, policy version, policy hash, port range and resolved minimum free disk bytes.
- `ConfigHash` hashes the JSON object with fields in order `desired`, `image`, `port`, `secrets`. `desired` is the canonical desired JSON object, not an encoded string. The other fields contain the expected image including the selected platform manifest observation, selected host port and ordered immutable secret bindings. The same computation over `CurrentRelease.Desired`, image, host port and secret bindings reconstructs the previous committed fingerprint for no-op comparison.
- `Hash` hashes the JSON object with fields in order `desired`, `snapshot`, `brine_state`, `plan`. The first three are canonical JSON objects. `desired` is the same input used for `DesiredHash`. `brine_state` includes its target binding, generation and every committed release field, including previous normalized configuration and artifact digests.
- `snapshot` is an explicit decision-fact projection of the validated, sorted inventory, not the complete `target.Encode` result. Its fields appear in the order listed below. Included observations retain their exact status and value, except that free disk becomes a predicate. App ownership observations are scoped to the planned app; other apps retain the port observations used for admission.
- `plan` is the complete output with its `hash` field set to the empty string. It includes schema, kind, app, target identity and host-key fingerprint, observed generation/status, policy version/hash, desired/config hashes, expected image/platform and selected platform manifest observation, host port, secret bindings, ordered changes, the optional typed `diff` and diagnostics. The final output replaces the empty field with the computed fingerprint.

The snapshot projection hashes these facts:

| Field | Exact hash material | Reason |
| --- | --- | --- |
| `schema_version` | Inventory schema version | Binds the meaning of the facts. |
| `identity` | Target ID and full host-key fingerprint | Prevents reuse on another host. |
| `os` | OS ID and version | Binds reference-platform support. |
| `arch` | Architecture | Binds target and image compatibility. |
| `versions` | Full systemd, Podman, passt, Caddy and Litestream observations | Binds installed versions and observation status. Optional Litestream still remains an exact dependency fact. |
| `cgroup_v2` | Capability observation | Binds runtime readiness. |
| `runner` | User and linger observations | Binds the execution identity and boot behavior. |
| `generation` | Control generation observation | Detects committed control-state changes. This is a decision counter, not a volatile usage counter. |
| `caddy_config` | Observation, selected generation, every file name and full file hash | Detects route-artifact drift and preserves unrelated files. |
| `apps` | Outer observation and every app's name and allocated-port observation; only the planned app also includes image digest/platform, Quadlet name/hash and secret name/ID observations | Binds the planned app's ownership, image and artifacts, while other apps contribute port admission facts only. Their committed reservations and domains remain bound in `brine_state` and routing facts. |
| `used_ports` | Observation and the port-admission projection described above | Binds relevant allocation conflicts without unrelated client-socket churn. |
| `live_caddy_files` | Observation and every file identifier, app association and served-domain observation | Binds live routing ownership, including unmanaged imports. |
| `port_owners` | Observation and each TCP listener in the same port-admission scope, with port, app association, process name and unit name | Requires affirmative listener ownership. |
| `sufficient_disk` | Observation with the same status as `free_disk_bytes`; when known, value is `free_disk_bytes >= desired.minimum_free_disk_bytes` | Binds the disk safety decision without treating harmless byte fluctuations as drift. |

Raw `free_disk_bytes` and optional app `unit_active` are volatile measurements. Raw disk bytes and unit activity are not hash material. Other apps' image, unit and secret observations are also excluded because they do not decide this app's effects or admission. The planned app retains those observations, including their unknown status, for deployment, lifecycle and removal plans. A change to its image, allocated port or owned unit hash still changes the plan hash and refuses stale apply. There are no snapshot timestamps, uptimes or usage counters. Control and Caddy generations remain hashed exactly because they identify state changes. Inventory and retained offline inputs still contain the raw disk measurement for inspection; the plan hash authenticates its decision class, not its exact byte count. Changes within either sufficient or insufficient disk class preserve the fingerprint. Crossing the minimum changes the fingerprint and, below the minimum, produces a conflict.

The Quadlet desired payload has an empty `environment` array and a separate sorted `environment_keys` array. Literal environment values appear in the transient input hash material but never in the returned plan. Changing a literal still changes the desired/config/plan hashes. Canonical plan serialization adds one terminal newline, which is not hash material. Both `ConfigHash` and `Hash` bind the manifest observation status and, when known, its full digest. Changing the manifest digest or changing unknown to known changes both hashes. Observation pointer identity is not hash material.

### Plan presentation JSON

`internal/planview.JSON(plan.Plan)` returns the compact JSON value for a future CLI envelope's `data` field. It does not write an envelope, ANSI styling, or a trailing newline. This is a redacted presentation, not the canonical plan file or hash material. The plan hash still identifies the original immutable plan. Offline provenance and not-applyable status remain the caller's responsibility.

Top-level fields appear in this order: `schema_version`, `kind`, `app`, `target`, `observed_generation`, `policy_version`, `policy_hash`, `desired_hash`, `config_hash`, `image`, `host_port`, `secrets`, `changes`, optional `diff`, `conflicts`, `hash`. Their types match the plan model except for the redacted arrays below. Empty arrays are `[]`, never `null`. Index and known platform manifest digests remain complete in JSON. Unknown platform manifests retain `manifest_digest: {"status":"unknown"}` without a value.

- `secrets` contains only `environment` and logical `reference`, in that field order. Entries sort by environment name, then reference. Podman IDs and immutable version names are omitted.
- `changes` retains the planner's execution order. Each entry starts with `kind`. Optional nonzero fields follow in the fixed order `host_port`, `image`, `environment`, `reference`, `container_port`, `environment_keys`, `domains`, `previous_generation`, `next_generation`. Empty optional arrays are omitted. Each change includes only the fields relevant to its kind. Secret bindings contain names only; Quadlet changes contain the container port and sorted environment keys, never values; routing changes contain sorted domains, host port and generation numbers. Preserved Caddy file contents and artifact records are omitted.
- `conflicts` contains `code` and `field`, in that order. Entries sort by code, then field. No raw errors or host command output are included.

`internal/planview.Human` renders the same projection through the supplied `internal/ui.Theme`. Callers select a plain theme for non-terminal output and honor `NO_COLOR` when selecting a terminal theme. Lines wrap at the requested width, capped at 80 columns, including at 40 columns. The terminal UI review wraps the same lines at the terminal width, so scrolling reaches every change before the confirmation. Every human plan shows `Platform manifest` as a shortened known digest or `unknown`. Image diffs show the manifest alongside the index and platform. Index and platform manifest digest abbreviations use at least 12 hex digits and extend until distinct from other digests in the presented plan. They identify an image within this output, not across a registry. JSON retains the full digest for exact identification. Control characters in human labels are replaced with spaces.

### Typed configuration diff

`plan.Plan.diff` compares desired settings against the previous committed release from `BrineState`, not guessed runtime settings. It is absent for no-op and conflict plans, and for updates that change only policy metadata. Creation records additions with `from: null`. Fields appear in order `image`, `domains`, `host_port`, `container_port`, `resources`, `health`, `environment`, `secrets`. Unchanged optional fields are omitted. The complete diff is part of the plan hash material and both renderers use it directly.

Scalar changes have `from` and `to`, in that order, with the original typed image/platform, port, resource or health structures. Domain changes have sorted `added` and `removed` arrays. Environment changes have sorted `added`, `removed` and `changed` arrays containing keys only. Values are compared transiently; neither old nor new values are retained in the plan. The diff's always-present `secrets` array sorts by environment name. Each entry has `environment`, `from`, `to`; secret versions contain only `reference` and `version_name`, never Podman IDs or secret values. A removed secret has `to: null`.

Human output orders configuration changes by the fields above, then lists operations in planner order. It uses `+` for additions, `~` with `old -> new` for changed scalar settings and secret names/versions, and `-` for removals. Domain additions and removals stay distinct rather than pairing unrelated names. Environment lines say added, removed or changed without values. Routing generations show their recorded old/new values. No literal environment setting is available in a serialized plan; a future apply implementation must obtain the normalized desired configuration from authorized control state and verify its hash before constructing runtime artifacts.

The target identity, observed generation and policy version/hash are explicit preconditions for a later apply under the host lock. Planning records and fingerprints these preconditions; it does not implement freshness checking or authorize mutation.

### Connected apply validation

Freshness uses replan-and-compare under the host mutation lock. Apply loads the stored canonical plan and exact normalized desired input, collects live inventory, and loads the host's current operator policy and `plan.BrineState`. After verifying the desired input against that policy, it reruns `plan.Build` and proceeds only when the resulting hash equals the recorded plan hash. A mismatch is a stale-plan refusal in exit category 5, not permission to replace the plan. The store verifies `DesiredHash` and a separate digest of the canonical plan bytes on save/load. Those checks detect changed stored bytes; they do not prove freshness or operator authorization. Control schema 10 also retains the exact canonical decision-input document used to compute the plan hash, atomically with the plan. It contains normalized desired input, projected snapshot facts, committed release state and the unhashed plan. The input document is private control data, bounded to 16 MiB, immutable and verified against the plan hash on load. It is not a public presentation or a replacement for fresh inventory.

When a detached preflight detects changed canonical plans, it records a `plan_drift` event before refusing effects. Its payload contains `paths`, `changed` and `truncated`. Paths contain only schema-owned field names and numeric array indices. Dynamic map keys, all old/new values, host paths and literal settings are omitted. At most 24 paths of 160 bytes each are reported within the existing 4096-byte event limit; `changed` counts all differing fields and `truncated` reports omitted paths. The existing failure state and `stale_plan` event remain unchanged. Diagnostic failures do not authorize effects. Planning and preflight compare the same bounded capacity and admission facts used by the hash, not raw reporting measurements.

Changes to ownership, versions, ports, generations, artifact hashes, secret versions, image evidence or policy require a new plan. Disk-byte fluctuations alone do not require replanning while the sufficient-disk predicate and its observation status remain unchanged. Crossing below the recorded policy minimum refuses before mutation.

Under the host mutation lock, connected apply must refuse a plan whose selected platform manifest digest is `unknown`, before any runtime mutation. A connected planner must resolve and verify the index digest, selected platform and manifest digest, then record a new immutable plan. Apply must verify both digests and platform against the runtime or registry evidence. `podman inspect` reporting the index digest alone does not verify the selected platform manifest. Apply must not fill in an unknown digest or silently rehash an existing plan. Offline envelopes remain non-applyable even if a caller supplied cached known manifest metadata. The connected host composition implements this check before calling the executor.

### Offline plan files, schema 1

`internal/planfile.New(plan.Input, Metadata)` computes an offline plan without I/O or a clock. The opaque `Offline` type owns its bytes and exposes constant `Applyable() == false` and `Reason() == "offline"`. It has no approval transition, writable provenance fields or conversion to apply authority. `Plan()` returns a defensive copy of the pure intent, not an authorization. The zero value cannot be written.

The JSON envelope contains `schema_version`, canonical `plan`, `hash`, `applyable: false`, `reason: "offline"`, `snapshot_identity`, `snapshot_generation`, `inputs` and `metadata`. `inputs` retains the supplied normalized desired configuration, complete snapshot and caller-supplied committed release state so readers can rerun `plan.Build` and verify its existing hash contract. This is offline evidence, not a client control database. The envelope does not change the planner fingerprint. `metadata` contains required caller-supplied `created_at` and `tool_version`, outside that fingerprint. Creation times serialize in UTC. A different timestamp or tool version preserves the plan hash but makes different file content, so a same-name rewrite refuses it rather than discarding either creation record.

`Read` and `Write` require caller-controlled paths and directories. They are not hardened against an attacker replacing directory entries during pathname-based operations. `Write` requires an existing directory and uses `<lowercase hash hex>.plan.json`. It writes a mode-0600 temporary file in that directory, fsyncs and closes it, then publishes atomically without replacing an existing name. Linux uses `renameat2(RENAME_NOREPLACE)`; other platforms use a same-directory hard link and remove the temporary name. The directory is fsynced after publication. Identical bytes in an existing regular mode-0600 file are idempotent. Different bytes, symlinks or unsafe file modes produce `ConflictError`. Prepublication failures remove the temporary file. A directory-sync error after publication leaves a complete file and returns an error; an identical retry is safe. Unsupported no-replace publication fails closed rather than falling back to overwrite-capable rename.

`New`, `Decode`, `Write` and `Read` share the 16 MiB limit on the exact bytes persisted, including the terminal newline. `Decode` checks both input size and canonical output size because JSON escaping can expand content. It rejects duplicate keys, unknown fields, noncanonical field-name casing at every nesting level, trailing JSON, unknown envelope or plan schemas, absent or forged offline markers and missing creation metadata. It recomputes the plan from the retained inputs and compares the complete canonical plan, hash and snapshot bindings. `Read` also verifies the filename. Corrupted content returns `IntegrityError`; unknown versions return `SchemaError`; malformed input returns a fixed `DecodeError` that does not echo values. The schema accepts secret references and immutable version IDs, never a secret-value field. Literal environment settings remain governed by the existing spec and policy contract; the file layer does not guess whether arbitrary text is a credential. No file checksum authenticates creation metadata, and these files never grant permission to apply.

Use a small SQLite control database **on the target**, owned by the runner user, for plans, releases, operations and append-only ordered events (D1). Clients keep only target configuration. It is **separate** from app SQLite databases and needs its own recovery story. Use a bounded connection pool, transactions around local state only, and migrations. Use a maintained SQLite Go driver.

A deployment writes intent and operation state durably *before* changing files, Quadlet units, containers or proxy routes. Each tool boundary has a typed adapter with bounded outputs and timeouts. Acquire a per-host lock **before** checking plan freshness; one mutation per target. Reconcile observed state after crashes: neither subprocess exit status nor client timeout alone proves an external change succeeded or failed.

### Target control store

`internal/store.Open(stateDir)` opens `control.db` in an existing private runner state directory. The Linux-only store refuses a symlink database or lock file. Before opening SQLite, the store securely opens or creates the database, WAL and shared-memory files without following symlinks, verifies effective-user ownership, and enforces mode 0600. It also verifies state-directory ownership and enforces mode 0700. Foreign-owned files or directories refuse. The pinned pure-Go driver is `modernc.org/sqlite` v1.60.1, so Linux amd64 and arm64 builds need no cgo. Each connection enables WAL, `synchronous=FULL`, foreign keys and a 5000-ms busy timeout. The pool holds one connection. Read-only opens wait the same 5000 ms for a SQLite lock, because the last connection to close holds the database's exclusive lock while it checkpoints the WAL: a status poll can meet it as the operation's worker finishes. Immediate transactions serialize local writes across processes; no transaction performs runtime, network or filesystem-adapter operations.

The control store holds plans, typed operations, ordered events, immutable releases and current/previous release pointers. Planless reconciliation receipts have `kind=reconcile`, empty app/reference fields and a NULL plan reference. Secret assignments have `kind=secret_set`, app/reference identity and a NULL plan reference. SQLite enforces immutable operation identity. Brine opens only the schema version its binary supports. A store from an older build moves forward only through `brine upgrade`, which applies the ordered Go migrations in `internal/store/migrate.go`, one transaction per step, each setting `PRAGMA user_version`. Migrations keep every row. Plans store canonical plan bytes, their content digest, exact normalized desired bytes with literal app settings, and `DesiredHash`. Plans store immutable secret version references. Save/load mismatches return `store.IntegrityError`. An existing plan ID can only be reused with matching content.

The shared `internal/ops` package owns `State`, `Operation`, `Event` and `Release`; `internal/store` exports aliases. Every method takes `context.Context` first. `SavePlan(ctx, plan, desired)` returns a plan ID. `LoadPlan(ctx, id)` returns `plan.Plan`, verified `policy.Desired` and an error. `CreateOperation(ctx, ops.Intent, requester, idempotencyKey)` returns an operation, an existing flag and an error. The requester comes from trusted host code. An idempotency key is unique per requester and cannot be rebound to another operation kind, deployment plan or app-scoped secret reference.

`SetOperationState` enforces `ops.CanTransitionFor(kind, from, to)` in both Go and SQLite. An identical state retry is a no-op. `TransitionOperation(ctx, id, from, to)` compares the current state to `from` and applies a legal transition in one transaction. A mismatch or illegal edge returns typed `ops.StateConflictError` with `Current` state and the `ops.ErrStateConflict` sentinel and changes neither the record nor its events. Competing launch and execution code uses this conditional method rather than a read followed by an unconditional state update. `FailOperation(ctx, id, from, to, failure)` appends a `failure` event and applies the same conditional transition in one transaction; on a state conflict it writes neither. Worker start refusal and reconcile settlement use it, so the losing writer adds no event. Reconcile then reports the winner's state with action `unchanged`. Every transition and its state event commit together. `launch_unknown` records an uncertain launch; reconciliation must inspect it rather than automatically relaunch. Terminal states cannot transition. Verified no-op plans can go from `preflight` to `succeeded`. A known failed commit can go from `committing` to `rolling_back`; an unknown outcome goes to `recovery_required`.

`AppendEvent` assigns the next per-operation sequence in a transaction. It refuses `state` events; only a checked store transition can write them atomically with its state change. Non-state event kinds cannot carry a `State` field. SQLite refuses event updates, deletions and sequence gaps. Payloads have a 4096-byte limit and closed, exact-case schemas for `state`, `step`, `failure`, `launch`, `secret_version` and `recovery_blocker`. A `recovery_blocker` event belongs only to a deploy or resolve operation and never names that operation or its own app. A secret-version event must match its secret operation's app and reference; deploy operations cannot emit it. Duplicate fields, arbitrary text, logs, environment values and secret values refuse. `EventsAfter` returns ordered cursor pages of at most 1024 events. `GetOperation` and `ListUnfinished` support polling and startup reconciliation; the latter excludes all terminal states, including `recovery_required`.

`CommitRelease` atomically inserts immutable artifact history and advances current/previous pointers. An identical release retry never rotates those pointers, including a late retry for an older release. Release records reference their plan for the verified desired configuration. `CurrentRelease`, `PreviousRelease` and `LoadBrineState(ctx, targetIdentity, generation)` read a consistent transaction. The reconstructed state has the exact `plan.BrineState` shape with a non-null, app-sorted release array. It refuses releases bound to a different target identity.

`AcquireHostLock(ctx)` opens the fixed `mutation.lock` beside the database and acquires kernel `flock` before freshness checks. Its returned `Lock.Release()` is idempotent. Cancellation bounds waiting. The kernel releases a dead process's holder immediately, including after SIGKILL; no PID reuse, boot-ID check or lease-expiry heuristic is needed. The lock file is never unlinked. The lock remains independent of connection or store lifetime.

## Release behavior

For MVP accept brief interruption: pull/verify a new image, stage immutable release/unit material, announce maintenance, ensure old writer stopped, activate new release, start service, check direct and routed health, publish route, record success. Maintain previous known-good immutable artifacts. If safe, restore previous app release on failure; if migrations or data compatibility make rollback uncertain, stop and mark `recovery_required`.

Use state labels such as `queued`, `launch_unknown`, `preflight`, `preparing`, `quiescing`, `starting`, `checking`, `committing`, `rolling_back`, `succeeded`, `failed`, `rolled_back`, and `recovery_required`. Persist ordered events with monotonically increasing per-operation sequence IDs. Do not perform network or host operations inside a long SQLite database transaction.

**App rollback never rewinds SQLite.** v1 does not perform uncontrolled startup migrations or auto-restore databases. Background/worker overlap is not supported yet.

## Runtime ownership and authorization

Enroll each host with affirmative operator action and a read-only inventory. Refuse conflicts with existing software, ports, domains and volumes; never uninstall other software because a plan mentions a proxy (D4). Use a dedicated rootless Podman service user and systemd user units. Test Quadlet install/reboot semantics on the pinned distribution, not merely against a local mock.

Caddy is the host's packaged service. Brine owns only its generation directories under `/etc/caddy/brine/`, validates the complete candidate config before each change, reloads through a polkit-scoped `systemctl reload caddy.service`, serializes changes, detects drift by hash, and preserves all unrelated site configuration (D4). Apps never reach the admin API. Before publication, generation directories explicitly receive mode 0755 and generated app route files 0644 so the separate Caddy service account can read them even when the writer's umask is 0077. Complete root candidate files stay private 0600 because they may contain unrelated operator configuration; detached jobs retain their private umask.

A failed deployment restores the previous route generation with the main Caddyfile that is on disk at that moment. Caddy validates and adapts the two together before the reload, so an edit since the previous publication doesn't block the restore. If that validation fails, or an app file in either generation changed, the operation ends in `recovery_required`.

Rootless does **not** mean safe for an untrusted agent. A deployment identity that can SSH freely and control Podman can bypass Brine checks and can alter its own app data. Autonomous production mode requires an operator-owned policy and the restricted dispatcher (`brine host serve` as a forced SSH command, D1), whose permissions exclude root, host deletion, raw Podman/Caddy control and cloud teardown.

## Database and recovery

SQLite data, WAL and related files live in durable per-app directories independent of release images. Run **one independent Litestream replicator per database/destination** (matching a tested Litestream release), with separately scoped S3-compatible storage credentials and destination paths. Replication is asynchronous and may lose recent writes when the VPS dies. Do not start competing replicas writing the same destination.

`restore test` submits a `mutating` metadata-write `restore_test` job through
the narrow metadata submitter with explicit enrollment authorization and a short
launch lock; its detached worker runs isolated without taking the host mutation
lock. It writes into a new isolated directory or disposable fixture, checks `PRAGMA integrity_check`, verifies expected application invariants and reports recovery-point information if available. It **never overwrites the production DB**. Until it ships, live restore stays an explicitly approved operator runbook; after that it is the policy-gated `restore live` plan (D8). Database storage or backup deletion is never part of image cleanup.

## Persistent data and replication

**SQLite foundation; lifecycle and physical evidence remain open.** D11 governs the implemented identities, observation, preparation, replication and isolated verification below. Existing schema-1 stateless apps remain valid.

Database declarations, bindings, schema evidence, restore points and receipts
use concrete SQLite records. The app declaration defaults to SQLite. Explicit
`engine = "sqlite"` produces the same normalized input and plan. Other engine
names are rejected at the spec boundary.

SQLite observation, snapshot capture and isolated restore use fixed adapters with
bounded work. The operation owner checks the fence, writer quiescence, journal
and exact source identity before using those adapters.

### Definition and typed identities

~~~toml
[runtime]
uid = 10001
gid = 10001

[[databases]]
name = "main"
persistent_root = "/srv/brine-data"
mount_path = "/data"
filename = "app.db"
backup_destination = "primary"
sync_interval = "1m"
~~~

Per-database `sync_interval` is a positive Go duration string, default `1m`. Operator `[backup]` sets `min_sync_interval` (default `10s`) and `max_sync_interval` (default `1h`). A spec interval outside these inclusive bounds produces a clear `backup_cadence_denied` plan conflict, not a parse or policy rejection. The operator separately sets `snapshot_interval` (default `6h`), bounded by `min_snapshot_interval` (default `1h`) and `max_snapshot_interval` (default `24h`). Invalid or unordered operator bounds refuse policy parsing. Canonical desired state and plans carry the effective durations for the replica renderer. Litestream `monitor-interval: 1s` and `checkpoint-interval: 1m` remain fixed, not configurable. The approximate loss window is `sync_interval` plus upload time, not a durability promise; during upload failure the recovery-point bound is unknown.

An admitted sync/snapshot-only change is a `revise_replica` lifecycle. It preserves the application unit, route, port, image, secrets and replica epoch. Each exact config is published at its content-addressed immutable path; the stable control socket and lifetime-lock inode do not change. A durable per-binding cursor records pending storage, config publication, stop intent, observed stop, binding commitment, start intent and observed activation. Service replacement and the append-only binding revision commit run under the lifetime lock, and fresh replica permits gate activation. Unknown stop/start attempts are inspected, never reissued. A held fence permits only storing the pending revision: no config publication, binding activation or replica/app restart occurs until safe resume. Successful activation commits only release metadata so an unchanged cadence is subsequently a no-op. This is activation evidence, not remote durability evidence.


`spec.App` gains `Runtime *RuntimeIdentity` and `Databases []Database`; `RuntimeIdentity` holds `UID uint32` and `GID uint32`. `Database` holds typed `DatabaseName`, `PersistentRoot`, `ContainerMountPath`, `DatabaseFilename` and `BackupDestinationRef`. Runtime is required for databases, UID/GID are 1..65535, and every database writer uses those identities. Database names/destination references are 1..63 lowercase ASCII letters/digits/hyphens, starting with a letter. Filenames are one 1..128-byte ASCII basename, start with a letter/digit, and allow letters/digits/dot/underscore/hyphen, except `.` / `..` and names ending in `-wal`, `-shm`, `-journal` or `-litestream`. No slashes, interpolation, control characters or symlinks. At most 16 databases; names are unique. Mount paths are clean absolute POSIX directories; refuse root, overlapping mounts and system/secret/runtime paths (`/proc`, `/sys`, `/dev`, `/run`, `/etc` and their descendants). `persistent_root` exactly matches an authorized policy entry, not an arbitrary descendant. Database filename/mount identity changes on an existing database refuse pending an explicit data move design. Migrations are separate plans, never deploy side effects.

`policy.Desired` carries the normalized runtime and databases in canonical bytes and `DesiredHash`. Add `backup_destinations` to root-owned policy as typed records containing `reference`, HTTPS `endpoint`, explicit `region`, `bucket`, `base_prefix`, `path_style`, `credential_ref`, and protected lifecycle-verification identity/freshness. No credential value or parent API token is policy/state. Plans bind the destination record/hash, selected root and quota observation. Refuse unknown destinations and unverified filesystem/mapping/retention facts.

`internal/data` owns validated identities/layout and containment. `AppIncarnationID`, `DatabaseID`, `ReplicaBindingID`, `ReplicaEpochID` and `ArchiveID` are independent immutable random 128-bit IDs encoded as 32 lowercase hex characters, allocated once in the store under the host mutation lock and reused during reconciliation. They are not app names or release IDs. `DatabaseBinding` records database ID/name, incarnation, root, relative directory, mount path, filename and replica binding. `ReplicaBinding` records binding/database/destination IDs, epoch, exact remote prefix, credential version and unit/config hashes. `ArchiveRecord` records archive/incarnation IDs, original and archived relative paths, all replica epochs, removal operation, commit timestamp and retention deadline. Store uniqueness prevents live sharing of paths/destinations; archive references survive removal. Secret receipts contain references/versions/expiry only.

### Paths and units

Let `P` be the verified policy root and `S` the existing runner Brine state directory. No user request supplies the derived suffixes.

| Artifact | Fixed derived path/name |
| --- | --- |
| Live app tree | `P/apps/<incarnation-id>/` |
| Database mount source | `P/apps/<incarnation-id>/databases/<database-id>/` |
| DB and SQLite siblings | `<source>/<filename>`, `<filename>-wal`, `<filename>-shm` |
| Litestream metadata | `<source>/.<filename>-litestream/` |
| Archive tree | `P/archives/<archive-id>/` (whole former app tree) |
| Isolated restore | `P/restore-tests/<operation-id>/<database-id>/<filename>` |
| Remote prefix | `<base-prefix>/apps/<incarnation-id>/databases/<database-id>/epochs/<epoch-id>/` |
| Replica config | `S/replication/<binding-id>/configs/<config-sha256>.yml` |
| Private replica control socket | `S/replication/<binding-id>/control.sock` |
| Credential file | `S/credentials/s3/<credential-ref>/v<version>.env` |
| Lifetime lock | `S/replica-locks/<binding-id>.lock` (never unlinked) |
| App Quadlet / service / container | Existing `<app>.container` / `<app>.service` / `systemd-<app>` |
| Replica unit | `~/.config/systemd/user/brine-litestream-<binding-id>.service` |
| Executable | `/opt/brine/litestream/0.5.17/litestream` |

Directories are runner-owned 0700, files 0600, with non-symlink ownership-checked ancestors. Root selection verifies that live/archive/restore trees are on the same local filesystem; archives use journaled rename plus parent fsync, not copy-and-delete. Record/verify device and inode identities at effect boundaries. Reject state/release/credential roots and roots overlapping another policy root. Mount only `<source>:<mount_path>:rw`; never `:U`. Render explicit keep-id/User/Group and `--umask=0077`. SELinux requires approved shared `:z` labeling and verified host access; otherwise refuse. No rootless hard disk quota is promised. Report bytes/inodes, any observed operator-enforced quota, and minimum-free-space admission.

The replica unit uses `EnvironmentFile=<credential-file>`, `UMask=0077`, and fixed `brine host replica-exec <database-id> <binding-id> <epoch-id> <config-hash> <config-path> <credential-path>`. This command acquires the nonblocking lifetime kernel flock itself, repeats the read-only permit check after acquisition, securely reads the immutable credential file, and replaces itself with `/opt/brine/litestream/0.5.17/litestream replicate -config <config>` using a fresh allowlisted environment. It clears `FD_CLOEXEC` on only the lifetime-lock descriptor, so the exec'd Litestream process holds the lock until exit; all other descriptors remain close-on-exec. This is equivalent to typed `/usr/bin/flock --exclusive --nonblock <lifetime-lock>` execution, but direct calls cannot bypass the lock. It installs as an ordinary user service with `WantedBy=default.target`, has no credential/debug values in unit text, and has no app-coupled `PartOf`/`BindsTo`. App `Wants`/`After` reference the replica **service** name. Every replica-process start, including boot, automatic service restart and credential rotation, executes a fixed fail-closed permit check against durable quiescence state and the committed database/binding/epoch identities. A held fence blocks both application writers and Litestream. Missing, unreadable or inconsistent permit state refuses startup. Reconciliation does not release the fence or permit replication until the source bundle, replica configuration and intended epoch are settled. Live restore cannot restart replication against the pre-restore epoch. The generated unit invokes fixed `brine host replica-permit <database-id> <binding-id> <epoch-id> <config-hash>` before execution; the read-only internal check validates durable identity/config records without recursively taking the host mutation lock. Credential replacement cannot bypass it. Replica bindings and their control state must not be activated concurrently on multiple hosts. Host-local locks do not provide cross-host exclusion. A detected foreign owner or ambiguous destination ownership refuses replication. The config has exactly one `dbs` entry and singular structured `replica` with `type: s3`, bucket/path/HTTPS endpoint, explicit destination region and path-style setting; omit credential fields and URL shorthand so temporary session tokens use the SDK provider. Before activation, Brine strictly validates serialized config against its pinned typed model, rejecting unknown/duplicate YAML keys, malformed or nonpositive durations, unsupported fields/topology, config interpolation and `l0-retention: 0`. Exactly one DB, replica and private control socket must match the committed binding/epoch; raw app config is not accepted. Upstream permissive `yaml.Unmarshal` is not an admission check. Add typo, duplicate-key, zero-retention, missing-field and config/binding-mismatch tests. Set `retention.enabled: false`; destination lifecycle evidence must exclude object expiration. `litestream status` is explicitly local-only evidence. Neither it nor unit active proves remote durability, working credentials or a restorable point. Replica environment starts from a controlled allowlist with EC2 metadata disabled, no inherited AWS profiles/providers, and no SDK debug logging. Missing credentials refuse rather than search other stores.

The default is one operator-provisioned bucket with immutable per-database/epoch prefixes. Those prefixes identify data; provider-enforced external credential restrictions determine access. Per-app/destination buckets are optional when bucket isolation is needed. Brine does not create buckets or mint credentials and contains no provider-specific credential API.

`brine backup credentials set APP` plans a `backup_credentials_set` operation. `CredentialDelivery` carries the credential-plan ID, target/binding/destination/epoch references, policy hash, externally obtained access key/secret/optional session token and optional UTC expiry over bounded private dispatcher stdin. It is never persisted as a plan/event, echoed or logged. Host authorization rechecks scope references/policy/epoch, stores the private versioned credential file and a `CredentialReceipt` containing immutable version, received time and optional supplied expiry, and refuses stale delivery. Initial binding allocation precedes credential assignment; archive access binds archive/epoch references rather than an app-name lookup. No parent/provider management token or mint helper enters Brine.

Versioned runner-owned 0600 environment files contain `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and optional `AWS_SESSION_TOKEN`. Installing a new version changes/restarts only the replica service, retaining its database, binding and epoch. Serialize activation through its lifetime lock, verify remote access and reconcile unknown outcomes. No app restart occurs. Backup/restore admission checks supplied remaining lifetime; status reports age, expiry/renewal-needed and authentication/network failures. An external operator/script/layer renews credentials. Archive restores may require newly supplied credentials for their authorized destination. Provider scope tests prove least privilege; Brine's prefix records alone cannot prove a key's scope.

### Connected SQLite backup status

`brine restore status APP [--database NAME] --target TARGET` sends the read-only
`sqlite_backup_status` request with exact `app` and `database` fields. An empty
database selects the sole SQLite database. Ambiguous, foreign, missing or
inconsistent scope refuses. See the [SQLite backup runbook](runbooks/sqlite-backups.md).

The host factory routes status directly to a lightweight reader. It opens the
existing control store read-only without migration or a mutation runtime. There
are no SQL record, schema, permission, app, service, or live-data changes. SQLite
WAL/SHM bookkeeping is the existing read-only connection's narrow filesystem
exception. Missing stores and credential directories are never created. Private
dry-run scratch is operation-owned and disposed, including its safely empty
operation-created parent, on success, failure, and cancellation.

The operation has a shared 60-second host budget. The actual transport adds the
existing request, cleanup, and SSH margins. No unrelated deadline changes. The
signed epoch listing has a 15-second child budget. The pinned Litestream remote
dry-run has 30 seconds and returns only its exact selected TXID. These are two
logical probes, not a promise of two HTTP requests. Child timeout yields typed
partial facts before the overall deadline. Caller cancellation remains failure,
not a successful degraded report. Provider diagnostics and credential values
have no output representation.

The response includes engine, app, database and binding/epoch identities,
observation times, replica service state, closed remote-access class, remote
watermark state, exact credential version and supplied expiry, remaining lifetime,
renewal-needed within 20 minutes, lifecycle evidence times/freshness, held fence
owners, and existing independent verification history. Known missing, expired,
or unreadable credentials skip both probes. Committed replicas use only their
exact delivered credential version. Uncommitted reservations can report the
newest delivered version in that exact binding/epoch scope without activating it.

A running process, successful listing, dry-run watermark, or uploaded point alone
is not durability. `last_verified` selects the newest retained successful
restore-test or initialization verification receipt in the selected scope. Its
original verification time and source remain historical, even if old. No U3
preparation table is assumed. Local position and position distance are null, and
loss is `unknown`. There is no placeholder local-position adapter, invented zero
lag, or implied count of application commits. `observed`, `unverified`, and
`degraded` describe observations only, not a durability guarantee.

### Fenced SQLite preparation

`brine restore prepare APP [--database NAME] [--supersedes PREPARATION_ID] --target TARGET`
sends the mutating `sqlite_prepare` request with exact `app`, `database`,
`supersedes` and `idempotency_key` fields. Unreleased SQLite sources additionally
require the optional pair `declaration_plan_id` and
`delivered_credential_version`, exposed as `--declaration-plan PLAN_ID` and
`--credential-version N`. The version is a positive JSON uint64 no greater than
9223372036854775807. Null, duplicate, partial, fractional or invalid selectors
refuse. Committed sources reject the pair. A supersede may inherit it through
its protected producing lineage; abandon accepts neither selector.
`brine restore abandon PREPARATION_ID`
sends `sqlite_prepare_abandon` with `preparation_id` and `idempotency_key`.
Unknown fields refuse. Both return an accepted detached operation; the CLI
waits for its `sqliteprep.Receipt` unless `--no-wait` is given. The host derives
the preparation ID from the requester, selected database, predecessor and
idempotency key, so a retried admission reaches the same operation. Supersede
and abandon admit only the preparation's own app, database and requester.

The task runs the single `sqliteprep` state machine with the protected store
journal; no generic shell or SQL port exists. Prepare stops the app's writer
unit and, when the mode requires, the replica unit. It never starts, restarts
or execs into either, activates credentials or deletes remote objects. Fresh
preparation takes the replica's own sync barrier when a committed replica is
running and proven to hold its lifetime lock, otherwise one create-only
snapshot upload (one conditional create plus the expected 412 check). Every
point is restored in a private workspace that is disposed before the receipt is
recorded. Completion and abandon recheck the retained stopped source inside
their store transactions. Success leaves writers and replica stopped under the
original fence; a ten-minute point admission lifetime, clipped by recorded
retention, never releases it. Abandon checks the stopped source against its
recorded baseline, releases only the original fence and starts nothing. If a
live preparation failed before the replica stopped, abandon records a durable
local stop intent before stopping the freshly proven owned writers and replica.
That path needs no credentials, barrier, upload or remote request. A stop intent
is a claim: an unknown stop or lost reply remains `recovery_required`, and a
same-key retry does not repeat effects. A new explicit abandon can recover it.
An already recorded stopped baseline with a restarted unit refuses before claim.

Source checks retain no-follow descriptors and rewalk the absolute root and its
ancestors to detect replacement. Writer stops require the committed rendered
unit, the loaded unit's exact provenance and the running process's own cgroup.
Foreign or replaced units refuse. Host observation runs outside control-store
write transactions; completion rechecks only retained physical source handles.

While a preparation fence is held, the existing writer and replica startup
permits refuse, including at boot. After abandon, units start only through the
next explicit start, deploy or boot; there is no separate stopped-desired-state
record and no promise of staying stopped across later reboots.

`restore test --point PREPARATION_ID` admits a completed SQLite preparation by
its retained origin source (a reverify successor resolves to the origin point),
schema, declared checks, coverage cutoff and exact delivered credential version
before the ordinary committed and writer-schema gates, and bounds possible loss
by that cutoff. A preparation of another app or database, an incomplete
preparation or a changed current binding refuses rather than falling back.
A successor can reuse the verified upload of an interrupted preparation. The
interrupted preparation itself stays incomplete, also after an abandon.
An unreleased source requires its exact retained declaration plan, measured
allocation, settled initialization history and selected real credential delivery.
The declaration and delivery host identities must independently match the fresh
host identity; the destination digest remains a separate fact. Preparation checks
the current parsed policy and the exact packet under the host guard before claim.
Credential lifetime must cover the original remaining preparation budget, not a
budget shortened to its own expiry. No latest-delivery selection or credential
activation occurs.

Successfully initialized data without a release uses a new stopped snapshot and
its declared schema checks. Earlier settled `not_initialized` attempts are allowed;
the unique successful initializer must explain the writer history. Reconciliation
never rewrites an original terminal outer task. Qualified allocated absence needs
no writer or writer-start history and a complete empty-directory census under the
original root/directory handles. It produces real SQLite bytes only in private
staging, persists coverage intent before upload and verifies the remote empty
snapshot. The live directory stays empty. Future writer compatibility is unchanged,
and undeclared staging invariants remain unknown.

Unpublished writers and replicas must have no installed artifacts, loaded units,
processes, jobs, cgroups or overlapping containers. This branch observes absence
and never stops a service. Held source and negative-history checks repeat at claim
and atomic completion. Local abandon uses protected producing references and
current local permission without reading a credential packet or requiring fresh
remote evidence. Historical successful source reads survive consumption, retirement
and recreation without fresh admission. Ordinary latest/TXID restore and startup
remain committed-only. These local software paths do not establish physical host
or provider acceptance.

### State transitions and restore evidence

Deploy/update/rollback preserve incarnation/data/binding and may leave replication running. Removal/live restore require independent app-writer and replica-process/lock quiescence, not `systemctl stop` exit alone. Before freeze, verify a fresh remote restore point covering the recorded marker/TXID. Unknown upload/stop/swap outcomes enter reconciliation. No retry starts a competing writer. Archive retention begins at committed removal, lasts 30 days and is keyed only by archive ID. Recreation never reuses its incarnation or replica prefix. Purge/expiry recheck all live path and destination references immediately before deleting local archived data. They never delete remote backup objects or prefixes; Brine has no provider-delete authority. Local metadata and all recorded remote epochs stay bound to that archive.

An archive must distinguish `never_written` from initialized data. The former requires exact allocation device/inode evidence, a fresh affirmative empty observation, no application writer history and settled initialization attempts. It retains that evidence rather than claiming a remote restore receipt. Its local data retention also lasts 30 days from committed retirement; ID-only early purge still requires its own explicit reviewed plan and apply under the single enrolled identity, not an operator/agent role flag. Initialized or unknown data cannot use this exception. Initialized data needs the independently verified fresh remote restore point and restorable backup retention described above; unknown data refuses. These archive and expiry rules are execution requirements, not completed removal behavior.

The enrolled archive preparation command is `brine host archive-prepare APP --plan`, followed by `brine host archive-prepare APP --plan-id PLAN_ID`. This is synchronous preparation, not detached removal and not a remote dispatcher operation. Its immutable plan records an archive ID, the active incarnation and optional release, allocation and root/source device/inode identities, ID-derived source/archive paths, every recorded replica epoch and destination, and schema/invariant declarations. Policy, target identity and inventory generation are rechecked before claiming an attempt. Unsettled initialization, unknown ownership, replaced directories and held fences refuse.

Archive planning uses the same identity-bound filesystem evidence as persistent inventory: fresh read-only root inspection supplies ownership, filesystem, capacity and device/inode identity; the retained allocation receipt supplies affirmative POSIX-lock and durable-rename probe results from approved data preparation. Both must name the exact same root, device, inode and filesystem. Missing or incomplete probes, substituted roots and changed filesystems refuse. Planning does not rerun mutating probes or invent capability flags from inspection alone.

Preparation atomically claims one attempt per incarnation and durable per-database fences before stopping managed writers. Independent systemd PID/cgroup/job and Podman process/mount observations must affirm writer quiescence. Initialized data gets an exact upload barrier and independent isolated remote restore, or, for a never-published replica, a bounded read-only SQLite snapshot uploaded create-only and independently restored. The receipt binds the quiesced-writer cutoff to that exact remote source and verifies schema, integrity, foreign keys and declared invariants. Never-written allocations instead require fresh affirmative emptiness and unchanged allocation identities. All recorded destinations require fresh operator no-object-expiration evidence. Initialized preparation currently refuses multiple recorded epochs at planning and rechecks that support before claiming fences or stopping writers; this does not discard them from the archive plan.

Only after coverage is journaled does preparation stop and independently inspect replicas, acquire their lifetime kernel locks, and recheck writers and allocation/tree identities. It then atomically stores an immutable manifest and terminal preparation event. Intent, writer stop, coverage and replica stop have separate append-only journal boundaries. Locks are released on return, but durable fences remain held, so managed writer/replica startup stays blocked. A retained prepared manifest is historical evidence, not permission to rename without new quiescence checks. Repeating the same completed preparation reads the manifest without replaying effects. Any incomplete attempt refuses replay with `recovery_required`; pre-manifest abandonment is available below, while preparation adoption/reconciliation is not yet implemented.

Preparation itself never renames data or retires ownership. An archive attempt has two enrolled-identity exits, both addressed by immutable archive ID:

- `brine host archive-retire ARCHIVE_ID` freshly rechecks ownership, coverage, retention admission, independent writer/replica quiescence and replica lifetime locks. It journals owned route/unit cleanup, then each same-filesystem tree rename using no-replacement semantics and directory fsync. Persistent unit removal verifies exact owned rendered bytes and never touches mounted data. All cleanup prerequisites pass before intent. Rename pins private no-follow source/destination parent handles and passes only ID leaf names to `renameat2`; parent swaps cannot redirect it outside the recorded root. Exact tree/allocation identities are checked before and after movement. The final transaction retires the active incarnation and release head, retaining immutable manifests, epoch records and held old-incarnation fences. Recreation through normal reservation uses fresh incarnation, database, binding, epoch, paths and remote-prefix identities. A committed receipt records thirty days from retirement; ongoing restorable retention and credential renewal are not yet implemented.
- `brine host archive-abandon ARCHIVE_ID` freshly verifies exact ownership, source/allocation identities, schema and independent quiescence under replica lifetime locks, then atomically releases only that operation’s fences. It resolves the immutable plan without requiring a completed manifest, supports every pre-manifest preparation stage and adopts its own interrupted abandonment intent. It journals abandonment before stopping any owned writer or replica; unknown or unowned services refuse. Stale backup evidence or unrelated inventory/policy changes do not strand abandonment; current roots/destinations must still be authorized. It leaves data in place and restores normal managed startup permission, but does not start services. Resume a committed app through the ordinary start/apply workflow; a prepared-only app continues through ordinary initialization/deployment. A later archive attempt receives new archive/operation identities.

Completed matching dispositions return their retained receipts without repeating effects. Interrupted cleanup and rename still refuse ordinary execution replay with `recovery_required`. `brine host archive-reconcile ARCHIVE_ID --inspect` reads their retained journal, exact runtime artifact ownership and source/archive inode locations without changing runtime or data. Its `can_reconcile` field describes journal/artifact structure, not fresh quiescence or remote admission. `brine host archive-reconcile ARCHIVE_ID` settles only that recorded attempt under the host lock and replica lifetime locks. It independently verifies manager/process/mount quiescence at both recorded path locations, exact held fences and current incarnation/database/epoch ownership, current authorized roots/destinations and fresh retention admission. Initialized data is independently restored again from the original exact remote point; expired preparation evidence is not relabeled fresh. Current schema must still match that coverage. Never-written directories must still be affirmatively empty. Partial runtime cleanup is verified before remaining owned artifacts are removed; an uncertain route withdrawal is validated and reloaded through Caddy settlement. A rename intent admits source-only movement or archive-only adoption of the recorded inode after pinned-parent fsync, never a conflicting, missing, replaced or out-of-order tree. Final retirement repeats exact ownership checks inside its transaction. Recovery never starts or stops a service and never clears a fence. Terminal receipts are historical and do not inspect a recreated app. A cleanup intent may exit through abandonment only after fresh verification proves every recorded unit, replica artifact, route and source/allocation identity remains pristine. Any actual partial cleanup or movement is non-abandonable. Interrupted abandonment can resume only after repeating fresh ownership/schema/quiescence verification and acquiring lifetime locks. Use only an explicitly authorized disposable fixture until retention enforcement and physical evidence ship. The normal persistent removal command continues to refuse. ID-only expiry/purge remains unimplemented; these commands never delete remote objects. Local unit/fake-storage evidence is not physical archive or provider evidence.

`restore test` resolves a stored remote binding/epoch and renders a private structured config. Invoke typed `litestream restore -config <restore-config> -o <fresh-output> <config-db-path>`; the final DB path is a config selector, not a read of live DB bytes. Never omit `-o`, use `-force`, mount live data in the fixture, or substitute local metadata. Require new output and no WAL/SHM/journal siblings. Run `PRAGMA integrity_check`, require `PRAGMA foreign_key_check` to return no rows, and check fixture marker/invariants through a read-only checker; no application-supplied SQL. `RestoreTestResult` holds operation/database/binding/epoch IDs, source identity, tool version, requested restore point, recovered TXID/marker/commit time when known, observed time, integrity/invariant outcomes and an explicit known/unknown recovery-point bound. Generic production databases without a supported invariant return that check as unknown, not passed. No public listener is created.

A restore test that does not pass fails with `restore_test_failed` (exit 1). Its `error.details` and the operation's terminal `outcome.details` both name the failed check:

| `check` | Meaning |
| --- | --- |
| `source` | Nothing to restore from: an unreadable control store or record, an unknown app, database or point, an omitted `--database` for an app with several, a point or replica not yet ready, or an invalid binding or destination. |
| `credentials` | The scoped backup credentials are missing, expired or refused. |
| `restore_point` | No usable restore point: the remote backups are missing or incomplete, or Litestream or the snapshot download failed. |
| `workspace` | The private restore directory, the isolated output directory or the restored file could not be prepared or opened. |
| `integrity` | `PRAGMA integrity_check` failed on the restored copy. |
| `foreign_keys` | `PRAGMA foreign_key_check` returned rows. |
| `schema` | The schema could not be observed or is not one the test accepts; `schema` lists the `accepted_markers` and the `observed_marker` when the found marker is not accepted. A restore point accepts its recorded marker; the latest backup accepts every marker the release declares compatible. |
| `invariant` | A declared invariant failed; `invariant` gives its kind, table, column and expected and actual counts. |
| `timeout` | The test's deadline passed; `reason` names the step that failed. |
| `internal` | An unclassified failure. |

`reason` is a fixed engine token such as `ltx_plan_failed` or `invariant_failed`. Diagnostics never carry row values, object keys or credentials; only spec-declared identifiers, markers and counts appear. An invalid comparison is dropped and its check and reason kept. Clients decode diagnostics exactly at every level: unknown, duplicate or wrong-case keys and missing required fields are refused. A task that belongs to another requester or a retired app stays `policy_refused` (exit 4).

Live restore separately journals its safety restore point, quiescence, verified isolated copy, original bundle preservation and swap. It creates a new epoch with empty local metadata before replication resumes; the pre-restore epoch remains recorded for recovery. Application rollback never rewinds data.
### Schema evidence and fenced backup preparation

The schema contract adds `SchemaDefinition{Database, Marker, CatalogSHA256}` entries beside D12's compatibility declarations. Each accepted marker resolves to exactly one immutable definition; marker remapping in an incarnation refuses. `SchemaObservation` is a tagged union of `allocated_empty`, `verified_empty`, `verified_schema` and `unknown`, with database identity, observed time, marker/catalog fingerprint when known and fixed unknown reason. Reserved `brine-empty-v1` represents affirmatively empty data, not a missing-file fallback.

The observer opens only an ownership/containment-verified existing file using SQLite `mode=ro`, including its verified WAL/SHM siblings, and reads integrity/schema in one consistent transaction. The fixed `brine_schema_marker` table has columns `id INTEGER PRIMARY KEY CHECK(id=1)`, `marker TEXT NOT NULL`, `catalog_sha256 TEXT NOT NULL`, exactly one row with `id=1`, and no other columns/triggers. Validate its structure before trusting the row. Compute SHA-256 of the normative catalog serialization below, ordered by binary `(type,name)`. Exclude `sqlite_*`, the verified marker table and `_litestream_seq`/`_litestream_lock` only when their structures match pinned v0.5.17 definitions. Do not include rootpage. Measured hash must equal both marker-row hash and declared immutable definition. Corruption, missing/nonmatching definitions/markers or malformed internal tables are unknown. An empty valid database has no application objects/marker table. Missing DB is empty only with a fresh untouched allocation receipt and no siblings/history; otherwise missing, zero-byte, inaccessible or unreadable data is unknown. SQLite `mode=ro` is logically read-only but may touch SHM/locking bookkeeping; it does not initialize a database. Never use `immutable=1` to read live WAL data. Acceptance cases include absent SHM, nonwritable SHM and concurrent WAL commits: verify a consistent observed transaction where SQLite can safely read it, otherwise return unknown without creating a missing DB, broadening permissions or skipping WAL. Existing owned SHM bookkeeping is permitted, not an ownership/permission repair. Planning carries evidence/declarations through canonical planning and enforces D12 refusals; all start/compensation/reconcile paths freshly observe.

The normative catalog bytes are Go `encoding/json.Marshal` of a non-nil `[][4]any` row array with the four fields above. Names/types/SQL strings are exact SQLite UTF-8 strings, not normalized SQL; SQL NULL is JSON `null`. Preserve Go's default HTML escaping and U+2028/U+2029 escaping. No indentation, trailing newline, maps or alternate JSON canonicalizer. Sorting is bytewise `(type,name)` after exclusions. Golden acceptance vectors include these exact bytes and SHA-256 values:

| Catalog bytes | SHA-256 |
| --- | --- |
| `[]` | `4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945` |
| `[["table","t","t","CREATE TABLE t(x TEXT)"]]` | `688d95e9133c228079e32bcbdad7325064146b7b1be403a7bbe4a8b83a9c4134` |
| `[["table","t","t","CREATE TABLE t(x TEXT CHECK(x \u003c 'z'))"]]` | `ba63ad9fe787183ed1f090284ea94e14eded8dd5cdaa8803ba4d66d79abdc559` |

Golden tests also cover SQL NULL, Unicode, U+2028/U+2029, HTML escaping, row ordering and excluded-table structure validation. The reserved empty marker uses the empty-array digest.

`QuiescenceFence` records immutable fence ID, incarnation/database IDs, preparing operation and state `held` or `released`. Under the host mutation lock, `prepare_restore_point` stores it before any stop. All Brine application and replica start paths refuse a held fence. Every replica-process start, including boot, automatic service restart and credential rotation, executes a fixed fail-closed permit check against durable quiescence state and the committed database/binding/epoch identities. A held fence blocks both application writers and Litestream. Missing, unreadable or inconsistent permit state refuses startup. Reconciliation does not release the fence or permit replication until the source bundle, replica configuration and intended epoch are settled. Live restore cannot restart replication against the pre-restore epoch. The generated app unit executes a fixed `brine host writer-permit <incarnation-id>` condition before starting; that internal read-only check reads durable fence state and needs no recursive host-lock acquisition. No user-supplied command, automatic expiry or restart clears the fence. Unknown stops remain fenced and require reconciliation. A separate planned resume checks current release/schema compatibility before release. Migration/restore plans bind the held fence; replanning and client loss do not restart the app.

`PrepareRestorePointIntent` binds incarnation/databases, fence, authorized destinations and explicit freshness/recovery-window bounds, not arbitrary paths/SQL. Preparation stops/inspects app writers and replica services/processes/lifetime locks, then uses SQLite's backup API with a read-only source to create a private standalone snapshot incorporating committed WAL. For fresh `allocated_empty`, create a valid empty staging SQLite file only and retain the original absence proof. Compute snapshot byte SHA-256/size and schema observation after integrity checks; upload create-only to `<epoch-prefix>/restore-points/<point-id>/snapshot.sqlite`. Atomic create-only upload is a demonstrated admission capability, for example `If-None-Match: *`; unsupported/unknown capability refuses preparation. Tests race two writes to the same object and require exactly one winner with unchanged winning bytes. Never fall back to HEAD then PUT. Fetch that exact object into a fresh isolated output, verify byte hash/size, integrity and expected schema/invariants, and record its successful receipt while writers stay fenced. Never infer an empty point from nonexistent replication history.

`RestoreSource` is tagged `litestream_ltx` with exact binding/epoch and selected LTX restore point, or `sqlite_snapshot` with point ID, exact immutable object key, SHA-256 and size. Snapshot tests use bounded typed S3 download and independent checks; LTX tests use the pinned CLI/config. An exact LTX point first executes bounded `litestream sync -wait -json -socket <binding-control-socket> <db-path>` while app writers remain quiesced and the already-running replica finishes uploading. Its receipt records both `txid` and `replica_txid`, requiring `replica_txid >= txid`; failure/timeout is unknown. Restore the selected TXID explicitly with `-txid <hex-txid>` and bind the successful isolated verification to that exact point before stopping the replica. A held fence blocks any new replica start, not the already-running upload barrier. Never substitute local status or a timestamp for this receipt. Timestamp restoration selects retained LTX file boundaries and is not per-transaction recovery. Both read S3-compatible storage, neither reads a live DB. `VerifiedRestorePoint` binds source, database/empty proof, fence, source schema, verification receipt/times and retention/freshness bounds. It grants no migration authority. New migration/live-restore plans bind it without silently swapping receipts. Before mutation, apply verifies fence ownership, actual quiescence and unchanged source file/WAL identities/schema; uncertainty requires a new point and plan. Retain the original source and point through the recorded recovery window. Reconcile never reruns preparation's upload or resumes a writer solely because a receipt exists. Snapshot and LTX verification both require integrity, foreign-key and declared invariant/schema checks. Reboot/interruption tests stop at replica stop, archive rename, DB swap and new-epoch activation, then assert neither app nor replica starts while fenced, old config/epoch never activates after live swap, and unknown permit state fails closed. Real S3-compatible storage tests must verify both source tags; the ordinary Litestream gate remains mandatory.

## Schema migrations

**Governed by D12.** Release compatibility checks and reviewed empty-data initialization are implemented. General schema migration execution remains a design target. This contract preserves D11's data layout, mount lifecycle and replication guarantees. It applies to app databases, not control-database upgrades.

### Client schema files

A SQLite database may declare `schema = "db/main.sql"` and an optional `marker`
under `[[databases]]`. The clean relative path is resolved against `brine.toml`
on the client only, using a directory-confined open that refuses symlink files
and directory components. The file contains at most 128 semicolon-terminated
bounded DDL entries and at most 1 MiB. The client and host share one in-memory
compiler and catalog observer. Comments and inter-token whitespace are
canonicalized; quoted values remain significant. Blob prefixes must be adjacent
to their literal. If normalization changes SQLite's inferred view column names,
the original view statement is retained. Explicit view column names or `AS`
aliases avoid formatting-dependent inferred names. Refusals identify the source
line.

The client derives the catalog SHA-256, initializer bytes and exact artifact
SHA-256. The default marker is `sha256:<first 12 lowercase catalog hex digits>`.
An explicit marker must be valid and cannot name the empty schema. Handwritten
`schema_definitions` and `catalog_sha256` are refused. Internal retained schema
definitions remain immutable catalog identities, not author-facing spec fields.

Connected plan requests contain the original spec and required
`schema_artifacts` metadata (an empty/null list for no schema files). Every
artifact has exactly `definition` (database, marker, catalog SHA-256) and
`digest`. No SQL or artifact bytes cross the planning boundary. The host checks
metadata against declared databases and markers, while the separate initialization plan carries exact reviewed bytes and the host
independently recompiles them before live-file creation. The unprivileged host
publishes a digest-bound artifact only after claiming initialization intent and fence. Metadata alone grants no data authority.
Plans show derived artifact digests. `brine data schema <brine.toml> --database
NAME` exports the exact canonical JSON bytes without a trailing newline. Machine modes use the standard envelope with `data.artifact` metadata and the exact JSON in the `data.bytes` string.

### Release compatibility declaration

The app spec accepts a `schema_compatibility` array with one entry per declared persistent database. The entry has exactly these fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `database` | validated database reference | Refers to the app's database declaration, never a host path or backup destination. |
| `accepts` | nonempty set of bounded schema markers | Exact schemas this release can read and write without a schema change. No wildcards, ranges or inferred ordering. |
| `startup` | enum with only `preserve` | Startup, restart, normal writes and health checks do not change schema. |

Markers are app-defined ASCII tokens matching `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}` or derived tokens matching `sha256:[a-f0-9]{12}`. They identify schema structure and application invariants, not release order. The same marker cannot be reused for a different meaning within an app incarnation. Each `accepts` set has at most 128 unique markers and sorts lexically in canonical input. Entries sort by database reference. Duplicate database entries, unknown references, invalid markers, extra fields and unsupported startup modes fail strict validation. For a database with a schema file, a missing entry defaults to accepting that file's current marker with `startup = "preserve"`. Without a schema file, missing entries remain a planning conflict.

For example, a release that can use either schema `orders-v1` or `orders-v2` declares both in `accepts`. A release that can use only `orders-v2` cannot deploy against `orders-v1`, and an `orders-v1`-only release cannot roll back against `orders-v2`. Brine does not infer that adding a column is safe or that a higher version contains a lower one.

The desired input retains the declaration alongside the pinned index and platform manifest digests. Release history retains that exact input. Planning binds each database reference to its immutable data identity and measured current schema marker, separately from the current app release. A migration or live restore can change the current schema without changing the app release. A previous release's marker, a backup's marker or a client assertion cannot substitute for current schema evidence. Unknown or contradictory observations stay unknown.

A persistent deploy, including creation and config updates that can restart a writer, must preserve every current schema marker and show that the candidate accepts it. Start and restart check the committed release's declaration against current schema before starting a writer. Stop remains available without a compatibility declaration. Removing a declaration or data reference cannot reclassify existing persistent state as stateless. Newly allocated empty data needs a recorded empty-schema marker. Creating app tables is also a schema change and requires the separate reviewed workflow, not an exception for first deployment.

Deployment plans contain no schema-change payload, migration hook, SQL text or arbitrary shell command. Images must have implicit startup migrations disabled before the release declares `preserve`. Brine enforces declared intent and recorded schema checks, not a sandbox against trusted application code that can already write its own database. A false declaration cannot make a hidden migration safe.

### Refusals and next steps

These codes are future plan conflict diagnostics, not additions to today's top-level error envelope. A completed planning analysis returns `ok: true`, exit 0, `kind: conflict` and no changes, matching the existing planner contract. Callers inspect `kind`. Attempting to apply a conflict or a plan with changed schema evidence refuses before effects in exit category 5.

| Conflict code | Field | Fixed explanation and next step |
| --- | --- | --- |
| `schema_compatibility_required` | `schema_compatibility` | Persistent releases must declare every database's accepted schemas and schema-preserving startup. Review the pinned image and add the declaration before replanning. |
| `schema_state_unknown` | `schema_state` | Current database schema is unverified. Establish authoritative schema evidence before replanning. Do not guess from release history. |
| `schema_incompatible` | `schema_compatibility` | This release cannot use the current database schema without changing it. Select a compatible release or prepare a separate reviewed migration. |
| `schema_rollback_incompatible` | `schema_compatibility` | The rollback release cannot use the current database schema. App rollback cannot restore data. Select compatible code or use the separately authorized live restore procedure. |
| `migration_plan_required` | `migration` | Deployment cannot request a schema change. Prepare a separate migration plan with reviewed artifacts, restore evidence and rollback semantics. |
| `migration_restore_point_required` | `restore_point` | Every affected database needs a fresh verified recoverable point. Refresh backup status and complete an isolated restore test before making a new migration plan. |
| `migration_rollback_incompatible` | `rollback_policy` | The resulting schema cannot support the recorded current and rollback releases. Routine migration automation refuses. Use a reviewed operator procedure with compatible forward recovery code. |

Malformed migration fields remain validation errors. A well-formed schema-change request in a future deploy input produces `migration_plan_required`, never executable changes. Current schema, database identity, compatibility sets and migration receipts enter canonical decision facts. Changes require a new immutable plan. Clock-based backup age checks happen in the connected service and apply gate, not inside the pure planner.

### Reviewed initialization artifact delivery

Initialization planning accepts exact `app`, `first_release_plan`, `artifact` (SHA-256) and `artifact_bytes` (JSON base64) fields. The artifact is strict initializer JSON, bounded to 1 MiB. Apply accepts only `app` and `plan_id`. The host compiles the bytes with the shared SQLite compiler; the immutable initialization plan includes the actual catalog and binds its fingerprint, artifact digest, bytes, requester and recovery bounds. Human review displays SQL and catalog; machine output retains both. Ordinary deployment/preparation remains metadata-only.

The restricted-channel personal identity may plan and apply initialization, with no agent-only grant or local operator command. The runner retains review payloads with immutable plans in private control state. Only after the durable one-attempt intent and data fence are claimed does apply publish an immutable digest-addressed artifact in that state. It recompiles before publication and uses the reviewed initializer for mutation. Same-digest publication and re-apply of the same accepted job are idempotent. A tampered digest, retained review or catalog refuses before publication/mutation. Interruption after storage reconciles by inspecting actual schema; it never reruns storage, initialization or restore upload. A proven untouched/empty destination settles `not_initialized`; unknown state retains its fence. There is no root-owned schema store or privileged artifact dispatcher.

### Explicit migration plan and operation

This typed design is reserved for later automation. It introduces neither a working CLI verb nor dispatcher authorization today. A `MigrationPlan` is separate from `plan.Plan`'s deploy changes. Its immutable fields include:

- The target identity, policy version and hash, observed control generation and app incarnation. The current-release binding is tagged `committed` with the exact release ID, or `absent` only for reviewed initialization of affirmatively empty data. Initialization also binds the intended first release's exact desired input and image digests. Absence is evidence, never a default.
- A database-reference-sorted array of transitions. Each binds the immutable database identity, observed source schema marker and destination marker.
- A reviewed, digest-pinned migration image with its selected platform manifest, a bounded container-local executable and separate typed arguments. No host shell, user-supplied host executable, raw runtime flags, arbitrary mounts or SQL in deploy input.
- A content-addressed review receipt bound to the exact transitions, image, invocation and checks. Review is bound to the immutable plan applied by the same restricted-channel personal identity (D8/D12); no separate operator identity or migration grant exists. A request's `approved` boolean or `--yes` cannot replace that review.
- A restore-point record per database with the immutable backup ID, backup destination identity, source schema marker, recovered checkpoint, snapshot time, verification time and successful restore-test receipt ID. Credentials, literal data and local restore paths are absent from public presentations and events.
- A typed validation set with SQLite integrity checks, expected destination marker and reviewed app invariant-check artifact references. Checks run through bounded adapters, not free-form host hooks.
- A tagged rollback policy. Initial automation accepts only `app_compatible`, listing the current release when present and the designated retained rollback release IDs with their verified declarations. For empty-data initialization, the intended first release must accept the destination schema. There is no old writer to restore, and failed or partial initialization requires recovery rather than data deletion. An operator-only breaking-change procedure uses `recovery_only` and records compatible forward recovery code and the live restore runbook. It is not routine automation authority.
- Operator bounds `max_backup_age_seconds`, `max_restore_test_age_seconds` and `recovery_window_seconds`, all explicit positive values. No unbounded or guessed freshness default. The restore points remain retained through the operation and at least the recovery window after completion. Absolute expiry belongs outside the canonical fingerprint, while the selected evidence and bounds remain hashed.

Backup verification must prove the chosen backup is available and covers its recorded recovery point. Restore verification must restore that exact point into an isolated nonpublic path, pass `PRAGMA integrity_check` and the declared app invariants, and verify its schema marker. The point must remain retained throughout the migration and its recorded recovery window. Merely running Litestream, reporting low lag or reusing an unrelated successful drill is insufficient.

Planning reads those receipts and records immutable intent. It does not stop an app, make a backup, mutate schema or perform a live restore. Before schema mutation, apply acquires the host lock, revalidates ownership and policy, quiesces all app writers and the affected replicators, and establishes that each verified point covers the exact pre-migration data. If unbacked writes followed the snapshot, coverage is unknown, receipts expired or a backup disappeared, apply refuses before mutation. Preparation must produce fresh verified points and a new plan. Apply cannot silently replace the bound restore point. The backup preparation workflow must support a verified point while writers remain quiesced.

An allowed `migrate_schema` operation records its plan, authenticated requester, review receipt and restore points durably before any schema change. Its journal records bounded intent, observed outcome, validation and source/destination schema evidence. It uses the host mutation lock and the existing interruption discipline. Completion records current schema independently of release heads and invalidates queued plans against the previous schema. It neither installs an app release nor rotates release heads. Writer and replicator resumption follows the recorded safe ordering and requires that the installed release accepts the resulting schema.

An uncertain invocation does not rerun a migration or its down script. Reconciliation inspects actual schema and migration receipts. Unknown, partial or failed invariant evidence keeps writers quiesced and records `recovery_required`. A backup permits a separate restore decision. It does not make non-idempotent SQL retryable or authorize an automatic database rewind.

### App rollback after a schema change

Rollback planning compares the selected immutable release's declaration with each database's current measured schema, not the schema at that release's original deployment. Compatible rollback preserves data and schema. Incompatible rollback conflicts with `schema_rollback_incompatible`. Unknown evidence conflicts with `schema_state_unknown`. Neither starts an operation or rewrites a database.

Apply revalidates that comparison under the host lock before effects. Automatic deployment compensation, reconcile and resolve also need fresh schema proof before restoring an old unit or starting its writer, even if the candidate never reached healthy or schema mutation occurred outside deployment. The proof must cover the destination writer and every database it uses. `stateless_compatible` applies only to affirmatively stateless desired and observed data state. `compatibility_verified` requires current schema evidence and the destination release's declaration. It is not a reusable approval for any later schema. Unproven compensation becomes `recovery_required` rather than `rolled_back`.

A down migration is itself a new reviewed migration. Live restore requires a separately approved operator procedure. The recovery decision records possible lost writes and establishes the restored schema before any app start. Neither an app rollback request nor a schema initialization/migration plan authorizes data restoration.

### Delivery and acceptance gates

Migration execution is not implemented. Today `spec.App`, `policy.Desired`, inventory and committed release state do not identify an app's persistent databases or current schema. The existing `persistent_roots` policy field is only an allowed-root list. It cannot distinguish a persistent app from a stateless app. Strict v1 specs reject undeclared data and migration fields. The executor and app rollback planner deliberately freeze the supported stateless desired shape, so adding persistent fields requires an explicit classification change rather than inheriting `stateless_compatible`.

Persistent support carries the release declaration through strict parsing, normalization, canonical hashes, retained desired inputs, inventory, planning, presentations and apply revalidation, and implements the missing-declaration refusal in the same change. Migration execution additionally needs backup and restore verification, operator authorization and interruption tests.

Required tests include missing and incomplete declarations with no changes, incompatible candidate and rollback targets, unknown current schema, first-deploy initialization, config/start paths, removal of a data reference, unchanged stateless behavior, canonical declaration ordering and stale schema at apply. Tests also need ordinary compensation, reconcile and resolve tests after an observed breaking schema change. Later migration tests cover missing, stale, mismatched or unavailable restore points, invalid protected policy, partial schema changes, interrupted journal boundaries and no blind replay or database restore. Mock coverage is not a verified S3-compatible storage point. A separately authorized physical drill must migrate a fixture, refuse incompatible app rollback without changing data, and verify an isolated restore of the recorded point from actual S3-compatible storage.

## Source references

The upstream manuals for [Quadlet](https://docs.podman.io/en/stable/markdown/podman-systemd.unit.5.html), [Caddy admin API](https://caddyserver.com/docs/api), [Litestream S3-compatible storage](https://litestream.io/guides/s3-compatible/) and [Litestream caveats](https://litestream.io/tips/) are useful starting points; implementation must pin and test actual installed versions.

## Operator enrollment

### Enrollment refusal

When host inventory rules out enrollment, the probe, the verification before finishing, or the post-enrollment check returns `enrollment_refused` (exit 4). `error.details.facts` lists every refused fact in check order, each with a fixed `fact` name and a `reason`:

| Reason | Meaning |
| --- | --- |
| `missing` | The package, binary or apt install candidate is not there. |
| `unknown` | The probe failed or timed out, so the fact could not be read. |
| `unsupported` | The value is outside the qualified set, such as an unqualified version. |
| `conflict` | Something already present blocks enrollment, such as another process on port 443 or an existing `brine` account that enrollment did not create. |

Fact names are `os`, `arch`, `cgroup_v2`, `versions.<systemd|podman|caddy|passt>`, `runner.user`, `ssh_authorization`, `permit_user_environment`, `pam_user_environment`, `used_ports`, `port_owners` and `port_owners.<80|443>`, plus `packages.<name>` and `package_install.<name>` for the runtime packages `podman`, `passt`, `caddy`, `uidmap`, `fuse-overlayfs`, `dbus-user-session` and `polkitd`. Some facts are reported during collection, before the plan: a failed apt preview checks each missing package with `apt-cache policy` and refuses one without a candidate as `package_install.<name>` `missing`, an effective `PermitUserEnvironment` other than `no` refuses as `unsupported`, and unreadable PAM settings refuse `pam_user_environment` as `unknown`. Brine owns every name and reason, and host output never becomes refusal text. Human output prints the same pairs on the final error line, for example `error: Enrollment refused by host inventory: versions.podman unknown, packages.uidmap missing.`

~~~json
{"code":"enrollment_refused","message":"Enrollment refused by host inventory; error.details names each refused host fact.","retryable":false,"details":{"facts":[{"fact":"versions.podman","reason":"unknown"}]}}
~~~

The uploaded host binary runs `brine host enrollment --json`. The client restores the refusal only when that command exits with status 4 and its stdout is exactly one failure envelope with this code, message and shape, and with facts and reasons from the lists above. Any other failure, including bootstrap and upload failures, is the generic SSH failure. Its remote stderr is shown with control and formatting characters replaced by spaces. The client also refuses a host package transaction whose package names or versions fall outside Debian's grammar, before printing or binding it. Enrollment inventory gives each probe command 30 seconds, because a freshly installed host can take seconds to start podman or caddy for the first time. Request-bound inventory keeps its 3-second probe limit.

### Control store bootstrap

Enrollment initializes a private SQLite database at the current schema and
fixed mutation and launch lock files as the enrolled runner, before installing
the restricted SSH key. The host's local `init-store` entry point uses the
fixed runner state directory. The dispatcher has no bootstrap operation.

Ordinary store openers require the current schema. Enrollment undo removes a
control store only when enrollment recorded its file identities and can still
prove that the files match and both the committed generation and the store
revision are zero. Undo can be run again after it stopped. An empty store
directory then counts as removed; a changed or partly removed store still
refuses. Admission files left by a stopped undo must still be the recorded
directory and lock. Undo removes only the enrollment that the operator
confirmed, not one created while the prompt waited, even if the host had none
before. Without a runner on the host, a saved target that exists but can't be
read or decoded stops undo and is kept.

### Client and host builds match

Every connected command pings the host before its first request and compares
the host's `source` with its own. They match only when both are present and
equal; a binary built from a modified tree or without a revision claims no
source and never matches. A mismatch sends nothing else and fails with
`host_version_mismatch`. Every later request carries the client's `source`, so
a host that changed build after the ping refuses it; the client then pings
again and reports the same error with the host's new build. Its `error.details` carries `client_source`,
`host_source` (null for a host that predates the field), `host_version` and
`command`, the `brine upgrade` command for the selected target, with the
operator's `--config-dir` when one was given. A multi-request command pings
once.

### In-place host upgrade

`brine upgrade --target NAME --admin DEST` upgrades an enrolled host's binary
and control store together. It uses the operator's admin SSH with the target's
pinned host key, as `brine permissions` does; the restricted deploy key cannot
start an upgrade. By default the host binary is the client's own release for the
host's `uname -m`. The client downloads it, its `receipt.json` and `SHA256SUMS`
with the GitHub CLI (`gh` 2.102.0 or later, logged in). It looks for `gh` only at
`/usr/bin/gh`, `/usr/local/bin/gh`, `/opt/homebrew/bin/gh`, `~/.local/bin/gh` and
`~/.local/share/mise/shims/gh`, in that order, and takes the first one that is new
enough. `~` is the home directory `/etc/passwd` lists for the current user; `PATH`
and `HOME` are never used to find `gh`, and an account missing from `/etc/passwd`,
as on macOS, gets only the first three. Every `gh` call names `github.com`, so a
`gh` configured for another GitHub host never answers.
It requires that `refs/tags/vVERSION` points at the client's own revision, and
verifies all three files' build provenance with `gh attestation verify` for the
exact certificate identity
`https://github.com/ShaulLavo/brine/.github/workflows/ci.yml@refs/heads/main`
on a GitHub-hosted runner at that commit. It then checks the checksums, the
receipt and the binary's own source stamp. A client that is not a clean release
build refuses the default. Any failure here, including a missing or older `gh`,
reports step `release` with the command that uploads a local build instead.
`--host-binary PATH` uploads a local build instead. Either way the client
refuses a host binary without Go build information, without a VCS revision or
built from a modified tree, and one whose ELF machine differs from the host's
`uname -m`. It streams the binary to a fixed root script that writes it to a
fresh `mktemp` file `/var/lib/brine/stage/brine.XXXXXXXXXX` (root-owned, mode
0755), checks it against the expected SHA-256 and runs it as root with `host
upgrade --json --sha256 HASH` (adding `--from-release` for the default release
download). Each attempt has its own file: a retry after a
dropped connection never rewrites a running attempt's binary, and each attempt
removes only its own file on exit. An attempt that cannot take the enrollment
lock exits at once, so the attempt that holds it removes every other upload
first: files killed attempts left, and any still arriving, whose attempt then
fails its checksum or hash check before it changes anything. The new binary
drives the upgrade, so the installed one needs no upgrade support. The host exits nonzero with its failure envelope;
the client reports that envelope's code and details whatever the exit status,
and calls the outcome unknown only when no valid envelope arrives.

The host keeps a durable record at `/var/lib/brine/upgrade.json` (root-owned,
mode 0600, replaced through a synced temporary file, a rename and a synced
directory; the parent of `/var/lib/brine` and `rollback/` are synced before
the first record). Its `state` is `publishing`, `committed` or
`rolled_back`. A record write that fails may still have reached the disk, so
it fails with `recovery_required` and leaves admission closed with every
backup in place; the rerun reconciles from whichever record the disk holds. A
rerun of the same command after an
error, a lost connection, a kill or a reboot reads the record first and finishes
or rolls back that upgrade before anything else. It first writes the record it
found again, durably, because a record can be visible only from the page cache
after a failed directory sync. If that write fails it stops with
`recovery_required` before acting on the record. A `committed` record is
verified again, as in step 4, before admission reopens; a failure there is
`upgrade_unverified` and leaves the record and backups. The steps, all under the
enrollment lock:

1. **Fence.** Close the admission marker, then take the exclusive admission
   flock, waiting up to ten minutes for running workers, readers and launches
   to release their shared leases.
2. **Stage.** Root keeps the exclusive flock and runs the new binary as the
   runner with that locked descriptor as its descriptor 3. The child refuses
   unless descriptor 3 is the admission lock file (same device and inode) and
   holds the exclusive flock, and admission is closed. The flock belongs to
   the shared open file description, so it is never released while a stage
   runs: a stage left running by a killed upgrade keeps it, and a retry
   cannot finish its fence until that stage exits.
   It refuses any operation that is not
   terminal (`recovery_required` is terminal), checkpoints the live WAL with
   `wal_checkpoint(TRUNCATE)`, copies the store with `VACUUM INTO` to
   `.control.db.upgrade` beside it, migrates the copy, checkpoints and closes
   it, and runs the open-time catalog, `quick_check` and foreign-key checks.
   Root then copies the installed binary and the checkpointed store to
   `/var/lib/brine/rollback/brine.prev` and `control.db.prev`, syncs them and
   records their SHA-256s. A failure or kill before the record says
   `publishing` changes nothing live: the staging is discarded and admission
   reopens.
3. **Publish.** Record `publishing`. Rename the staged binary over
   `/usr/local/bin/brine` (root-owned, 0755) and the migrated store over
   `control.db` (runner-owned, 0600) after removing its stale `-wal` and
   `-shm` files, syncing each directory. Lock files keep their inodes.
4. **Verify, still fenced.** Run `host init-store --check` as the runner, then
   send `ping` to the installed binary as the runner through the forced
   command's exact entry point (`/usr/bin/env BRINE_AUTHENTICATED=deploy
   /usr/local/bin/brine host serve`). It must report the staged `source` and
   `build`. Record `committed`.
5. **Reopen.** Open the marker, release the flock, then send a store-backed
   restricted read (`reconcile` with `dry_run`). Delete the backups, then the
   record. From `committed` on nothing rolls back, because deploys may already
   have written to the new store; a failure here is `upgrade_unverified`, and a
   rerun repeats only the reopen and the read.

A failure in `publishing`, or a rerun that finds `publishing`, restores copies
of both backups, checks the restored binary's and store's SHA-256 against the
record, and accepts a successful `ping` from the restored binary, including a
version-only answer from a binary that predates `source` and `build`. It records
`rolled_back` and only then reopens admission and fails with
`upgrade_rolled_back` naming the step. A rerun that finds `rolled_back` only
reopens admission and deletes the record; it never restores again, so writes
made after the first reopen survive.

Refusals before anything live changed fail with `upgrade_refused`. The host
refuses at step `stage`, before the fence, a staged release whose version is
older than the version the installed binary reports in `ping` (with `-dev`
sorting before its matching `MAJOR.MINOR.PATCH` release), reporting
`error.details.reason` as `downgrade`. For the default release download
(`--from-release`), the host also refuses if `ping` fails or returns an
unparseable version (`reason`: `installed_version_unknown`), or if the versions
match while the installed `source` is absent or differs from the staged `source`
(`reason`: `same_version_source_mismatch`). Explicit `--host-binary` upgrades
still allow repairing an installed binary that does not answer `ping` and
replacing a different build of the same version, so the client adds
`brine upgrade --admin DEST --host-binary PATH ...` to `error.details.commands`
for `installed_version_unknown` and `same_version_source_mismatch` (never for
`downgrade`). Its `error.details` names the `step` (`fence`, `stage` or
`backup`), any fixed `reason`, the unfinished `operations` and, from the
client, the `commands` that settle them or pass `--host-binary`, keeping the
operator's target selection. Without `--json`, the error line is followed by
the step, any reason, any unfinished operations and each command on its own
line. The host still runs its installed
build, which a client of another build cannot reach through dispatch, so the
first command is `brine upgrade --admin DEST --reconcile --target NAME`: it
runs the installed binary's own `brine host reconcile --json` as the runner
over admin SSH, the command every enrolled build's boot reconcile runs, and
reports its result unchanged. Apps keep
running throughout: no Podman unit or Caddy generation changes. An app or
replica restart that needs a Brine permit during the pause fails until
admission reopens. After the host reports success, the client pings through the
restricted deploy key and requires the same `source` and `build`.

## Read-only diagnosis

`brine diagnose [APP] --target NAME` returns a troubleshooting report without taking the mutation lock or changing app, route, release or operation state. It uses the existing pinned client transport. `--json` returns the usual success envelope containing the report. `--jsonl` returns one success envelope with `data.event = "complete"` and `data.report`. Neither mode prompts. A successful envelope means the report was collected, not that the host is healthy.

The TUI uses the same decoded report and fact/finding lines. `d` on the app list reads host scope, `d` on app details reads that name, and `d` on an operation requires its first validated app identity and retains the observation's original target/config selection. An unknown or empty operation app cannot become host-wide diagnosis. Reports scroll in the existing bounded frame. Refresh errors retain the last report and read time, marked stale; navigation cancels obsolete reads without changing the observer's identity or cursor. Unknown facts never imply health.

In diagnosis, `esc` or `q` returns, `r` rereads the captured scope, and `x` exits locally. After terminal cleanup, only explicit `x` prints up to six finding codes, an omitted count and the exactly quoted original-scope `diagnose` command. Logs and raw causes are not part of the summary. With no successful report, it says diagnosis was not obtained. Acceptance-unknown or unfinished-observation recovery guidance comes first. A terminal operation with undrained history retains its cursor recovery command without being called active. EOF, I/O failure and cancellation retain the runner's existing first cause and do not request a diagnosis summary. Suggestions remain text, and collection or ordinary TUI exit 0 is not a deployment-success verdict.

The dispatcher verb is `diagnose`, classified `read_only`, with exactly `{"app":"NAME"}` or `{"app":""}` for the host-wide report. Requesters cannot choose executables, unit names, paths, timeouts, log limits or policy inputs. Unit and container probes use observed Brine app units. Health uses the committed port and health path on loopback, with redirects and proxy environment settings disabled.

The report has its own `schema_version = 1`, `host`, `app_names`, `apps`, `truncated` and ordered `findings`. Every fact has `status` and either a typed `value` for `known`, or a stable `reason` for `unknown` or `absent`. Unknown facts do not trigger failure rules. Host-wide discovery merges observed and recorded app names; if either source is unavailable, `app_names` is unknown and any observed subset still appears in `apps`. Supplying an app selects that name without claiming it exists.

Collection has a 12-second total deadline, a four-second inventory deadline and one-second individual probe deadlines. There are at most four outstanding probes, including dependencies that ignore cancellation. A collection deadline produces a partial report with unknown facts; cancellation of the caller fails the request. Reports stop at 16 apps in name order, 10 recent operations per app, 20 lines and 8 KiB of encoded logs per app for each of the independent `logs` (container output) and `unit_logs` (unit journal) facts, with a 512 KiB total report ceiling. `truncated` identifies the app-count limit. Logs that exceed their own limit become unknown rather than publishing an unredacted or incomplete tail. Both collection and response decoding reuse `internal/logs` redaction. Redaction remains best effort, as with `brine logs`.

Host facts include OS, architecture, runtime versions, available disk and memory, runner identity, linger and Caddy generations. The selected on-disk generation is separate from the live generation. A live generation is known only when inventory proved equivalence of disk-adapted and active configuration and identified every selected app file among the live imported sources. Otherwise it is `unknown` with `live_generation_unproven`. Route presence uses the inventory's app association or the opaque identity of the app's fixed imported file, not a filename guessed from a served domain. These are observations, not an atomic host snapshot or replacement authority.

App facts include unit state, the unit's restart counter, container running state, direct HTTP health, recent operation states and safe failure codes with the fixed `failure_stage` of a `worker_start_failed` (the latest execution failure; a `launch_unknown` or `launch_failed` launch observation only when no execution outcome was journaled, since a late launch report can follow a short-lived run's own result; a resolution's steps adopted from its source never count as its own failure), current and previous release IDs, artifact drift, routing and the redacted log tail. Drift reuses the app-status comparison of unit hashes, image/platform, host port, immutable secret bindings, the selected Caddy file and attributable live domains against committed state. Only this app's artifacts are compared; other sites' routes are not this app's drift. Required current secret name/ID pairs must be present, while retained rollback versions are expected leftovers. Proven differences, including a known-missing Caddy file, remain known drift even when other observations are unavailable. Known drift lists only proven differences, not a claim that every artifact was observable. Without committed desired domains, the live-domain comparison remains unknown. Missing artifacts are not invented. The restart counter is not described as a count since the last deploy.

The production host adapter reads an existing runner control database with read-only SQL. It does not create a missing database, migrate a schema, change permissions or obtain the mutation lock. SQLite may use WAL shared-memory bookkeeping. The production diagnostic reader loads the current protected operator policy to observe its disk minimum. If that read fails, the minimum is `unknown` with `policy_unavailable`; the report never substitutes a guessed default or the policy of an older release.

Findings come from a fixed rule table. Their stable codes are `disk_below_minimum`, `runner_linger_disabled`, `unit_failed`, `unit_restarting`, `container_stopped`, `health_failed`, `route_missing`, `artifact_drift`, `operation_failed`, `recovery_required`, `plan_stale`, `host_recovery_pending` and `worker_start_failed`. Host facts include up to 10 recent host-wide operations, which have no app (reconcile receipts); `worker_start_failed` is reported at host scope when the latest of those failed to start, and under the app otherwise. Each carries `severity`, an optional `app`, fixed plain-language `message` and `next_operations`. Suggested operations are not executed and confer no approval. Target names remain `NAME` placeholders in the shared machine report; human output fills in the selected target. Rollback suggestions refer to the separate rollback workflow and never authorize rewinding app data.

Evidence is synthetic. Tests cover each rule, read-only database behavior, fake store/inventory/journal collection, pinned-client protocol round trips, human/JSON/JSONL goldens, hung probes, health responses and redirects, drift, live-source proof, partial discovery, limits and planted secrets. No real deployment, host health or recovery outcome is claimed by these tests.

Secret allocation journal writes each receive a fresh bounded detached context, independent of runtime-list and durable-version read deadlines. The transactional secret-version intent append is itself the name reservation, not a separate allocation write: either the reservation and intent commit together, or neither exists. Podman creation starts only after that commit; a failed intent consumes no version and causes no runtime create. Unknown committed reservations remain unavailable for reuse.


### Prepared SQLite application removal

`lifecycle` with `action: remove_app` returns an ordinary `apps.ConfigPlan`
review with `kind: update`, `lifecycle: remove_app` and the archive plan's
`plan_id`. Its optional `archive` summary includes `archive_id`, `expires_at`,
`release_id`, the route file and units, `retain_days: 30` and per-database
`name`, `database_id` and `arm`. Written arms are `prepared_ltx` or
`prepared_snapshot`, with the producing `preparation_id`, `source_point_id`
and original `cutoff`. Never-written allocations use `never_written`.
The summary contains no credentials, SQL or data paths.

Each written database needs one current, unconsumed preparation point.
Unreleased initialized snapshots use their retained declaration and exact
delivered credential version. A never-written allocation needs protected
allocation identity, negative writer and settled initialization history, and a
fresh complete empty-directory census. It needs no invented point or backup
receipt. If it has an allocated-empty point, removal consumes that point and
keeps its original fence. Multiple SQLite databases are supported, up to 16.
Multiple epochs, unknown history and active UDP refuse
before an archive plan is saved. Released UDP history does not block removal.
Apply a reviewed release without UDP before preparation; removal does not
withdraw UDP or cancel provider work.

`apply` first looks up the immutable removal plan. A valid lookup submits a
`sqlite_retire` task with a content-addressed protected input, not a deploy
operation. Any lookup corruption refuses without fallback. Host-local archive
plans are not routable here. New submissions and claims refuse an expired plan.
Expiry is the earlier of 15 minutes after planning and every selected point's
expiry. Explicit `sqlite_archive_removal` bounds constrain original backup age,
verification age and recovery time. They do not grant removal permission.

The existing archive engine claims the points once, verifies stopped sources,
withdraws the exact route and units, and journal-renames the data trees. It
never starts, restarts or stops a writer or replica. One host lock and one
physical source/lifetime hold per database remain registered through claim and
terminal settlement. Host identity and replica destination hashes are checked
separately. Disposition admission checks the exact executing task and action
before effects. The final transaction records the disposition, completion,
receipt and executing task outcome together. Retirement keeps the original
fences held and promises retention until the actual commit time plus 30 days.
No local data or remote object is deleted; any local cleanup after retention or
remote object deletion belongs to the operator outside Brine.

Recovery uses these exact dispatcher shapes, with aliases, duplicate keys,
unknown fields and null required values refused:

| Operation | Class | Arguments |
| --- | --- | --- |
| `sqlite_retire_inspect` | Read-only | `archive_id` |
| `sqlite_retire_resolve` | Mutating | `operation_id`, `disposition` (`continue` or `abandon`), `idempotency_key` |

The human routes are `brine archive sqlite inspect ARCHIVE_ID --target NAME`
and `brine archive sqlite resolve OPERATION_ID --continue|--abandon --target NAME`.
JSON and JSONL each return one envelope. Resolver tasks may be observed with
`--no-wait` and `status --operation`. Generic `brine resolve` still refuses tasks.
Inspection reports preparation progress without requiring a manifest or a
disposition. Before sequence 8, only safe abandonment is available. Continuation
is available only after a saved manifest, completed runtime retirement, and all
recorded trees already archived at their recorded destinations; it settles the
final retirement record after fresh verification of the original source without
reissuing an uncertain rename, preparation, upload, or claim. Incomplete runtime
retirement or partial tree movement remains fenced for operator inspection.
After runtime retirement or a rename, abandonment refuses. Safe abandonment retains and rechecks the original
source holds at commit and does not require remote credentials. A resolver
completes only itself; the original `recovery_required` history stays immutable.
Lost completion replies return the protected stored receipt without replay.
An exact requester/key/input retry returns its existing acceptance before fresh
action or expiry checks, including after resolver completion. Changed input under
the same key conflicts. A definite launcher failure stays readable as failed
without a handler receipt, validated against its exact launch journal and the
absence of task-owned archive effects. Missing terminal outcomes otherwise refuse.

The terminal receipt format is `brine-sqlite-archive-receipt-v1`. It binds the
executing `operation_id`, `attempt_operation_id`, `plan_id`, `archive_id`, manifest
and completion digests, `outcome` (`retired` or `abandoned`) and `retain_until`.
Pre-manifest abandonment has an empty manifest digest, not a fabricated manifest.
Local synthetic-provider tests do not establish physical retention or removal
acceptance. P04-08 and T22 remain open.

### Stateless application removal

`brine remove APP --target NAME` records a plan, not a deletion. Apply it through
`brine apply PLAN_ID --target NAME`. The authenticated mutating `lifecycle`
dispatch operation accepts only an app name and `remove_app`; callers cannot
supply paths, units, raw Podman/Caddy commands or a purge flag. D8 allows scoped
application removal, not deletion of unrelated software or persistent data.

A removal plan remains an ordinary deploy operation with lifecycle `remove_app`.
Its `removal` ownership baseline binds the immutable release ID, exact unit
names/hashes, owned route hash, complete observed routing generation/file set,
and live release identities. Ordered changes are `withdraw_route`, `stop_app`,
`remove_unit`, `retire_app`. Planning verifies recorded ownership and observed
artifacts. Apply rebuilds and compares the entire plan under the host lock;
stale queued plans fail with the closed `stale_plan` event before effects.
Unknown/unowned or drifted artifacts conflict instead of being removed.

The executor journals these steps in order:

1. `withdraw_route`: validate/adapt the complete Caddy generation, withdraw only
   the owned route, publish and reload through the existing polkit boundary.
2. `stop_unit`: settle systemd jobs and independently prove systemd and Podman
   have no live writer. Route withdrawal must complete before stopping.
3. `remove_unit`: recheck quiescence, verify the exact file hash and Brine marker,
   remove only the owned active Quadlet, and synchronize the directory.
4. `reload_units`: daemon-reload through the existing typed systemd adapter.
5. `retire_app`: recheck quiescence and atomically remove the matching live
   release head (freeing its port reservation) with an immutable removal receipt.

The unified schema v2 includes append-only `app_removals` receipts. Immutable releases and their
secret references remain. Removal never deletes Podman secrets: D5 retained
release references still own those versions. The response adds
`secret_retention: "d5_retained_releases"`, and human output explains retention.
No images, volumes, databases, app data or retained Quadlet history are deleted.
An old removal receipt cannot retire a recreated application's different head.
A genuinely uninstalled app yields a clean no-op plan; repeated removal is safe.
An observed orphan artifact is a conflict, not proof of an uninstalled app.

Persistent incarnations do not enter this stateless executor. The lifecycle
service releases its planning lock and delegates SQLite removal to the archive
engine below. A missing release is not proof of absence. Unsupported or mixed
engines refuse with `persistent_archive_required`. No path falls back to deployment after a failed
archive-plan lookup.

Interrupted removal uses a read-only, ownership-bound contiguous-prefix
assessment under the same host lock as single-use continuation. Policy, target,
control generation, unrelated releases/routes, unit hash and writer/job evidence
must still agree. Killed intent boundaries are journaled as `unknown` before
settlement. Disk publication never proves a past Caddy reload: a fresh complete
validated generation and reload settles an interrupted route withdrawal before
any stop. Unknown file deletion is re-observed, then safely re-entered through
the content-addressed synchronized deletion adapter; daemon-reload is convergent.
A removal step that `failed` is repeated under the same checks: if its cause is
still there, it fails again and the new receipt can be resolved later. The unit
file still goes only after the writer has stopped.
Only the immutable retirement receipt proves a committed removal. Unresolved or
foreign state remains `recovery_required`; removal never invokes deployment
rollback, restores a route or restarts the removed app.

Evidence is synthetic unit/fake integration plus actual local SIGKILL of run-op
subprocesses at all five effect boundaries. This does not prove a working real
Caddy/Podman/systemd removal, SSH disconnect or physical-host reboot.


Routing reconstruction uses strict routing syntax and
immutable committed desired input, not today's deployment authorization. The
complete candidate still binds owned hashes and is validated/adapted by Caddy.
Revoked registry/domain/resource/secret permissions cannot authorize a redeploy,
but must not block withdrawing a committed app, retaining another owned route or
applying a changed configuration that the current policy allows. Publication
admits a port outside the current range only when the app's own committed route
already uses that port; every other new route stays inside the range.
A failed update puts the route and unit of the previous release back even if the
current policy no longer allows that release, which includes a recorded UDP port
that the app's grant no longer covers. It starts such a release again only
if its unit was active when the operation began, because that continues what was
already live. Otherwise the release stays stopped, with no start and no health
check, and the operation still settles as `rolled_back`. Its journal records
`rollback_start` as `failed` with `effect_refused`, and `brine status
--operation` says that the release was left stopped and how to go on: allow it
again and start it, or deploy a version that the policy allows. Recovery after a
crash counts the unit as active only if the operation hadn't begun to stop it,
because the journal doesn't record what the release was doing. A rollback that
fails for any other reason ends in `recovery_required`.
Interrupted no-op removal has an absence-validated completion path: fresh exact
replanning under the lock must still match before its receipt settles succeeded.
Unknown presence, changed generation/policy, or an unexpected effect event stays
recovery-required. Persistent-directive keys are whitespace-trimmed before checks.
Removal receipts were introduced by the v1-to-v2 migration. Schema v3 now adds
explicit terminal-resolution operations through a separate v2-to-v3 migration;
fresh enrollment creates the current schema.

### Terminal recovery resolution

`brine resolve OPERATION_ID --target NAME [--idempotency-key KEY]` accepts a
new detached operation for a terminal `recovery_required` deploy or immutable
secret assignment. Deployment plans include updates, rollback plans, config
changes and stateless removal. The machine request is exactly
`resolve {operation_id, idempotency_key}`; it has no force, shell, purge or
operator-authorization switch. D8 mutating authorization and current per-app
policy still apply. Operator-only actions remain outside this command.

Terminal receipts stay immutable. A `resolve` successor has `recovery_of`, a
value-free `resolution {operation_id}` event and an atomically adopted, bounded
step/secret-version prefix. Idempotent acceptance and the launch fence prevent
duplicate runners; the store transaction fences active or successful descendants
across the entire receipt family, not only direct successors of one source. Schema v3 migrates the real v2 operations/journals without
rewriting them and preserves the v1 migration path.

The successor loads the original stored plan, acquires the existing host lock,
then inspects current ownership, policy, artifacts, routing, writer and systemd
jobs. It does not generate a new plan that mistakes earlier journaled Brine
withdrawal for foreign route drift. Ordinary planners remain strict. Safe
resolution reuses executor continuation/rollback and journals all new effects
under the successor. Recovery authorization freshly settles manager jobs and
proves the unit/container writer state even when the last step was a read-only
health check. Rollback must prove the live unit hash belongs to the candidate or
recorded predecessor before stopping its service. Repeated attempts validate at
most 64 immutable, same-plan recovery-required ancestors under the lock. An exact commit/retirement receipt
from any member stays usable after a later resolution failed to journal its
terminal state; missing, foreign, cyclic or overlong chains refuse.
`run-op` and reconciliation recover interrupted successors. A durable phase
transition can precede its step intent: recovery preserves an already-reached
phase and never advances past the phase justified by the journal prefix;
preview remains read-only. Successful removal finishes deletion/reload and
retires the live head and port, without restarting the removed writer or
restoring its route. Retained history, images and secrets are not purged.

An affirmatively installed candidate before route publication can be rolled
back after the original deployment stopped: restore the owned previous unit and
prove health, or remove the first-deploy candidate when there is no predecessor.
Application rollback does not rewrite databases. An exact committed release or
removal receipt can settle success only with the existing live-artifact checks.
An uncertain secret assignment only reads the recorded immutable version name:
present settles succeeded, definitely absent settles failed, unknown remains
recovery-required. No value is read and no secret creation is replayed.

This is not unconditional repair. Ambiguous ownership/writer state, changed
policy/control generations, unproven failed/rollback prefixes of a deployment, unavailable
staging or loaded-generation evidence, and uncertain deployment route
publication still refuse without further effects. They need an operator to
establish authoritative state; no DB editing, arbitrary host command or
permission bypass is provided. A refused successor is itself recovery-required;
resolve that latest receipt after fixing the underlying evidence, not an older
ancestor that lacks the newer journal. Human operation status conditionally
suggests resolution inspection and diagnose directs the reader to status; the original terminal receipt intentionally remains
visible, while the successor status and `recovery_of` report the repair outcome.

Human status only offers resolution inspection for a complete supported forward
or removal prefix, which includes a failed removal step. Unproven deployment failures, completed rollback prefixes, missing evidence, uncertain deployment route
publication and partial journal pages do not receive unconditional resolve advice.
Diagnose lacks step-prefix evidence and directs the operator to status instead.
Resolution creation inspects at most 64 ancestors and 4096 family receipts;
excessive or inconsistent families refuse rather than widening authority.


Effect-time writer fencing applies to ordinary deployment and rollback as well
as resolution. After durable step intent and before stopping, replacing or
restoring the owned unit, reloading it or starting a writer, the shared executor
reads the active Quadlet through the pinned-root ownership adapter and settles
systemd jobs with independent unit/container probes. File ownership is checked
again around those probes; unknown ownership or unsettled jobs refuse before
the requested effect. Restore/reload/start boundaries require a stopped writer,
and a successful stop must also prove the writer stopped with no queued job.
A previous writer already running after a failed stop is health-checked without
issuing another start. Proven pre-effect refusals are failed step outcomes, not
unknown effects eligible for applied-effect readback.

Recovery compares the current policy version and hash with the stored plan
before authorizing any continuation or rollback, even if the app remains allowed.
The health check of a restored release does not compare policies: it grants
nothing, and its recorded policy may be older than the current one. The release
being deployed must still match the current policy when its health is checked.
A start whose outcome is unknown is read back under the recorded policy.
A proven pre-effect refusal journals the closed `effect_refused` step code.
Inspection may remove only its matching durable intent/refusal pair from a private
projection; original receipts remain unchanged. Generic `rollback_failed` is not
proof of an unattempted effect. After fresh ownership, routing and writer/job
checks, resolution or reconciliation can continue from the true preceding prefix.
An ordered, completed pre-publication rollback prefix may be retained without
replaying its completed effects; compatibility proof, restored predecessor
artifacts and writer state are checked. Ambiguous, noncanonical or still-pending
rollback outcomes remain recovery-required. Read-only failed health probes can
be inspected again; uncertain mutations are never converted into refusals.


### Combined first-deployment review

`brine deploy brine.toml --target NAME` composes the existing preparation,
credential delivery, initialization and deployment operations. It never creates
backup credentials or runs application code as a schema initializer. The client
compiles every declared schema before contacting the target. One review shows
allocation, delivered credential status, exact SQL/catalog and the intended
release. `--yes` approves execution; `--json` without it returns the review only.
`--no-input` without it never changes application or data state.

The read-only `deploy_state` request uses the same strict spec/artifact metadata
shape as connected planning. Both `deploy_state` and `deploy_checkpoint` run a
lock-free bounded coherent review over `OpenReadOnly`: a short read-only
transaction reads committed `generation`, `target.store_revision`, and the
requested protected inputs while refusing active or unresolved operations in
app or global scope; live host facts run outside the transaction without host
or launch locks; and a second short read-only transaction requires unchanged
`generation`, `store_revision`, and quiet scope before loading `BrineState`.
Drift returns `conflict`, and a missing, empty, corrupt, partial, or
wrong-version store refuses deployment review. It returns a review hash binding normalized
desired input, target identity,
image resolution, committed releases and the same non-data admission facts as
release planning, plus affirmative preparation, schema, credential and fence
facts for each configured database. Missing reservations are not unknown observations. Unknown
schema or prepared-data observations refuse; they never authorize initialization.

Dependent immutable plans cannot exist before their prerequisites. The client
builds them in order after approval and rechecks the approved decision-facts
hash before each new effect. The review hash uses the same listener-state and
port-admission projection as ordinary release planning, so out-of-scope UDP churn between preparation,
credential delivery, initialization and release cannot invalidate approval.
Workflow-produced data observations and incarnation reservations are excluded
from that hash; the immutable data plans and engines validate those independently.
A changed release, route, relevant port, generation, policy or other admission
decision refuses with `conflict`
and exposes the new release diff instead of silently changing the approved
release. `--yes` and machine modes stop and require a fresh invocation to
review and approve it. An interactive release presents the new diff and asks
again before using its exact plan hash.
It carries the exact locally reviewed initializer,
and the host independently validates its retained plan. A changed policy or
spec stops a sequence in progress; the original reviewed intent is not silently
replaced.

Each step has an independent host operation journal and detached job. The client
also retains only plan IDs, operation IDs, idempotency keys and completion flags
in a locked 0700 resume directory with a 0600, atomically replaced journal under
the selected target configuration directory. Its name binds the pinned target,
original spec and schema artifact metadata. No credential packet, SQL or spec
contents are stored in that journal. A lost acceptance response uses the read-only `deploy_operation` lookup, bound
to the server-established requester, original plan and deployment key. It
recovers the existing operation ID without resubmitting a mutation or secret
packet; ambiguous task attempts refuse. Host journals remain authoritative;
the client journal only remembers which jobs to observe. Every checkpoint
reference is read back through `deploy_checkpoint` and bound to the actual app,
target, normalized desired input, database and step. Retained preparation
reviews come from their host plans, never fabricated client plan summaries.
Operation references, including completed ones, must match the app and retained
plan before the client uses them.

`deploy_checkpoint` compares a retained step reviewed under another policy with
the same app, target, step and spec, ignoring only the values that policy
supplies, and reports it as `policy_changed`. Such a step never admits an effect.
A rerun retires the client journal, and reviews and approves every step again,
only when every retained step passes that comparison and the workflow is settled:
it completed, a step ended in a settled failure, or nothing was ever submitted. A
sequence stopped between steps, or a request whose acceptance is unknown, refuses
with `conflict`. A held fence refuses with `recovery_required`.

A rerun polls unfinished work before advancing. Explicitly settled failed or
rolled-back work can receive a fresh plan only after affirmative unfenced host
observations; recovery-required or unknown work is never blindly replayed.
A journaled recovery-required operation whose `resolved_by` is `succeeded` or
`rolled_back` counts as settled, as in the host review gate. The rerun plans
again from live facts, so a release the resolve committed is a `no-op` and one
it rolled back gets a fresh attempt. A failed, refused or still-running resolve
keeps `recovery_required`. A preparation or release step that ends `failed` or
`rolled_back` returns `deploy_step_failed` (exit 1). Credential delivery and
initialization keep the typed error from their task outcome. A step that ends
`recovery_required` returns `recovery_required` (exit 6). A settled failure can
still need host work first, for example a `host_recovery_pending` failure code.
Initialization still allows one mutation attempt per immutable plan. A held
fence requires the existing inspect/reconcile flow, not a new initializer.
Initialized and stateless applications use ordinary release planning/apply.
Machine results, including interrupted/failure results, list every step with
its accepted operation ID so observers can inspect independent host journals.
On failure, `"failed": true` marks the step whose operation observation
failed. Other failures, such as a stale checkpoint, mark no step. The marker is
presentation only and never enters the resume journal.

When fresh data needs credentials, `--backup-credentials FILE` accepts only a
bounded regular 0600 file in the same JSON packet format as `backup credentials
set` stdin. Existing delivered credentials are reused. Missing credentials stop
before apply and print a copyable deploy command naming the required file.

### Retained archive status and scoped credential renewal

Renewable archive credentials have a distinct archive/binding/epoch scope and immutable private namespace, never an app-name or current-replica lookup. Their metadata records original destination/credential references, current authorization, version, received time and supplied expiry without secret values. The archive delivery service has no replica activation interface; it does not pretend a retained binding is unfenced. Unknown delivery adopts only exact sealed plan/scope metadata and identical private environment bytes. An environment without its receipt remains a reserved, unusable version. Renewal does not extend the original retirement deadline.

The restricted enrolled dispatcher exposes the archive status and scoped credential services through public target commands:

- `brine archive credentials plan ARCHIVE_ID --binding BINDING_ID --epoch EPOCH_ID
  --target NAME` reviews renewal with optional `--expires-at UTC_TIME`.
  `credentials set` takes the same archive/binding/epoch selectors and
  `--plan PLAN_ID`, with bounded private JSON on stdin. No replica activates and
  no secret enters argv or output.
- `brine archive status ARCHIVE_ID --target NAME` reports archived credential
  health and local archive state without probing the provider or modifying
  archived trees. Missing/expired credentials and unknown current destination
  retention are not healthy.
- `brine archive sqlite resolve` settles lost-effect receipts after all archived
  trees are positively verified in archive storage, or safely abandons an
  unfinished preparation while releasing only its original fence. Pre-rename
  or uncertain runtime states refuse `--continue` rather than re-issuing
  runtime retirement or directory renames.

## Read-only target readiness

`brine doctor` checks this client's SSH and optional Git dependency only. It
explicitly says that remote readiness was not checked. `doctor --target NAME`
uses the restricted `readiness` operation. Its only accepted payload is `{}` and
its dispatcher class is `read_only`. The response contains `client` and `host`.
JSONL emits one `complete` event containing the same report as JSON and human
output. A successful envelope means collection succeeded, not that the host is
ready. `host.ready` is `true`, `false`, or the string `"unknown"`.

Facts have a typed value only when known. Unknown and absent facts have a fixed
reason and a null value. Known failing requirements produce fixed findings.
Unknown facts do not fail a rule or establish readiness. Any failure makes the
verdict false; otherwise any unknown requirement or truncation makes it unknown.
Next-operation suggestions do not authorize changes. Readiness is not app health,
a successful deployment, or physical acceptance.

The fixed findings are `os_unsupported`, `runtime_version_mismatch`,
`cgroup_unsupported`, `rootless_helper_missing`, `user_session_missing`,
`disk_below_reserve`, `policy_invalid`, `policy_denies_deploy`, `caddy_inactive`,
`caddy_admin_exposed`, `proxy_conflict`, `catch_all_site`, `ssh_password_login`,
`control_store_missing`,
`control_store_unhealthy`, `control_store_schema_unsupported`,
`registry_unreachable`, `domain_unresolved`, `domain_elsewhere`, `tls_untrusted`,
and `backup_stale`. Each includes severity, a fixed message and next operations.

Inventory supplies OS, architecture, D2 runtime versions, cgroup v2, disk,
linger, listener ownership and committed route observations. Fixed read-only
runtime probes add uidmap executable modes, installed session packages, the
user bus, Caddy activity, loopback administration, hostless sites and whether
whether the runner-visible sshd configuration makes the brine login key-only.
That probe runs `sshd -G -T -C user=brine,...` as the runner for the same
loopback and remote connections enrollment checks; `-G` evaluates `Match`
without loading the root-only host keys. It does not observe the running
listener, and sshd can skip an include the runner cannot read. Any connection whose effective settings are not
`AuthenticationMethods publickey` with `PubkeyAuthentication yes` yields
`ssh_password_login`. A hostless
site observed in either loaded or adapted configuration is retained. Absence
requires both observations; a failed observation does not establish absence.
Free disk is compared with the protected policy reserve. Invalid policy and valid policy
that allows no deployment registries or domains are separate facts.

The control store is read through `OpenSnapshotReadOnly`, including WAL, without
opening live SQLite files or acquiring or creating a live lock. Its states are
`missing`, `current`, `schema_unsupported` and
`preview_unavailable`. The exact same isolated Store runs one bounded
`PRAGMA quick_check(1)`. Only the exact positive result proves SQLite structural
health. It does not validate all retained authority or history. Readiness never
creates a missing database, migrates a schema, or repairs state.

Outbound DNS, HTTPS and TLS are observations. Registry hosts come only from
policy-allowed repository prefixes. Each gets one anonymous HTTPS `GET /v2/`,
with no proxy environment, credentials, cookies or redirects. Docker Hub aliases
use the existing resolver's fixed `registry-1.docker.io` API origin. Only 200 and 401
mean reachable. Registries with no repository prefixes grant no deployment
permission and are not probed. Exact policy domains resolve A and AAAA from the
host and compare with local interface addresses. Wildcard policy grants are not
expanded or sent to exact-name probes. Their omitted coverage sets `truncated`
and prevents a ready verdict, while exact grants are still checked. Results are `resolves_here`,
`resolves_elsewhere`, `unresolved` or `unknown_behind_nat`. The latter cannot
establish health. Semantic store reads are bound to the independently measured
host identity. Missing or mismatched identity leaves routes and backups unknown;
SQLite structural health remains a separate fact. Current route selection joins
release identity, protected managed route and withdrawal records, the selected
observed generation and the complete file hashes. Disk absence alone is not a
withdrawal. A domain with a proven current route gets a handshake to
`127.0.0.1:443` with its SNI name, system roots and mandatory hostname verification.
TLS is `trusted`, `untrusted` or `unreachable`; errors never disable verification.

Backup facts use the existing read-only status readers. SQLite facts reuse the
connected status composition, snapshot reader, service probe, remote listing and
dry-run watermark probe. Coverage is checked per exact database and replica
binding against every prepared database, not by app name. If the existing read
ports cannot enumerate the complete SQLite database set,
the backup set remains unknown rather than asserting complete coverage. Local position and possible loss
remain unknown; a remote watermark does not prove durability. Active data
preparation not represented by a committed release remains unknown rather than
an empty backup set. A missing verification, missed cadence or explicit known
backup degradation can produce `backup_stale`; unknown observations alone cannot.
The SQLite status dependency is source-composed. Its physical acceptance is a
separate gate, not a consequence of this readiness report.

Collection has a fixed 12-second total deadline, four-second inventory and
runtime-group budgets, and one-second remaining probes. Inventory subprocesses
retain their existing three-second cap within the group budget. At most four
probes can remain outstanding, including dependencies that ignore cancellation.
Policy registries, domains and backup summaries are capped at 16 each. The
wire report is capped at 128 KiB. A timed-out probe returns a partial report,
never a healthy fallback. Every isolated copy and dry-run directory is owned by
its request and cleaned on exit. No generic shell, request-selected path,
request-selected host or arbitrary subprocess arguments are accepted.
