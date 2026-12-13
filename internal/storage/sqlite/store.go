package sqlite

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"boba/internal/llm"
	"boba/internal/sessions"
)

// Store implements durable session operations.
type Store struct{ db *sql.DB }

var _ sessions.Store = (*Store)(nil)

func (s *Store) Close() error { return safeError(context.Background(), s.db.Close()) }

const columns = "id,name,created_at,updated_at,revision"

type scanner interface{ Scan(...any) error }

func scanSession(row scanner) (sessions.Session, error) {
	var result sessions.Session
	var created, updated int64
	err := row.Scan(&result.ID, &result.Name, &created, &updated, &result.Revision)
	result.CreatedAt = time.UnixMicro(created).UTC()
	result.UpdatedAt = time.UnixMicro(updated).UTC()
	return result, err
}

func (s *Store) Create(ctx context.Context, name string) (sessions.Session, error) {
	if err := sessions.ValidateName(name); err != nil {
		return sessions.Session{}, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return sessions.Session{}, sessions.ErrUnavailable
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	session := sessions.Session{ID: hex.EncodeToString(id[:]), Name: name, CreatedAt: now, UpdatedAt: now}
	result, err := s.db.ExecContext(ctx, `INSERT INTO sessions(id,name,created_at,updated_at)
		VALUES(?,?,?,?) ON CONFLICT(name) DO NOTHING`, session.ID, name, now.UnixMicro(), now.UnixMicro())
	if err != nil {
		return sessions.Session{}, safeError(ctx, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return sessions.Session{}, safeError(ctx, err)
	}
	if n != 1 {
		return sessions.Session{}, sessions.ErrExists
	}
	return session, nil
}

func (s *Store) List(ctx context.Context) ([]sessions.Session, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM sessions ORDER BY updated_at DESC,name")
	if err != nil {
		return nil, safeError(ctx, err)
	}
	defer rows.Close()
	var results []sessions.Session
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, safeError(ctx, err)
		}
		results = append(results, session)
	}
	return results, safeError(ctx, rows.Err())
}

func (s *Store) Load(ctx context.Context, name string) (sessions.Session, []llm.Message, error) {
	if err := sessions.ValidateName(name); err != nil {
		return sessions.Session{}, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sessions.Session{}, nil, safeError(ctx, err)
	}
	defer tx.Rollback()
	session, err := scanSession(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM sessions WHERE name=?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Session{}, nil, sessions.ErrNotFound
	}
	if err != nil {
		return sessions.Session{}, nil, safeError(ctx, err)
	}
	count, size, err := measure(ctx, tx, session.ID)
	if err != nil {
		return sessions.Session{}, nil, err
	}
	if count > sessions.MaxMessages || size > sessions.MaxBytes {
		return sessions.Session{}, nil, sessions.ErrLimit
	}
	messages, err := loadMessages(ctx, tx, session.ID, count)
	if err != nil {
		return sessions.Session{}, nil, err
	}
	if err := sessions.ValidateHistory(messages); err != nil {
		return sessions.Session{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return sessions.Session{}, nil, safeError(ctx, err)
	}
	return session, messages, nil
}

func measure(ctx context.Context, tx *sql.Tx, id string) (count int, size int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(CAST(content AS BLOB))
		+ length(CAST(call_id AS BLOB)) + length(CAST(tool_name AS BLOB))
		+ length(CAST(tool_calls AS BLOB))),0) FROM messages WHERE session_id=?`, id).Scan(&count, &size)
	return count, size, safeError(ctx, err)
}

func loadMessages(ctx context.Context, tx *sql.Tx, id string, count int) ([]llm.Message, error) {
	rows, err := tx.QueryContext(ctx, `SELECT sequence,role,content,call_id,tool_name,tool_calls
		FROM messages WHERE session_id=? ORDER BY sequence`, id)
	if err != nil {
		return nil, safeError(ctx, err)
	}
	defer rows.Close()
	messages := make([]llm.Message, 0, count)
	for rows.Next() {
		var m llm.Message
		var sequence int
		var encoded string
		if err := rows.Scan(&sequence, &m.Role, &m.Content, &m.ToolCallID, &m.ToolName, &encoded); err != nil {
			return nil, safeError(ctx, err)
		}
		if sequence != len(messages) {
			return nil, sessions.ErrCorrupt
		}
		m.ToolCalls, err = decodeCalls(encoded)
		if err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, safeError(ctx, rows.Err())
}

func (s *Store) Append(ctx context.Context, session sessions.Session, turn []llm.Message) error {
	if err := sessions.ValidateTurn(turn); err != nil {
		return err
	}
	encoded := make([]string, len(turn))
	var turnSize int64
	for i, message := range turn {
		var err error
		encoded[i], err = encodeCalls(message.ToolCalls)
		if err != nil {
			return sessions.ErrCorrupt
		}
		turnSize += int64(len(message.Content) + len(message.ToolCallID) + len(message.ToolName) + len(encoded[i]))
		if turnSize > sessions.MaxBytes {
			return sessions.ErrLimit
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return safeError(ctx, err)
	}
	defer tx.Rollback()
	now := time.Now().UTC().UnixMicro()
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET updated_at=max(updated_at,?),revision=revision+1
		WHERE id=? AND revision=?`, now, session.ID, session.Revision)
	if err != nil {
		return safeError(ctx, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return safeError(ctx, err)
	}
	if n != 1 {
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE id=?", session.ID).Scan(&exists); err != nil {
			return safeError(ctx, err)
		}
		if exists == 0 {
			return sessions.ErrNotFound
		}
		return sessions.ErrConflict
	}
	count, size, err := measure(ctx, tx, session.ID)
	if err != nil {
		return err
	}
	if count+len(turn) > sessions.MaxMessages || size+turnSize > sessions.MaxBytes {
		return sessions.ErrLimit
	}
	for i, m := range turn {
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(session_id,sequence,created_at,role,content,call_id,tool_name,tool_calls)
			VALUES(?,?,?,?,?,?,?,?)`, session.ID, count+i, now, m.Role, m.Content, m.ToolCallID, m.ToolName, encoded[i]); err != nil {
			return safeError(ctx, err)
		}
	}
	return safeError(ctx, tx.Commit())
}

func (s *Store) Delete(ctx context.Context, name string) error {
	if err := sessions.ValidateName(name); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE name=?", name)
	if err != nil {
		return safeError(ctx, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return safeError(ctx, err)
	}
	if n != 1 {
		return sessions.ErrNotFound
	}
	return nil
}
