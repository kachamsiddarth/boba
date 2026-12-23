// Package events stores and correlates local engineering observations.
package events

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE events (
 id INTEGER PRIMARY KEY AUTOINCREMENT, repo TEXT NOT NULL, kind TEXT NOT NULL,
 at INTEGER NOT NULL, source TEXT NOT NULL, branch TEXT NOT NULL, commit_sha TEXT NOT NULL,
 fingerprint TEXT NOT NULL UNIQUE, data TEXT NOT NULL
) STRICT;
CREATE INDEX event_repo ON events(repo,id);
CREATE INDEX event_kind ON events(kind,id);
CREATE INDEX event_at ON events(at,id);
CREATE INDEX event_commit ON events(commit_sha);
CREATE TABLE snapshots (repo TEXT PRIMARY KEY, data TEXT NOT NULL) STRICT;
CREATE TABLE findings (
 id TEXT PRIMARY KEY, repo TEXT NOT NULL, at INTEGER NOT NULL,
 kind TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('OPEN','RESOLVED','DISMISSED')), evidence TEXT NOT NULL
) STRICT;
CREATE INDEX finding_state ON findings(state,at,id);
CREATE TABLE monitor (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), instance TEXT NOT NULL,
 heartbeat INTEGER NOT NULL, stop INTEGER NOT NULL, paused INTEGER NOT NULL,
 git INTEGER NOT NULL, execution INTEGER NOT NULL, unavailable INTEGER NOT NULL,
 last_cycle TEXT NOT NULL DEFAULT '{}'
) STRICT;
PRAGMA application_id=1112490565;
PRAGMA user_version=2;
`

const maxMetadata = 4096

var ErrStore = errors.New("Radar event store unavailable or incompatible")

type Event struct {
	ID                          int64
	Repo, Kind, Source          string
	At                          time.Time
	Branch, Commit, Fingerprint string
	Data                        Metadata
}

type Metadata struct {
	Paths      []string        `json:"paths,omitempty"`
	Operation  string          `json:"operation,omitempty"`
	Command    string          `json:"command,omitempty"`
	Outcome    string          `json:"outcome,omitempty"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	DurationMS int64           `json:"duration_ms,omitempty"`
	Agent      *AgentExecution `json:"agent,omitempty"`
	Trace      *AgentTrace     `json:"trace,omitempty"`
}

type Store struct {
	db   *sql.DB
	path string
	now  func() time.Time
}

func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", ErrStore
	}
	return filepath.Join(dir, "boba", "radar-events", "events.db"), nil
}

