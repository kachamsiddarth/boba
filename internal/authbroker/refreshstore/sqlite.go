package refreshstore

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"boba/internal/authproto"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// Local is a same-host integration-test backend. It is not a production
// implementation for brokers deployed on different hosts.
type Local struct {
	db, authority *sql.DB
	// now overrides database time in deterministic tests only.
	now func() int64
}

var _ Store = (*Local)(nil)

// CreateLocal provisions two new files in separate private local directories.
// The authority file must be outside the store's snapshot and restore set.
func CreateLocal(ctx context.Context, path, authority string) (*Local, error) {
	if !validPaths(path, authority) {
		return nil, ErrInvalid
	}
	for _, name := range []string{authority, path} {
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return nil, safe(ctx, err)
		}
		if err := f.Close(); err != nil {
			return nil, safe(ctx, err)
		}
	}
	s, err := openPair(path, authority)
	if err != nil {
		return nil, safe(ctx, err)
	}
	if err := s.initialize(ctx); err != nil {
		_ = s.Close()
		return nil, safe(ctx, err)
	}
	return s, nil
}

// OpenLocal opens an existing pair and verifies the external checkpoint. It
// never replaces a missing authority or initializes an existing store.
func OpenLocal(ctx context.Context, path, authority string) (*Local, error) {
	if !validPaths(path, authority) {
		return nil, ErrInvalid
	}
	s, err := openPair(path, authority)
	if err != nil {
		return nil, safe(ctx, err)
	}
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Local) migrate(ctx context.Context) error {
	return s.guard(ctx, true, func(tx *sql.Tx, _ int64) error {
		var version int
		if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return ErrUnavailable
		}
		switch version {
		case 2:
			return nil
		case 1:
			for _, statement := range []string{
				`ALTER TABLE operations ADD COLUMN manifest_root_epoch TEXT NOT NULL DEFAULT ''`,
				`ALTER TABLE operations ADD COLUMN manifest_root_id TEXT NOT NULL DEFAULT ''`,
				`ALTER TABLE operations ADD COLUMN manifest_version TEXT NOT NULL DEFAULT ''`,
				`ALTER TABLE operations ADD COLUMN manifest_digest BLOB NOT NULL DEFAULT X''`,
				`CREATE TABLE manifest_versions (app TEXT NOT NULL, origin TEXT NOT NULL, root_epoch TEXT NOT NULL, root_id TEXT NOT NULL, version TEXT NOT NULL, digest BLOB NOT NULL CHECK(length(digest)=32), root_public BLOB NOT NULL CHECK(length(root_public)=32), body BLOB NOT NULL CHECK(length(body) BETWEEN 1 AND 32768), signature BLOB NOT NULL CHECK(length(signature)=64), not_before INTEGER NOT NULL, expires INTEGER NOT NULL, PRIMARY KEY(app,origin,version))`,
				`CREATE TABLE manifest_heads (app TEXT NOT NULL, origin TEXT NOT NULL, root_epoch TEXT NOT NULL, root_id TEXT NOT NULL, version TEXT NOT NULL, digest BLOB NOT NULL CHECK(length(digest)=32), PRIMARY KEY(app,origin), FOREIGN KEY(app,origin,version) REFERENCES manifest_versions(app,origin,version))`,
				`PRAGMA user_version=2`,
			} {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return ErrUnavailable
				}
			}
			return nil
		default:
			return ErrUnavailable
		}
	})
}

func validPaths(path, authority string) bool {
	for _, name := range []string{path, authority} {
		if !filepath.IsAbs(name) || strings.HasPrefix(name, `\\`) || filepath.Ext(name) != ".db" {
			return false
		}
	}
	mainDir, mainErr := filepath.EvalSymlinks(filepath.Dir(path))
	authorityDir, authorityErr := filepath.EvalSymlinks(filepath.Dir(authority))
	return mainErr == nil && authorityErr == nil && !strings.EqualFold(mainDir, authorityDir)
}

func openPair(path, authority string) (*Local, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	control, err := openDB(authority)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Local{db: db, authority: control}, nil
}

