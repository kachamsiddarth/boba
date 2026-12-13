// Package sqlite stores completed Boba session turns in an embedded database.
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"boba/internal/sessions"
	_ "modernc.org/sqlite"
)

const applicationID = 0x424f4241

//go:embed migrations/001_sessions.sql
var initialSchema string

// Open initializes or opens a local Boba database. Only Create callers should
// request file creation.
func Open(ctx context.Context, path string, create bool) (*Store, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(strings.ToLower(path), ".db") {
		return nil, sessions.ErrUnavailable
	}
	if err := prepareFile(path, create); err != nil {
		return nil, err
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath}
	query := url.Values{"mode": {"rw"}, "_pragma": {"foreign_keys(1)", "busy_timeout(2500)", "synchronous(FULL)"}, "_txlock": {"immediate"}}
	uri.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, safeError(ctx, err)
	}
	db.SetMaxOpenConns(1)
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func prepareFile(path string, create bool) error {
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() ||
			(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
			return errors.New("session database and sidecars must be private regular files")
		}
	}
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return sessions.ErrUnavailable
	}
	if !create {
		return sessions.ErrMissingDatabase
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return sessions.ErrUnavailable
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return prepareFile(path, false)
	}
	if err != nil {
		return sessions.ErrUnavailable
	}
	if err := file.Close(); err != nil {
		return sessions.ErrUnavailable
	}
	return nil
}

func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return safeError(ctx, err)
	}
	defer tx.Rollback()
	var id, version int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return safeError(ctx, err)
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return safeError(ctx, err)
	}
	switch {
	case id == applicationID && version == 1:
	case id == 0 && version == 0:
		var objects int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE substr(name, 1, 7) <> 'sqlite_'`).Scan(&objects); err != nil {
			return safeError(ctx, err)
		}
		if objects != 0 {
			return errors.New("storage.path is not a Boba session database")
		}
		if _, err := tx.ExecContext(ctx, initialSchema); err != nil {
			return safeError(ctx, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=1", applicationID)); err != nil {
			return safeError(ctx, err)
		}
	default:
		return errors.New("storage.path is not a supported Boba session database")
	}
	return safeError(ctx, tx.Commit())
}

func safeError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sessions.ErrUnavailable
}
