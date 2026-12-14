CREATE TABLE store_checkpoint (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    token TEXT NOT NULL
);

CREATE TABLE connections (
    app TEXT NOT NULL,
    id TEXT NOT NULL,
    origin TEXT NOT NULL,
    account TEXT NOT NULL,
    key_x TEXT NOT NULL,
    key_y TEXT NOT NULL,
    enrollment_id TEXT NOT NULL,
    enrollment_receipt BLOB NOT NULL CHECK (length(enrollment_receipt) = 32),
    enrollment_expires INTEGER NOT NULL,
    activated INTEGER NOT NULL DEFAULT 0 CHECK (activated IN (0, 1)),
    status TEXT NOT NULL CHECK (status IN ('enrollment_pending', 'active', 'inactive')),
    generation TEXT NOT NULL,
    fingerprint BLOB NOT NULL CHECK (length(fingerprint) = 32),
    refresh_expires INTEGER NOT NULL,
    awaiting_op TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (app, id),
    UNIQUE (app, enrollment_id),
    CHECK (status <> 'active' OR activated = 1)
);

CREATE TABLE fingerprints (
    app TEXT NOT NULL,
    fingerprint BLOB NOT NULL CHECK (length(fingerprint) = 32),
    connection TEXT NOT NULL,
    expires INTEGER NOT NULL,
    PRIMARY KEY (app, fingerprint),
    FOREIGN KEY (app, connection) REFERENCES connections (app, id)
);

CREATE TABLE challenge_replays (
    key_id TEXT NOT NULL,
    nonce TEXT NOT NULL,
    expires INTEGER NOT NULL,
    PRIMARY KEY (key_id, nonce)
);
CREATE INDEX challenge_replays_expiry ON challenge_replays (expires);

CREATE TABLE challenges (
    nonce TEXT PRIMARY KEY NOT NULL,
    client_nonce TEXT NOT NULL,
    app TEXT NOT NULL,
    connection TEXT NOT NULL,
    key_id TEXT NOT NULL,
    operation TEXT NOT NULL,
    generation TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('activate_enrollment', 'rotate', 'recover', 'ack', 'lease', 'terminal')),
    issued INTEGER NOT NULL,
    expires INTEGER NOT NULL,
    FOREIGN KEY (app, connection) REFERENCES connections (app, id)
);
CREATE INDEX challenges_expiry ON challenges (expires);

CREATE TABLE leases (
    operation TEXT PRIMARY KEY NOT NULL,
    lease_id TEXT UNIQUE NOT NULL,
    app TEXT NOT NULL,
    connection TEXT NOT NULL,
    claim_before INTEGER NOT NULL,
    max_recovery_expires INTEGER NOT NULL CHECK (max_recovery_expires > claim_before),
    closed INTEGER NOT NULL DEFAULT 0 CHECK (closed IN (0, 1)),
    body BLOB NOT NULL,
    FOREIGN KEY (app, connection) REFERENCES connections (app, id)
);

CREATE TABLE manifest_versions (
    app TEXT NOT NULL,
    origin TEXT NOT NULL,
    root_epoch TEXT NOT NULL,
    root_id TEXT NOT NULL,
    version TEXT NOT NULL,
    digest BLOB NOT NULL CHECK (length(digest) = 32),
    root_public BLOB NOT NULL CHECK (length(root_public) = 32),
    body BLOB NOT NULL CHECK (length(body) BETWEEN 1 AND 32768),
    signature BLOB NOT NULL CHECK (length(signature) = 64),
    not_before INTEGER NOT NULL,
    expires INTEGER NOT NULL,
    PRIMARY KEY (app, origin, version)
);

CREATE TABLE manifest_heads (
    app TEXT NOT NULL,
    origin TEXT NOT NULL,
    root_epoch TEXT NOT NULL,
    root_id TEXT NOT NULL,
    version TEXT NOT NULL,
    digest BLOB NOT NULL CHECK (length(digest) = 32),
    PRIMARY KEY (app, origin),
    FOREIGN KEY (app, origin, version) REFERENCES manifest_versions (app, origin, version)
);

CREATE TABLE operations (
    id TEXT PRIMARY KEY NOT NULL,
    app TEXT NOT NULL,
    connection TEXT NOT NULL,
    generation TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('dispatch_recorded', 'committed', 'rejected', 'uncertain', 'payload_expired', 'acknowledged')),
    owner TEXT NOT NULL,
    dispatch_until INTEGER NOT NULL,
    started INTEGER NOT NULL DEFAULT 0 CHECK (started IN (0, 1)),
    sender_key TEXT NOT NULL,
    manifest_root_epoch TEXT NOT NULL DEFAULT '',
    manifest_root_id TEXT NOT NULL DEFAULT '',
    manifest_version TEXT NOT NULL DEFAULT '',
    manifest_digest BLOB NOT NULL DEFAULT X'',
    recipient BLOB NOT NULL CHECK (length(recipient) = 32),
    fingerprint BLOB NOT NULL CHECK (length(fingerprint) = 32),
    recovery_expires INTEGER NOT NULL DEFAULT 0,
    receipt BLOB CHECK (length(receipt) = 32),
    encapsulated_key BLOB CHECK (length(encapsulated_key) = 32),
    ciphertext BLOB CHECK (length(ciphertext) BETWEEN 17 AND 4096),
    UNIQUE (app, connection, generation),
    FOREIGN KEY (id) REFERENCES leases (operation),
    FOREIGN KEY (app, connection) REFERENCES connections (app, id)
);
CREATE INDEX operations_dispatch ON operations (state, dispatch_until);
CREATE INDEX operations_recovery ON operations (recovery_expires) WHERE ciphertext IS NOT NULL;
PRAGMA user_version = 2;