func openDB(path string) (*sql.DB, error) {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	query := url.Values{"mode": {"rw"}, "_txlock": {"immediate"},
		"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "synchronous(FULL)"}}
	u := url.URL{Scheme: "file", Path: p, RawQuery: query.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (s *Local) Close() error {
	return safe(context.Background(), errors.Join(s.db.Close(), s.authority.Close()))
}

func (s *Local) initialize(ctx context.Context) error {
	for _, db := range []*sql.DB{s.db, s.authority} {
		var mode string
		if err := db.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); err != nil || mode != "wal" {
			return ErrUnavailable
		}
	}
	token := authproto.Random()
	if _, err := s.authority.ExecContext(ctx, `CREATE TABLE authority_checkpoint (
        singleton INTEGER PRIMARY KEY CHECK (singleton=1), token TEXT NOT NULL,
        blocked INTEGER NOT NULL CHECK (blocked IN (0,1)))`); err != nil {
		return err
	}
	if _, err := s.authority.ExecContext(ctx, `INSERT INTO authority_checkpoint VALUES (1,?,0)`, token); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO store_checkpoint VALUES (1,?)`, token)
	return err
}

func (s *Local) transaction(ctx context.Context, work func(*sql.Tx, int64) error) error {
	return s.guard(ctx, true, work)
}

// guard locks store then authority in every caller. On a write it commits the
// external checkpoint before the corresponding store commit. Any interrupted
// pair latches the authority closed instead of guessing which history won.
func (s *Local) guard(ctx context.Context, write bool, work func(*sql.Tx, int64) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return safe(ctx, err)
	}
	defer tx.Rollback()
	control, err := s.authority.BeginTx(ctx, nil)
	if err != nil {
		return safe(ctx, err)
	}
	defer control.Rollback()
	var authoritative, checkpoint string
	var blocked bool
	if err := control.QueryRowContext(ctx, `SELECT token,blocked FROM authority_checkpoint WHERE singleton=1`).Scan(&authoritative, &blocked); err != nil {
		return safe(ctx, err)
	}
	if blocked {
		return ErrFenced
	}
	if err := tx.QueryRowContext(ctx, `SELECT token FROM store_checkpoint WHERE singleton=1`).Scan(&checkpoint); err != nil ||
		!authproto.Valid(authoritative) || checkpoint != authoritative {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := control.ExecContext(ctx, `UPDATE authority_checkpoint SET blocked=1 WHERE singleton=1`); err != nil {
			return safe(ctx, err)
		}
		if err := control.Commit(); err != nil {
			return safe(ctx, err)
		}
		return ErrFenced
	}
	var now int64
	if s.now != nil {
		now = s.now()
	} else if err := tx.QueryRowContext(ctx, `SELECT unixepoch()`).Scan(&now); err != nil {
		return safe(ctx, err)
	}
	if err := work(tx, now); err != nil {
		return safe(ctx, err)
	}
	if !write {
		return nil
	}
	next := authproto.Random()
	if _, err := tx.ExecContext(ctx, `UPDATE store_checkpoint SET token=? WHERE singleton=1`, next); err != nil {
		return safe(ctx, err)
	}
	if _, err := control.ExecContext(ctx, `UPDATE authority_checkpoint SET token=? WHERE singleton=1`, next); err != nil {
		return safe(ctx, err)
	}
	if err := control.Commit(); err != nil {
		return safe(ctx, err)
	}
	return safe(ctx, tx.Commit())
}

func safe(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	switch err {
	case ErrInvalid, ErrConflict, ErrReplay, ErrUnavailable, ErrFenced, context.Canceled, context.DeadlineExceeded:
		return err
	default:
		return ErrUnavailable
	}
}

func one(result sql.Result, err error, missing error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return missing
	}
	return nil
}

func validID(id ConnectionID) bool {
	return authproto.ValidGitHubClientID(id.ClientID) && authproto.Valid(id.ID)
}

func validScope(scope Scope) bool {
	if !validID(scope.ConnectionID) || !authproto.Valid(scope.KeyID) || !authproto.Valid(scope.OperationID) {
		return false
	}
	switch scope.Action {
	case ActivateAction, RotateAction, RecoverAction, AckAction, LeaseAction, TerminalAction:
		return true
	default:
		return false
	}
}

func generation(n uint64) string { return strconv.FormatUint(n, 10) }

type connectionRow struct {
	Connection
	receipt, fingerprint []byte
	awaiting             string
	activated            bool
}

func readConnection(ctx context.Context, tx *sql.Tx, id ConnectionID, now int64) (connectionRow, error) {
	c := connectionRow{Connection: Connection{ConnectionID: id, Key: authproto.PublicKey{Crv: "P-256", Kty: "EC"}}}
	var gen string
	err := tx.QueryRowContext(ctx, `SELECT origin, account, key_x, key_y, enrollment_id,
        enrollment_receipt, enrollment_expires, status, generation, fingerprint, refresh_expires, awaiting_op, activated
        FROM connections WHERE app=? AND id=?`, id.ClientID, id.ID).Scan(
		&c.Origin, &c.AccountID, &c.Key.X, &c.Key.Y, &c.EnrollmentID, &c.receipt, &c.EnrollmentExpires,
		&c.Status, &gen, &c.fingerprint, &c.RefreshExpires, &c.awaiting, &c.activated)
	if errors.Is(err, sql.ErrNoRows) {
		return connectionRow{}, ErrConflict
	}
	if err != nil {
		return connectionRow{}, err
	}
	c.Generation, err = strconv.ParseUint(gen, 10, 64)
	if err != nil || gen != generation(c.Generation) {
		return connectionRow{}, ErrUnavailable
	}
	if c.Status == EnrollmentPending && now >= c.EnrollmentExpires {
		c.Status = Inactive
	}
	return c, nil
}
