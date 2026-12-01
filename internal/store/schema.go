package store

const schemaV38 = `
CREATE TABLE target (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    id TEXT,
    host_key_fingerprint TEXT,
    generation INTEGER NOT NULL DEFAULT 0 CHECK (generation >= 0),
    store_revision INTEGER NOT NULL DEFAULT 0 CHECK (store_revision >= 0),
    CHECK ((id IS NULL) = (host_key_fingerprint IS NULL))
) STRICT;
INSERT INTO target (singleton) VALUES (1);

CREATE TABLE apps (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    current_release_id TEXT REFERENCES releases(id),
    writer_start_operation_id TEXT REFERENCES operations(id),
    retired_at TEXT,
    retiring_operation_id TEXT REFERENCES operations(id),
    archive_id TEXT UNIQUE,
    archive_expires_at TEXT,
    archive_receipt BLOB CHECK (length(archive_receipt) <= 65536),
    UNIQUE (id, name),
    CHECK ((archive_id IS NULL) = (archive_expires_at IS NULL)),
    CHECK (archive_id IS NULL OR retired_at IS NOT NULL)
) STRICT;
CREATE UNIQUE INDEX active_app_name ON apps (name) WHERE retired_at IS NULL;

CREATE TABLE plans (
    id TEXT PRIMARY KEY,
    app TEXT NOT NULL,
    app_id TEXT REFERENCES apps(id),
    database_id TEXT REFERENCES databases(id),
    archive_id TEXT,
    kind TEXT NOT NULL,
    canonical BLOB NOT NULL CHECK (length(canonical) <= 16777216),
    content_hash TEXT NOT NULL,
    desired BLOB CHECK (length(desired) <= 16777216),
    desired_hash TEXT,
    decision_input BLOB CHECK (length(decision_input) <= 16777216),
    CHECK ((desired IS NULL) = (desired_hash IS NULL))
) STRICT;
CREATE INDEX plans_app_kind ON plans (app, kind);
CREATE UNIQUE INDEX plans_archive_id ON plans (archive_id) WHERE kind = 'archive_plan' AND archive_id IS NOT NULL;

CREATE TABLE releases (
    id TEXT PRIMARY KEY,
    app_id TEXT NOT NULL REFERENCES apps(id),
    plan_id TEXT NOT NULL REFERENCES plans(id),
    operation_id TEXT NOT NULL UNIQUE REFERENCES operations(id),
    previous_id TEXT REFERENCES releases(id),
    content BLOB NOT NULL CHECK (length(content) <= 16777216),
    content_hash TEXT NOT NULL,
    committed_at TEXT NOT NULL
) STRICT;
CREATE INDEX releases_app ON releases (app_id);

CREATE TABLE operations (
    id TEXT PRIMARY KEY,
    plan_id TEXT REFERENCES plans(id),
    requester TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    kind TEXT NOT NULL,
    app TEXT NOT NULL,
    app_id TEXT REFERENCES apps(id),
    secret_ref TEXT NOT NULL,
    recovery_of TEXT REFERENCES operations(id),
    input BLOB CHECK (length(input) <= 16777216),
    input_hash TEXT,
    outcome BLOB CHECK (length(outcome) <= 65536),
    effect_state TEXT,
    effect_fence_id TEXT,
    archive_id TEXT,
    archive_plan_id TEXT REFERENCES plans(id),
    archive_op_id TEXT,
    archive_claim BLOB CHECK (length(archive_claim) <= 65536),
    archive_coverage BLOB CHECK (length(archive_coverage) <= 1048576),
    archive_manifest BLOB CHECK (length(archive_manifest) <= 1048576),
    archive_recovery BLOB CHECK (length(archive_recovery) <= 1048576),
    CHECK ((input IS NULL) = (input_hash IS NULL)),
    CHECK ((archive_id IS NULL) = (archive_plan_id IS NULL)),
    CHECK ((archive_id IS NULL) = (archive_op_id IS NULL)),
    CHECK ((archive_id IS NULL) = (archive_claim IS NULL)),
    UNIQUE (requester, idempotency_key)
) STRICT;
CREATE INDEX operations_app ON operations (app, updated_at DESC, id DESC);
CREATE UNIQUE INDEX initialization_attempt ON operations(secret_ref) WHERE kind='data_init_apply' AND effect_state IS NOT NULL;
CREATE INDEX operations_unfinished ON operations (state, app);
CREATE UNIQUE INDEX unresolved_source ON operations (recovery_of)
    WHERE recovery_of IS NOT NULL AND state NOT IN ('failed', 'recovery_required');
CREATE UNIQUE INDEX operations_archive_id ON operations (archive_id) WHERE archive_id IS NOT NULL;
CREATE UNIQUE INDEX operations_archive_plan_id ON operations (archive_plan_id) WHERE archive_plan_id IS NOT NULL;
CREATE UNIQUE INDEX operations_archive_op_id ON operations (archive_op_id) WHERE archive_op_id IS NOT NULL;
CREATE INDEX operations_app_archive ON operations (app_id) WHERE archive_id IS NOT NULL;

CREATE TABLE events (
    operation_id TEXT NOT NULL REFERENCES operations(id),
    seq INTEGER NOT NULL CHECK (seq > 0),
    kind TEXT NOT NULL,
    state TEXT NOT NULL,
    payload BLOB NOT NULL CHECK (length(payload) <= 4096),
    created_at TEXT NOT NULL,
    PRIMARY KEY (operation_id, seq)
) WITHOUT ROWID, STRICT;

CREATE TABLE databases (
    id TEXT PRIMARY KEY,
    app_id TEXT NOT NULL REFERENCES apps(id),
    name TEXT NOT NULL,
    policy_hash TEXT NOT NULL,
    allocation_plan_id TEXT REFERENCES plans(id),
    allocation BLOB CHECK (length(allocation) <= 65536),
    binding_id TEXT NOT NULL UNIQUE,
    epoch_id TEXT NOT NULL UNIQUE,
    endpoint TEXT NOT NULL,
    bucket TEXT NOT NULL,
    prefix TEXT NOT NULL,
    binding BLOB NOT NULL CHECK (length(binding) <= 65536),
    replica BLOB NOT NULL CHECK (length(replica) <= 65536),
    definitions BLOB CHECK (length(definitions) <= 1048576),
    initialized_by TEXT REFERENCES operations(id),
    writer_attempted INTEGER NOT NULL DEFAULT 0 CHECK (writer_attempted IN (0, 1)),
    credential_version INTEGER CHECK (credential_version > 0),
    fence_id TEXT UNIQUE,
    fence_owner TEXT REFERENCES operations(id),
    pending_replica_change TEXT REFERENCES plans(id),
    CHECK ((fence_id IS NULL) = (fence_owner IS NULL)),
    UNIQUE (app_id, name),
    UNIQUE (endpoint, bucket, prefix),
    UNIQUE (id, binding_id, epoch_id)
) STRICT;

CREATE TABLE secrets (
    id TEXT UNIQUE,
    app_id TEXT NOT NULL REFERENCES apps(id),
    database_id TEXT REFERENCES databases(id),
    kind TEXT NOT NULL CHECK (kind IN ('app_secret', 'active_credential', 'archive_credential')),
    name TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    artifact BLOB NOT NULL CHECK (length(artifact) <= 65536),
    producing_operation_id TEXT REFERENCES operations(id),
    CHECK ((kind = 'app_secret') = (database_id IS NULL))
) STRICT;
CREATE UNIQUE INDEX app_secret_version ON secrets (app_id, name, version) WHERE kind = 'app_secret';
CREATE UNIQUE INDEX database_credential_version ON secrets (database_id, kind, version) WHERE database_id IS NOT NULL;

CREATE TABLE backup_points (
    id TEXT PRIMARY KEY,
    database_id TEXT NOT NULL,
    binding_id TEXT NOT NULL,
    epoch_id TEXT NOT NULL,
    origin_id TEXT REFERENCES backup_points(id),
    source BLOB CHECK (length(source) <= 65536),
    prepared INTEGER NOT NULL DEFAULT 0 CHECK (prepared IN (0, 1)),
    prepared_scope BLOB CHECK (length(prepared_scope) <= 65536),
    cutoff TEXT,
    producing_operation_id TEXT REFERENCES operations(id),
    initialization_operation_id TEXT UNIQUE REFERENCES operations(id),
    initialization_receipt BLOB CHECK (length(initialization_receipt) <= 65536),
    consumed_by_operation_id TEXT REFERENCES operations(id),
    FOREIGN KEY (database_id, binding_id, epoch_id) REFERENCES databases (id, binding_id, epoch_id),
    CHECK (origin_id IS NULL OR origin_id <> id),
    CHECK ((origin_id IS NULL) = (source IS NOT NULL))
) STRICT;
CREATE INDEX backup_points_scope ON backup_points (database_id, binding_id, epoch_id);
CREATE INDEX backup_points_producer ON backup_points (producing_operation_id);

CREATE TABLE udp_reservations (
    id TEXT PRIMARY KEY,
    app TEXT NOT NULL,
    incarnation TEXT NOT NULL,
    family TEXT NOT NULL CHECK (family IN ('ipv4', 'ipv6')),
    bind_address TEXT NOT NULL,
    host_port INTEGER NOT NULL CHECK (host_port BETWEEN 1024 AND 65535),
    state TEXT NOT NULL CHECK (state IN ('staged', 'active', 'releasing', 'released')),
    owner TEXT REFERENCES operations(id),
    created_by TEXT NOT NULL REFERENCES operations(id),
    released_by TEXT REFERENCES operations(id),
    canonical BLOB NOT NULL CHECK (length(canonical) <= 4096),
    FOREIGN KEY (incarnation, app) REFERENCES apps (id, name),
    CHECK ((state IN ('staged', 'releasing')) = (owner IS NOT NULL)),
    CHECK ((state = 'released') = (released_by IS NOT NULL))
) STRICT;
CREATE UNIQUE INDEX udp_live_endpoint ON udp_reservations (bind_address, host_port) WHERE state <> 'released';
CREATE UNIQUE INDEX udp_one_claim ON udp_reservations (app) WHERE state = 'staged';
CREATE UNIQUE INDEX udp_one_holder ON udp_reservations (app) WHERE state IN ('active', 'releasing');

PRAGMA user_version = 38;
`
