# Phase 04: Persistent SQLite and S3-compatible storage recovery

**Depends on:** working disposable deployment. **Goal:** app code changes never endanger database directories, and a real S3-compatible storage restore is demonstrable.

**Status: Approved.** [D11](../../docs/DECISIONS.md#d11-persistent-sqlite-uses-a-mapped-app-user-and-a-host-litestream-unit) and the [persistence contract](../../docs/CONTRACTS.md#persistent-data-and-replication) fix the topology, identities, paths and tool pin. The design is complete. The 2026-10-11 acceptance audit checks only P04-05; the other tasks retain the specific remaining gates below. See [the scrubbed physical evidence](../evidence/p04-pi.md).

### Tasks

- [ ] **P04-01** Implement D11's typed runtime/database declarations, policy destination admission, immutable incarnation/database/binding/epoch identities and store reservations. Deliver D12 compatibility declarations/refusals together with the fixed schema observer, immutable marker/catalog fingerprints and affirmative empty/missing/unreadable distinctions. Add durable quiescence fences and fail-closed app and replica permit startup gates; no implicit initialization. Use policy-rooted paths outside releases, runner ownership, 0700/0600 modes, explicit keep-id/User/Group and container umask 0077. Verify filesystem/mapping on Debian 13 Podman 5.4 with D11's Pi probe. Report storage use and any observed operator quota; do not claim a rootless hard quota. Integrate data mounts/facts into planning, inventory and apply so cleanup/rollback never deletes them.
  **Remaining:**
  - Complete D11's generated-unit held-replica-lock/restart probe on the test Pi. Filesystem/mapping, replacement and ordinary reboot passed; no physical held-lock refusal is recorded.

- [ ] **P04-02** Implement one host runner Litestream 0.5.17 user service per database/binding with **one active replicator per destination**, a lifetime flock and store uniqueness. Use writable DB/WAL/SHM/local metadata and singular structured `replica` config. Order boot before the app without coupling app stops to replication. Test concurrent container writes, held-lock/foreign-owner refusal, strict config validation, replacement/reboot and independent replica quiescence. Every boot/restart/credential-activation path checks durable fences and committed database/binding/epoch/config identities; no app PartOf/BindsTo dependency is added. Process started is not backup ready.
  **Remaining:**
  - Physically attempt a competing replicator and a held-lock/foreign-owner start; prove refusal before either can write to the destination.

  P04-02 cadence checkpoint: content-addressed config revisions, append-only binding commits and the shared credential/cadence replica restart cursor are connected to a replica-only lifecycle and release-metadata commit. Regression tests cover admitted `1m` to `2m`, snapshot changes, exact no-op, fenced storage followed by resume, interruptions around publication/service replacement/binding commit/start, and source-owned resolution. Application effect adapters are absent in the lifecycle tests. Review regressions also cover expired credentials during interrupted cadence activation (settlement before durable cancellation and fresh credential activation), cursor-only continuation of mixed app/cadence preparation, another app advancing the global routing generation, and newly resolved secret bindings requiring ordinary deployment. Concurrent real SQLite writes, replacement, cadence-only changes and ordinary reboot now have physical evidence. The successful connected restart cursor verifies independent stopped-service/job/process state and obtains the lifetime lock. P04-02 remains unchecked for the adversarial exclusion gate listed above.

- [ ] **P04-03** Extend displayed enrollment to install D11's checksum-pinned amd64/arm64 Litestream tarball at its protected versioned executable path, not apt/PATH. Add version/hash inventory. Implement planned `backup credentials set APP` with externally supplied destination-scoped key pairs or temporary key/secret/session-token triples on bounded private stdin, immutable runner-owned 0600 files, received-time/optional-expiry receipts and reference-bound delivery. Default to one operator-provisioned bucket with immutable per-database/epoch prefixes; external provider credentials enforce scope, with separate buckets optional. Use generic S3 endpoint/region/bucket/prefix/path-style settings and structured config without explicit key fields/URL constructor. Verify session-token signing and real storage access; setting a new version restarts only replication. Report age, supplied expiry and failures. No mint helper, provider-specific API or parent/provider token enters Brine. Test least-privilege scope, expired/missing credentials and replacement. Never expose values to apps, argv, stdout, logs, state or public artifacts.
  **Remaining:**
  - Prove the displayed enrollment install and inventory path on the test Pi; the protected arm64 executable was installed by a separate operator drill, not enrollment.
  - Exercise real least-privilege denials outside the admitted destination, missing/expired credentials, and expiry followed by replacement. Successful scoped temporary-credential access/rotation is not a negative scope or expiry test.

  P04-03 storage/tool checkpoint: strict private credential packets, immutable versioned files and metadata-only plan/receipt hooks are implemented behind an injected scope/journal boundary. The pinned release extractor passed against both actual release archives. The authorized arm64 operator drill installed the protected executable, verified version `0.5.17`, executable SHA-256 `47baa971c744f3f0d3ca1f4fe82a7883fc8d4bf67ebe3d673c89ec71364920eb`, root-owned 0755 parents and executable, and a single executable link. The executable was previously absent, so no operator file was replaced. A root-owned operator receipt records the changes. See [the operator drill](../../docs/litestream-operator-drill.md). This is not enrollment or enrollment-undo evidence. The runtime scope/journal adapter and typed replica activation are connected, and real temporary-credential access/rotation passed. P04-03 stays unchecked for enrollment and adverse scope/credential gates listed above.

- [ ] **P04-04** Add read-only backup status, durable remote watermark/verified restore-point evidence, lag/degraded health, credential expiry/renewal-needed and S3-compatible storage network failure reporting and operational runbooks. Implement planned `prepare_restore_point` with durable fencing, quiesced SQLite backup snapshots (including fresh empty staging data), demonstrated atomic create-only S3-compatible upload (never HEAD then PUT), private `sync -wait` upload barriers for exact LTX TXIDs and exact-point receipts; preserve quiescence across replanning/interruption. Record protected lifecycle-verification evidence/freshness; set remote retention disabled and refuse unknown/expiring lifecycle destinations per D11. Do not equate “replicator process started” with “data safely stored”.
  **Remaining:**
  - Deliver connected read-only backup status with a durable remote watermark/verified point, lag/degraded state, expiry/renewal-needed and network-failure reporting, plus operational runbooks.
  - Deliver planned prepare_restore_point for already-written live data, with durable writer/replica quiescence, SQLite backup snapshots and exact LTX sync -wait receipts; interrupt/replan every boundary while retaining the fence. Empty initialization points and isolated restore primitives alone do not cover this operation.
  - Prove competing real conditional uploads leave exactly one winner and unchanged bytes. The Pi initialization tested sequential create/second-create refusal; the earlier gate uploaded conditional snapshots. Neither ran a competing-upload race.
  - Prove protected lifecycle-evidence freshness and unknown/expiring lifecycle refusal against physical admission. The operator supplied no-expiration evidence; unit admission tests are not the adverse storage drill.

- [x] **P04-05** Implement `restore test` from a recorded remote binding/epoch using structured config and mandatory fresh `-o` into isolated, nonpublic data/fixture paths. Support temporary session credentials and refuse insufficient remaining lifetime. Never write into the live DB. Run SQLite `PRAGMA integrity_check` and require an empty `PRAGMA foreign_key_check` result, check a previously committed fixture sequence/marker/commit-time row and report recovered TXID/time and known/unknown loss window with Litestream 0.5.17. Support tagged LTX and immutable SQLite snapshot sources; independently verify snapshot hashes and D12 schema observations/empty proofs. Local file replicas and SDK-signing fakes do not satisfy the S3-compatible storage gate.
  **Evidence:** [Real storage and connected Pi restore](../evidence/p04-pi.md). Both tagged sources, session credentials, exact sentinel/schema/integrity/FK/invariants, private fresh output and unknown loss reporting are verified; source/lifetime/hash/nonmutation refusal tests cover the boundaries.
- [ ] **P04-06** Test application replacement, reboot, proxy outage, S3-compatible storage outage, missing credentials, backup retention and competing replicators, short-lived credential expiry/replacement, subordinate-UID or mode drift, and interruption after quiescence. Reboot/interrupt after replica stop, archive rename, DB swap and new-epoch activation; missing/unreadable/inconsistent permits must block both writers and replication, and live-restore recovery must never activate the prior epoch. Test the actual pinned arm64 binary/user units on the Pi; preserve scrubbed evidence. Write a separate operator-approved **live restore runbook**, not an autonomous command.
  **Remaining:**
  - Run physical proxy/storage outages, missing credentials, retention hazards, competing replicators, actual credential expiry/replacement, and subordinate-UID/mode drift.
  - Reboot/interrupt after replica stop, archive rename, DB swap and new-epoch activation. Cover missing/unreadable/inconsistent permits on actual startup and never reactivate the prior live-restore epoch. Ordinary reboot, injected-fence startup and interrupted initialization are narrower evidence.
  - Write the separate operator-approved live restore runbook. No live restore was run.

- [ ] **P04-07** Separate app migration policy from deployment: reject implicit unreviewed migrations; require an explicit migration plan, a backup/restore point and compatible rollback semantics before considering migration automation.
  **Remaining:**
  - Deliver the separate reviewed migration-plan workflow and verified pre-migration restore coverage for every affected database, with explicit compatible rollback semantics. Reviewed first initialization is not an existing-schema migration.
  - Complete T16's physical schema-change and incompatible manual rollback/automatic compensation refusal drill, including reconcile/resolve without an old writer or database rewind. Current declaration/admission/permit tests and compatible compensation are partial evidence.


- [ ] **P04-08** Persistent removal, retention and purge per D8 (needs P04-01 to P04-04 and P03-09). Removal proves a fresh remote restore point, quiesces writers and replicator (including lifetime-lock ownership), and journal-renames the same-filesystem data tree under an immutable archive ID bound to incarnation, recorded paths and every replica epoch. Destination authorization/renewable credential references outlive removal; short-lived credentials may need operator renewal. A recreated app receives new incarnation and replica prefixes. Retention runs 30 days from commit with a restorable backup set throughout, and removal refuses if an S3-compatible storage lifecycle rule or running replicator would break that. Expiry and `data purge ARCHIVE_ID` act by ID only, refuse live or reused paths and destinations, and early purge needs its own explicit reviewed plan and apply under the single enrolled identity. Tests: refusal by default, the retention boundary, remove-recreate-expire, active replication, and interruption during archive and purge (T22).
  **Remaining:**
  - Archive preparation now has immutable ID/manifest and append-only intent/evidence stages, fresh independent remote coverage, and writer/replica/lifetime-lock quiescence through the enrolled-identity `host archive-prepare` surface. It stops/fences but does not rename or retire data. Incomplete attempts refuse replay; interruption adoption remains open. Initialized multi-epoch preparation refuses at planning and is rechecked before fence claim or writer stop. Enrolled `host archive-retire ARCHIVE_ID` now journals owned runtime cleanup and no-replacement same-filesystem rename, then atomically retires active ownership/release reservations. Recreation uses fresh incarnation/database/binding/epoch/prefix identities. `host archive-abandon ARCHIVE_ID` supports every pre-manifest preparation stage and its own interrupted abandonment intent, freshly re-verifies ownership/schema/quiescence and journals exact fence release without moving data, restoring normal startup permission without launching services. Persistent-aware cleanup verifies actual owned units before intent; a pre-effect cleanup intent is abandonable only while every recorded runtime/data artifact remains pristine. Rename uses pinned no-follow parent FDs and ID-only leaves, with swap-race regressions. Actual partial cleanup/rename dispositions still refuse ordinary replay and abandonment. ID-only `host archive-reconcile` now inspects and settles runtime cleanup, source-only rename, archive-only receipt adoption, partial multi-root movement and final retirement under exact ownership, independent quiescence and lifetime-lock verification. Initialized recovery independently restores the retained original remote point again; never-written recovery freshly verifies emptiness at either location. Missing/replaced/conflicting or out-of-order paths refuse. No fence is manually cleared or service started/stopped. Ongoing restorable retention/renewal, expiry/purge and physical evidence remain open. Removal now refuses every active persistent incarnation, including one without a committed release, rather than reporting a misleading prepared-only no-op. The connected SQLite removal path is implemented locally below; physical acceptance remains open.
  - Local refusal evidence covers prepared allocations, interrupted initialization with a held fence, settled `not_initialized`, and successful initialization without a release. Initialization journals, fences, reservations and verified restore receipts remain unchanged. Connected removal does not save a no-op plan. Physical verification and integration with normal removal remain open.
  - Implement retained destination authorization/renewal, 30-day restorable retention and lifecycle refusal (the retirement receipt clock is implemented, not the ongoing guarantee), ID-only expiry/purge with explicit reviewed deletion authority, not an operator/agent role split.
  - Complete T22 refusal, retention-boundary, remove-recreate-expire, active-replica and interrupted archive/purge tests, including the prepared-incarnation cases below and an authorized physical fixture.

- [ ] **P04-09** `restore live` per D8 (needs P04-05 and P04-06): a planned, policy-gated (`allow_agent_live_restore`, default false) replacement of an app's database from a chosen backup. It takes a fresh restore point first, quiesces writers and replicator, integrity-checks the restored copy before swap-in, and recovers after interruption. Preserve the original DB/WAL/SHM/metadata bundle; resume replication with a new epoch/prefix and empty local metadata, never append older restored data into the prior LTX chain. Until this ships, live restore stays the P04-06 operator runbook.
  **Remaining:**
  - Implement planned default-denied allow_agent_live_restore with a fresh pre-swap restore point, quiescence, isolated integrity verification and preserved original DB/WAL/SHM/metadata bundle.
  - Implement and interrupt-test journaled DB swap/recovery, new epoch/prefix and empty metadata activation; prove the old epoch never resumes. Complete P04-06 and its operator-approved runbook first.


### P04-07 policy delivery and implementation gate

**Status: Approved.** D12 and the [Schema migrations contract](../../docs/CONTRACTS.md#schema-migrations) define per-database release compatibility, a separate typed migration plan, verified restore-point prerequisites and schema-aware app rollback refusal. Migration automation is not implemented by this policy delivery.

The checkbox remains open. P04-01 now supplies runtime/database references, current schema observations, immutable definitions and compatibility declarations through stored plans, hashes, connected preflight and fail-closed writer permits. Planning refuses incomplete declarations and incompatible current/rollback schemas; app lifecycle planning collects persistent facts after #84. Reviewed empty initialization has its own fenced plan. None of this is a migration executor for an existing schema.

T16 still needs the physical reviewed schema-change and incompatible manual rollback/automatic compensation refusal evidence. Reconcile and resolve must prove they do not restart incompatible old code or reuse stale compatibility proof. See the remaining list above and the matrix audit.

Later migration execution additionally depends on P04-04 backup evidence and P04-05 isolated restore receipts, fresh coverage of quiesced data and compatible rollback releases. Breaking migrations stay outside routine automation. D8 keeps live restore separate and policy-gated. D11's storage and replication design is unchanged by this task.

### Exit gate

- [ ] **Phase 04 acceptance.** Replacement by a new environment release and ordinary reboot preserved known writes; real isolated storage restore and independent live/restored checks passed. The complete required matrix evidence below has not passed.

  **Remaining:**
  - Complete T14 outage/missing/expired-credential degradation, T15 physical competing-replicator refusal, T16 schema-change rollback/compensation refusal and P04-08's T22 archive/retention/purge evidence and T23's full cross-surface redaction audit. Preserve the existing acceptance text and required evidence set.
  - A distinct pinned-image replacement was not exercised. The observed new release changed environment only; do not report an image-change drill as passed.

Known writes survive a new app release and reboot. A real isolated restore from S3-compatible storage passes database integrity/invariant checks. Live data was never touched during the restore. Recovery-point limits and failure modes are documented.

**Evidence:** T12-T16, T19, T22-T23. Asynchronous replication **cannot guarantee zero loss of last writes**; add periodic verified restore drills.


### Parallel lanes after D11 merges

The contract enables independent package work immediately. Shared schema and orchestration edits have one owner; concurrent implementation is not concurrent writes to the same files. Each lane adds its own package tests. The coordinator owns final edits to this plan and shared contract/decision documents.

| Lane | Tasks and owned files | Gate and integration |
| --- | --- | --- |
| Data foundation | P04-01. New `internal/data/`; persistence fields in `internal/spec/`, `internal/policy/`, `internal/plan/`, `internal/target/`, `internal/store/`; data facts in `internal/inventory/`. | Starts immediately. Owns shared types/store migrations. P04-02/P04-03 supply typed requirements rather than editing these files. |
| Replication | P04-02. New `internal/replication/`; replica/app unit rendering in `internal/quadlet/`; activation/quiescence integration in `internal/apply/`. | Package/config/lock tests start in parallel from the contract. Data mounts and connected activation follow P04-01's schema checkpoint. Owns app/replica orchestration until P04-08/P04-09 begin. |
| Tool and credentials | P04-03. New `internal/backupcredentials/` for generic credential delivery/versioning; `internal/enroll/`; replica-tool collection in a new `internal/inventory/litestream.go` and its tests. | Starts in parallel. No edits to the foundation's inventory files or replica renderer. Uses P04-02's typed config/unit boundary to activate rotation after both merge. |
| Restore | P04-05. New `internal/restore/` and fixtures under its `testdata/`. | Isolated restore/checker tests start in parallel against injected binding/credential readers. Connected command/dispatcher wiring is serialized after P04-01 to P04-03. Real S3-compatible storage gate also needs P04-04's remote evidence. |

P04-04 follows working replication/credential boundaries and owns backup observation/runbook files plus serialized command wiring. P04-06 follows P04-01 to P04-05 and owns physical drill evidence/runbooks. P04-07 may draft migration invariants/runbook tests in parallel, but its spec/policy/apply integration waits for those owners; no implicit migrations ship meanwhile. P04-08 follows P04-01 to P04-04 and P03-09, then owns archive/purge store/apply extensions after the foundational owners release them. P04-09 follows P04-05/P04-06 and the archive/recovery integration contract; it owns live-swap store/apply extensions after P04-08. Do not mark a task done for a config renderer, mock or this design alone.

### P04-08 prepared-incarnation retirement

**Status: Approved.** This is required execution work within P04-08, not a
completed cleanup capability.

**Problem and evidence.** A physical interruption drill killed an empty-data
initialization runner after `restore_point_intent`. The retained journal had
`intent`, `quiesced`, `restore_point_intent`; its fence stayed held. The detached
reconcile runner previously used only deployment reconciliation, leaving the
inner initialization untouched. The initialization-aware runner now observes
empty data, records `not_initialized` and atomically releases that attempt's
fence, without replaying upload or schema statements. Unknown data or a
committed schema without its exact verified restore receipt remains fenced.
The outer interrupted task receipt stays immutable. This does not free the
active incarnation, allocated directory or replica destination reservations.

The original reproduction returned `kind: "no-op"`, `diff: null`,
`conflicts: []` with no committed release. The safety prerequisite now loads
active data incarnation ownership alongside release heads and refuses removal
with `persistent_archive_required`, without saving a plan or changing data.
`internal/store/data_init.go` still retains the consumed attempt and active
incarnation. The separate enrolled archive workflow now implements preparation, retirement, abandonment and interruption recovery; the connected SQLite removal path is implemented locally below.
Reproduce on an authorized disposable fixture by preparing data, planning
initialization, interrupting after the durable restore-point intent, running
reconcile, and then planning remove. Record the inner journal and fence,
active incarnation, bindings and filesystem identities before and after.
The current schema-v3 `resolve` contract accepts deploy and secret assignment
receipts only. It cannot retire initialization or data allocations. Do not
broaden resolve to replay initialization or clear unknown fences.

**Operation to implement.** Extend planned `remove_app` to recognize an active
prepared incarnation even without a release head. Bind its incarnation,
databases, replica bindings/epochs, allocation receipts, initialization attempt
and fences in the immutable ownership baseline. Under the host lock, freshly
prove that no writer, replica process, manager job or lifetime-lock owner exists.
Require initialization settlement first; uncertain evidence must refuse without
clearing a fence. Archive the owned same-filesystem data tree by journaled
rename and retain immutable identities/history. Commit an archive receipt and
retire only that incarnation's active reservations atomically. Never delete data
or remote objects. Recreate must get new incarnation and destination prefixes.

The archive contract must explicitly distinguish a never-written allocation
from initialized data. For affirmatively empty data with no writer history,
retain the allocation/empty observation as archive evidence instead of inventing
a remote backup receipt. This narrow case must not weaken P04-08's fresh remote
restore-point and 30-day retention requirements for any initialized or unknown
data. Define its retention and expiry behavior with the archive model before
implementation. A filesystem-only deletion or SQL reservation release is not a
contract-consistent shortcut.

**Acceptance criteria.** Add T22 cases for prepared-only, consumed
`not_initialized`, successful initialization without a release, and unknown
initialization. Prepared and settled-empty cases must produce an executable
archive plan rather than no-op. Unknown/held-fence and active writer/replica
cases must refuse without effects. Interrupt archive intent, rename and
retirement commit; reconcile by exact receipt/ownership inspection. Repeated
remove must be a no-op only after retirement. Remove/recreate/expire must not
touch the new incarnation or reuse its remote prefix. Retain schema/restore and
initialization receipts, enforce archive retention and purge policy, and prove
all boundaries on a separately authorized disposable physical fixture.

#### P04-08 prepared-root admission correction

Status: Approved. Reuse retained preparation lock/rename proofs only after fresh read-only inspection matches the exact root/device/inode/filesystem, through the same evidence composition used by persistent inventory. Local real-filesystem archive-facts regression checks admission, no planning probe artifacts and substituted-root refusal. Bounded concurrent live-WAL archive-candidate coverage uses separate store handles; no speculative SQLite workaround is added. This correction does not complete P04-08 or T22.

### P04-08 normal-removal integration checkpoint

Status: Approved local implementation, pending independent review and connected CI.
Normal `remove_app` now reviews SQLite archive summaries and `apply` submits the
existing archive engine as `sqlite_retire`. Factory, dispatcher, jobs, strict
machine responses and human `archive sqlite inspect|resolve` routes share the
protected Store settlement. Local temporary-Store/SQLite tests exercise released,
unreleased initialized, allocated-empty with and without a point, multi-database,
interruption, resolver and lost-reply paths. Zero-point absence uses protected
allocation/negative-history plus a complete physical census, not an invented
preparation expectation. No physical acceptance box is checked. T22 and Plan 010
still own named-host, provider retention, reboot and purge acceptance.

### P04-08 retained maintenance implementation checkpoint

**Status: Approved.** Continue the same P04-08 task with thirty-day restorable retention, archive-scoped credential renewal, expiry and archive-ID-only local purge. The single enrolled identity applies throughout. Early purge's explicit reviewed plan/application is its deliberate opt-in; no separate operator/agent role flag is introduced.

Domain and filesystem groundwork includes immutable deadline/namespace plans, retention proof preservation, journaled tree deletion/adoption, exact archives-parent identity, no-follow bounded traversal and original lifetime locks before the first deletion claim. Append-only store records preserve review/deletion/proof history across reopen. A separate archive credential delivery service preserves exact archive/binding/epoch scope, private immutable versions and held fences, with no activation interface; partial versions remain reserved and sealed unknown outcomes are inspected rather than blindly overwritten.

Connected runtime and machine command wiring now provide reviewed verification/purge/expiry, exact-scope credential renewal, metadata-only status and journaled deletion recovery. Host admission uses the original prepared root, exact original held fence and destination/target policy; original manager and source/archive mount checks ignore unrelated recreated writers. Verification restores the original remote source with renewed sealed or original exact-version credentials, and clips proof lifetime to protected destination evidence, credential expiry and the unchanged deadline. Local regressions include original-scope health/storage, fresh-incarnation isolation, manager/PID/job/cgroup and mount refusal, initialized exact-source/schema/cutoff proof checks, an independent fake-provider snapshot restore and ordered multi-root purge recovery.

Queued full local test/race suites, Linux/Darwin vet, build, lint, structure and vulnerability gates passed. Exact-head CI remains a delivery gate. Physical acceptance must still exercise initialized retention with actual provider access, issuer renewal/expiry, protected namespace/process races and the thirty-day lifecycle on the separately authorized disposable fixture. No provider or physical success is claimed from local tests. P04-08 and T22 remain unchecked.


### November 8, 2026 audit continuation deferred

**Status: Approved, deferred.** The owner goals in `/work/reports/GOALS.md`
prioritize browser-playground framework parity. This lane finishes only its
in-flight persistent recovery-execution source unit and its already-planned
independent source review, records bounded corrections and cleanup, then stops.
Do not start a successor unit, new experiment, broad acceptance campaign,
installation or release. Resume requires later prioritization under those goals.

The unmerged local audit source contains reviewed-and-corrected root generation
capture, separate storage history/current observations, preparation source
identity association and the recovery-execution port. Local source is not shipped
behavior. Schema changes remain source/test-only; installed state was not changed.
The exact final branch, head, source-review result and retained resources are in
`/work/reports/wave-20261106/audits2/brine/HANDOFF.md` and `STATUS.md`.
The final recovery unit is recorded under `009-U4-recovery-execution/` in that
report bundle. Do not repeat earlier dependency commits when resuming it.

The following work remains unchecked and deferred. These are audit unit numbers,
not the Phase 09 SpacetimeDB plan.

- [ ] **Complete Audit Plan 009 source correspondence.** Connect the exact 007
  preparation association through change facts, Claim, source guards, forward and
  abandon/recovery checks, immutable event/capacity history and activation.
  Consume the selected 25-role construction identity representation and actual
  boot-aware correspondence throughout. Keep original records unchanged. Do not
  replace generation keys with same-looking local inode/device values, rewrite
  historical IDs, or turn missing/corrupt history into weaker admission.
  Relevant source is `internal/store/sqlite_change_*`,
  `internal/host/sqlite_change_*`, `internal/sqliteprep/source_identity.go` and
  `internal/sqliteswap/construction_identity*`.
- [ ] **Finish bounded materialization and recovered construction ownership.**
  WAL normalization remains unsupported. Reopened unsealed construction still
  lacks the selected durable child/exclusion proof. Follow the reviewed design
  under `009-U4-prerequisites/`, including `DESIGN.md`, `SYNTHESIS.md`,
  `IDENTITY-CONTRACT.md`, `ALLOCATION-CONTRACT.md` and `WIRE-DISPOSITION.md`.
  Do not restart the rejected WAL experiments or infer helper absence from task
  status, a guessed process ID or an ownership record alone. Logical reservation
  is not a filesystem quota. Codec/budget/helper changes must be connected and
  tested together before claiming acceptance.
- [ ] **Complete planning and engine wiring.** The bounded isolated planning
  catalog observation, U5 real command/service composition, exact new-epoch
  authorization/probe and admitted physical change remain unfinished. Do not
  open the original SQLite source during change quiescence to fill that gap or
  fabricate a successful remote-prefix observation.
- [ ] **Connect protected activated placement.** Retain immutable original
  allocation and exact promoted-candidate/activation history separately from
  current metadata. Existing activated/unreleased stronger-scope refusals stay
  in force until their exact association is implemented. Preserve the ordinary
  multi-epoch archive refusal. An old allocation cannot gain empty authority
  from a newer directory or baseline.
- [ ] **Qualify prospective unreleased plans.** The genuine prospective path
  previously refused with `backup_credential_unknown`. Completed allocation-plan
  selection was tested, not prospective/refreshed-plan qualification. Preserve
  that gate. See `007-UP1/RESULT.md` for the exact successful and unproven paths.
- [ ] **Run complete integration gates before any delivery.** Current full
  normal/race, exact-head CI and merge remain unproved for the unmerged audit
  continuation. Preserve U3's broad-normal admission assertion/timeout, both U4
  aggregate race timeouts, the preparation review's 180.092-second
  physical-refusal race timeout, and driver-level non-passes. Focused passing
  controls do not erase those failures or prove a timing cause. No automatic
  broad rerun is part of this wind-down.
- [ ] **Keep physical acceptance separate.** Real Podman, provider retention,
  enrolled confinement, reboot/remount, ext4 and arm64 runtime, helper lifetime
  and actual WAL/activation acceptance require their existing named-target
  authorization and evidence. Tagged current-XFS metadata and scripted
  container/service/remote fixtures are not substitutes.

Other unfinished audit work also stays deferred: Plan 012 restore composition
and maintenance/withdrawal integration, Plan 013 real process/publisher/ack/drain
and qualified-absence/setup-recovery joins, and Plan 014's unmet release trigger.
Their exact local checkpoints, evidence and limits are indexed in the same
`STATUS.md`; Phase 06 owns release readiness. No deployment or provider cleanup
is authorized by this note. Clean source/report artifacts may remain for that
future consumer; runtime fixtures must be removed, and worktree retirement must
respect live shared helper processes.

#### Final in-flight source disposition

The recovery-execution unit completed its one source review. Parent correction
`1177682a` fixes both reproduced pre-effect refusal findings: every database must
pass cursor inspection, and exact retained qualification is checked before any
cursor continuation effect. Missing dependencies of a present qualification
cannot select the absent/legacy path. Permanent regressions pass normally and
under race testing, with affected static checks. The bounded source remains
local and unmerged. Full integration, CI and operational acceptance above are
still deferred. Final retained branch/pin, limits and cleanup are recorded in
`/work/reports/wave-20261106/audits2/brine/closeout/RESULT.md`. No successor task
is authorized by this checkpoint.
