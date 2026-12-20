package events

const capsuleSchema = `
CREATE TABLE capsules (
 id TEXT PRIMARY KEY, repo TEXT NOT NULL, origin_operation TEXT NOT NULL UNIQUE,
 status TEXT NOT NULL CHECK(status IN ('OPEN','INVESTIGATING','RESOLVED','DISMISSED')),
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, title TEXT NOT NULL,
 resolved_at INTEGER, resolution_reason TEXT NOT NULL
) STRICT;
CREATE INDEX capsule_created ON capsules(created_at DESC,id DESC);
CREATE INDEX capsule_repo ON capsules(repo,created_at DESC,id DESC);
CREATE INDEX capsule_status ON capsules(status,created_at DESC,id DESC);

CREATE TABLE capsule_executions (
 id INTEGER PRIMARY KEY, capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
 operation TEXT NOT NULL, executable TEXT NOT NULL, arguments TEXT NOT NULL, directory TEXT NOT NULL,
 started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL CHECK(finished_at>=started_at),
 outcome TEXT NOT NULL CHECK(outcome IN ('PASSED','FAILED','CANCELED','TIMED_OUT','INFRASTRUCTURE')),
 exit_code INTEGER, commit_sha TEXT NOT NULL, branch TEXT NOT NULL,
 dirty_state TEXT NOT NULL CHECK(dirty_state IN ('clean','dirty','unknown')), provenance TEXT NOT NULL,
 UNIQUE(capsule_id,operation)
) STRICT;
CREATE INDEX capsule_execution_history ON capsule_executions(capsule_id,id DESC);

CREATE TABLE capsule_output (
 capsule_id TEXT NOT NULL, operation TEXT NOT NULL,
 stream TEXT NOT NULL CHECK(stream IN ('stdout','stderr')), content BLOB NOT NULL CHECK(length(content)<=32*1024),
 truncated INTEGER NOT NULL CHECK(truncated IN (0,1)), redacted INTEGER NOT NULL CHECK(redacted IN (0,1)),
 metadata TEXT NOT NULL,
 PRIMARY KEY(capsule_id,operation,stream),
 FOREIGN KEY(capsule_id,operation) REFERENCES capsule_executions(capsule_id,operation) ON DELETE CASCADE
) STRICT;

CREATE TABLE capsule_event_links (
 id INTEGER PRIMARY KEY, capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
 event_id INTEGER REFERENCES events(id) ON DELETE SET NULL, fingerprint TEXT NOT NULL, role TEXT NOT NULL,
 UNIQUE(capsule_id,fingerprint,role)
) STRICT;
CREATE INDEX capsule_event_reference ON capsule_event_links(event_id);
CREATE INDEX capsule_event_history ON capsule_event_links(capsule_id,id DESC);

CREATE TABLE capsule_history (
 id INTEGER PRIMARY KEY, capsule_id TEXT NOT NULL REFERENCES capsules(id) ON DELETE CASCADE,
 previous_status TEXT CHECK(previous_status IN ('OPEN','INVESTIGATING','RESOLVED','DISMISSED')),
 new_status TEXT CHECK(new_status IN ('OPEN','INVESTIGATING','RESOLVED','DISMISSED')),
 action TEXT NOT NULL, at INTEGER NOT NULL, origin TEXT NOT NULL, note TEXT NOT NULL,
 operation TEXT, evidence TEXT NOT NULL,
 FOREIGN KEY(capsule_id,operation) REFERENCES capsule_executions(capsule_id,operation)
) STRICT;
CREATE INDEX capsule_history_page ON capsule_history(capsule_id,id DESC);
PRAGMA user_version=3;
`

const capsuleRelationshipSchema = `
CREATE UNIQUE INDEX capsule_origin_pair ON capsules(repo,id,origin_operation);
CREATE TABLE capsule_relationships (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repo TEXT NOT NULL, left_capsule TEXT NOT NULL, right_capsule TEXT NOT NULL,
 left_operation TEXT NOT NULL, right_operation TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('recurrence','related')),
 reason TEXT NOT NULL CHECK(length(reason) BETWEEN 1 AND 512),
 evidence TEXT NOT NULL CHECK(length(CAST(evidence AS BLOB))<=4096), created_at INTEGER NOT NULL,
 CHECK(left_capsule<right_capsule),
 UNIQUE(repo,left_capsule,right_capsule),
 FOREIGN KEY(repo,left_capsule,left_operation) REFERENCES capsules(repo,id,origin_operation) ON DELETE CASCADE,
 FOREIGN KEY(repo,right_capsule,right_operation) REFERENCES capsules(repo,id,origin_operation) ON DELETE CASCADE,
 FOREIGN KEY(left_capsule,left_operation) REFERENCES capsule_executions(capsule_id,operation) ON DELETE CASCADE,
 FOREIGN KEY(right_capsule,right_operation) REFERENCES capsule_executions(capsule_id,operation) ON DELETE CASCADE
) STRICT;
CREATE INDEX capsule_relationship_repo ON capsule_relationships(repo,id DESC);
PRAGMA user_version=4;
`
