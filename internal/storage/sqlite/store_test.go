package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"boba/internal/llm"
	"boba/internal/sessions"
)

func openTestStore(t *testing.T, path string, create bool) *Store {
	t.Helper()
	store, err := Open(context.Background(), path, create)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func textTurn(prompt, answer string) []llm.Message {
	return []llm.Message{{Role: llm.RoleUser, Content: prompt}, {Role: llm.RoleAssistant, Content: answer}}
}

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state #1.db")
	if _, err := Open(ctx, path, false); !errors.Is(err, sessions.ErrMissingDatabase) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database created by read: %v", err)
	}
	a := openTestStore(t, path, true)
	if _, err := a.Create(ctx, "Bad Name"); !errors.Is(err, sessions.ErrInvalidName) {
		t.Fatalf("invalid name: %v", err)
	}
	first, err := a.Create(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Create(ctx, "second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Create(ctx, "first"); !errors.Is(err, sessions.ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	turn := []llm.Message{
		{Role: llm.RoleUser, Content: "calculate"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
			{ID: "one", Name: "calculator", Arguments: json.RawMessage(`{ malformed`)},
			{ID: "two", Name: "calculator", Arguments: json.RawMessage(`{ "expression": "1+1" }`)},
		}},
		{Role: llm.RoleTool, ToolName: "calculator", ToolCallID: "one", Content: "Tool error: invalid arguments"},
		{Role: llm.RoleTool, ToolName: "calculator", ToolCallID: "two", Content: "2"},
		{Role: llm.RoleAssistant, Content: "done"},
	}
	if err := a.Append(ctx, first, turn); err != nil {
		t.Fatal(err)
	}
	if err := a.Append(ctx, second, textTurn("separate", "yes")); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	b := openTestStore(t, path, false)
	firstV2, got, err := b.Load(ctx, "first")
	if err != nil || firstV2.ID != first.ID || firstV2.Revision != 1 || firstV2.UpdatedAt.Before(first.UpdatedAt) || !reflect.DeepEqual(got, turn) {
		t.Fatalf("session=%+v history=%+v error=%v", firstV2, got, err)
	}
	if err := b.Append(ctx, firstV2, textTurn("again", "yes")); err != nil {
		t.Fatal(err)
	}
	_, history, err := b.Load(ctx, "first")
	if err != nil || !reflect.DeepEqual(history, append(turn, textTurn("again", "yes")...)) {
		t.Fatalf("history=%+v error=%v", history, err)
	}
	_, other, err := b.Load(ctx, "second")
	if err != nil || !reflect.DeepEqual(other, textTurn("separate", "yes")) {
		t.Fatalf("isolation=%+v error=%v", other, err)
	}
	items, err := b.List(ctx)
	if err != nil || len(items) != 2 || items[0].Name != "first" {
		t.Fatalf("list=%+v error=%v", items, err)
	}
	if err := b.Delete(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.Load(ctx, "first"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("deleted: %v", err)
	}
	var count int
	if err := b.db.QueryRow("SELECT count(*) FROM messages WHERE session_id=?", first.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("cascade count=%d error=%v", count, err)
	}
	replacement, err := b.Create(ctx, "first")
	if err != nil || replacement.ID == first.ID {
		t.Fatalf("replacement=%+v error=%v", replacement, err)
	}
	if err := b.Append(ctx, firstV2, textTurn("stale", "no")); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("stale after deletion: %v", err)
	}
}

func TestAppendRollsBackAndHonorsLimits(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(t.TempDir(), "state.db"), true)
	session, err := store.Create(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Append(ctx, session, textTurn("first", "done")); err != nil {
		t.Fatal(err)
	}
	before, history, err := store.Load(ctx, "work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`CREATE TRIGGER reject_final BEFORE INSERT ON messages
		WHEN NEW.content='reject-me' BEGIN SELECT RAISE(ABORT, 'private-marker'); END;`); err != nil {
		t.Fatal(err)
	}
	err = store.Append(ctx, before, textTurn("must roll back", "reject-me"))
	if !errors.Is(err, sessions.ErrUnavailable) || strings.Contains(err.Error(), "private-marker") {
		t.Fatalf("unsafe or missing error: %v", err)
	}
	after, got, err := store.Load(ctx, "work")
	if err != nil || after != before || !reflect.DeepEqual(got, history) {
		t.Fatalf("rollback changed the session: %+v %+v %v", after, got, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := store.Append(cancelCtx, before, textTurn("cancel", "done")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := store.db.Exec("UPDATE messages SET content=zeroblob(?) WHERE session_id=? AND sequence=0", sessions.MaxBytes, before.ID); err != nil {
		t.Fatal(err)
	}
	if _, messages, err := store.Load(ctx, "work"); !errors.Is(err, sessions.ErrLimit) || messages != nil {
		t.Fatalf("oversized history returned rows or unexpected error: %v", err)
	}
	if err := store.Append(ctx, before, textTurn("overflow", "done")); !errors.Is(err, sessions.ErrLimit) {
		t.Fatalf("over-limit append: %v", err)
	}
	var revision int64
	if err := store.db.QueryRow("SELECT revision FROM sessions WHERE id=?", before.ID).Scan(&revision); err != nil || revision != before.Revision {
		t.Fatalf("limit advanced revision: %d, %v", revision, err)
	}
}

func TestCompetingAppends(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	a := openTestStore(t, path, true)
	b := openTestStore(t, path, false)
	session, err := a.Create(ctx, "race")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, store := range []*Store{a, b} {
		go func() { <-start; results <- store.Append(ctx, session, textTurn("one", "two")) }()
	}
	close(start)
	var success, conflicts int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			success++
		case errors.Is(err, sessions.ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	s, messages, err := a.Load(ctx, "race")
	if err != nil || success != 1 || conflicts != 1 || s.Revision != 1 || len(messages) != 2 {
		t.Fatalf("success=%d conflicts=%d revision=%d messages=%d error=%v", success, conflicts, s.Revision, len(messages), err)
	}
}

func TestRejectsUnsupportedDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "foreign.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE foreign_table (item TEXT)"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, false); err == nil {
		t.Fatal("accepted unrelated database")
	}
	if err := os.WriteFile(path, []byte("corrupt private-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, false); err == nil || strings.Contains(err.Error(), "private-marker") {
		t.Fatalf("invalid database error=%v", err)
	}
	dir := filepath.Join(t.TempDir(), "directory.db")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, dir, true); err == nil {
		t.Fatal("accepted a directory as database")
	}
}