func openDB(path string, existing bool) (*sql.DB, error) {
	parent := filepath.Dir(path)
	for ancestor := parent; ; ancestor = filepath.Dir(ancestor) {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			if !samePath(filepath.Clean(resolved), filepath.Clean(ancestor)) {
				return nil, ErrStore
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) || ancestor == filepath.Dir(ancestor) {
			return nil, ErrStore
		}
	}
	if err := privateDirectory(parent, !existing); err != nil {
		return nil, ErrStore
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || !samePath(filepath.Clean(resolved), filepath.Clean(parent)) {
		return nil, ErrStore
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return nil, ErrStore
		}
	}
	if !existing {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			if file.Close() != nil {
				return nil, ErrStore
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, ErrStore
		}
	}
	filename := filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		filename = "/" + filename
	}
	uri := url.URL{Scheme: "file", Path: filename, RawQuery: "mode=rw&_txlock=immediate&_pragma=busy_timeout(1500)&_pragma=foreign_keys(ON)&_pragma=trusted_schema(OFF)&_pragma=max_page_count(16384)&_pragma=secure_delete(ON)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, ErrStore
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func Open(ctx context.Context, path string) (*Store, error) {
	db, err := openDB(path, false)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, ErrStore
	}
	return &Store{db: db, path: path, now: time.Now}, nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version, id int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	switch {
	case version == 0 && id == 0:
		var tables int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil || tables != 0 {
			return ErrStore
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		version = 2
	case version == 1 && id == 1112490565:
		if _, err := tx.ExecContext(ctx, "ALTER TABLE monitor ADD COLUMN last_cycle TEXT NOT NULL DEFAULT '{}'; PRAGMA user_version=2"); err != nil {
			return err
		}
		version = 2
	case (version == 2 || version == 3 || version == 4) && id == 1112490565:
	default:
		return ErrStore
	}
	if version == 2 {
		if _, err := tx.ExecContext(ctx, capsuleSchema); err != nil {
			return err
		}
		version = 3
	}
	if version == 3 {
		if _, err := tx.ExecContext(ctx, capsuleRelationshipSchema); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func (s *Store) append(ctx context.Context, repo string, batch []Event, snapshot *Snapshot) error {
	return s.appendBatch(ctx, repo, batch, snapshot, nil)
}

func (s *Store) appendBatch(ctx context.Context, repo string, batch []Event, snapshot *Snapshot, traceCutoff *time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	for _, event := range batch {
		data, err := json.Marshal(event.Data)
		if err != nil || len(data) > maxMetadata || event.Fingerprint == "" || event.Repo != repo {
			return ErrStore
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO events(repo,kind,at,source,branch,commit_sha,fingerprint,data)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(fingerprint) DO NOTHING`, repo, event.Kind, event.At.UnixMilli(),
			event.Source, event.Branch, event.Commit, event.Fingerprint, string(data))
		if err != nil {
			return ErrStore
		}
	}
	if snapshot != nil {
		data, err := json.Marshal(snapshot)
		if err != nil || len(data) > 128<<10 {
			return ErrStore
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots VALUES(?,?) ON CONFLICT(repo) DO UPDATE SET data=excluded.data`, repo, string(data)); err != nil {
			return ErrStore
		}
	}
	if traceCutoff != nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE kind='AGENT_TRACE' AND
 (at<? OR id IN (SELECT id FROM events WHERE kind='AGENT_TRACE' ORDER BY id DESC LIMIT -1 OFFSET 6000))`,
			traceCutoff.UnixMilli()); err != nil {
			return ErrStore
		}
	}
	if tx.Commit() != nil {
		return ErrStore
	}
	return nil
}

type Query struct {
	Repo, Kind string
	Before     int64
	Limit      int
}

func (s *Store) Events(ctx context.Context, q Query) ([]Event, error) {
	if q.Limit <= 0 || q.Limit > 100 || q.Before < 0 {
		return nil, errors.New("invalid Radar event page")
	}
	return s.readEvents(ctx, `SELECT id,repo,kind,at,source,branch,commit_sha,fingerprint,data FROM events
 WHERE (?='' OR repo=?) AND (?='' OR kind=?) AND (kind<>'AGENT_TRACE' OR ?='AGENT_TRACE') AND (?=0 OR id<?) ORDER BY id DESC LIMIT ?`,
		q.Repo, q.Repo, q.Kind, q.Kind, q.Kind, q.Before, q.Before, q.Limit)
}

func (s *Store) readEvents(ctx context.Context, query string, args ...any) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, ErrStore
	}
	defer rows.Close()
	result := make([]Event, 0)
	for rows.Next() {
		var e Event
		var at int64
		var data []byte
		if rows.Scan(&e.ID, &e.Repo, &e.Kind, &at, &e.Source, &e.Branch, &e.Commit, &e.Fingerprint, &data) != nil ||
			len(data) > maxMetadata || json.Unmarshal(data, &e.Data) != nil {
			return nil, ErrStore
		}
		e.At = time.UnixMilli(at).UTC()
		result = append(result, e)
	}
	if rows.Err() != nil {
		return nil, ErrStore
	}
	return result, nil
}

func (s *Store) prune(ctx context.Context, retention time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ErrStore
	}
	defer tx.Rollback()
	cutoff := s.now().Add(-retention).UnixMilli()
	for _, table := range []string{"findings", "events"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE at<?", cutoff); err != nil {
			return ErrStore
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE id IN (SELECT id FROM events WHERE kind<>'AGENT_TRACE' ORDER BY id DESC LIMIT -1 OFFSET 12000)`); err != nil {
		return ErrStore
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM findings WHERE id IN (SELECT id FROM findings ORDER BY at DESC,id LIMIT -1 OFFSET 2000)`); err != nil {
		return ErrStore
	}
	// Remove findings whose evidence was pruned by time or capacity.
	if _, err := tx.ExecContext(ctx, `DELETE FROM findings WHERE EXISTS (
 SELECT 1 FROM json_each(findings.evidence, '$.events') AS related
 WHERE NOT EXISTS (SELECT 1 FROM events WHERE id=related.value))`); err != nil {
		return ErrStore
	}
	if tx.Commit() != nil {
		return ErrStore
	}
	return nil
}
