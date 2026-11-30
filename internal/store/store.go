// Package store persists bot state in SQLite (pure Go driver, no CGO).
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps the SQLite database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens (creating if needed) the database and runs migrations.
// Use ":memory:" for an in-memory database (tests).
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "" {
			if err := os.MkdirAll(dir, 0o750); err != nil {
				return nil, fmt.Errorf("create storage dir: %w", err)
			}
		}
		dsn = "file:" + (&url.URL{Path: path}).EscapedPath()
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if path != ":memory:" {
		q.Add("_pragma", "journal_mode(WAL)")
	}
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", dsn+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// A single connection serializes writers, which avoids SQLITE_BUSY under
	// concurrent workers; the workload is tiny so this is not a bottleneck.
	db.SetMaxOpenConns(1)
	db.SetConnMaxIdleTime(0)
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// SetClock overrides the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Ping checks the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

var migrations = []string{
	`CREATE TABLE messages (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		instance TEXT NOT NULL,
		destination TEXT NOT NULL,
		chat_id INTEGER NOT NULL,
		topic_id INTEGER NOT NULL DEFAULT 0,
		first_message_id INTEGER NOT NULL,
		message_id INTEGER NOT NULL,
		group_key TEXT NOT NULL,
		status TEXT NOT NULL,
		payload TEXT NOT NULL,
		base_text TEXT NOT NULL,
		token TEXT NOT NULL,
		has_keyboard INTEGER NOT NULL DEFAULT 1,
		details INTEGER NOT NULL DEFAULT 0,
		ack_by TEXT NOT NULL DEFAULT '',
		ack_at INTEGER NOT NULL DEFAULT 0,
		resolved_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	CREATE INDEX messages_group ON messages(instance, destination, group_key, id);
	CREATE INDEX messages_created ON messages(created_at);
	CREATE TABLE callback_tokens (
		token TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		instance TEXT NOT NULL,
		chat_id INTEGER NOT NULL,
		message_ref INTEGER NOT NULL DEFAULT 0,
		data TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		expires_at INTEGER NOT NULL
	);
	CREATE INDEX callback_tokens_expires ON callback_tokens(expires_at);
	CREATE TABLE silences (
		instance TEXT NOT NULL,
		id TEXT NOT NULL,
		message_ref INTEGER NOT NULL DEFAULT 0,
		matchers TEXT NOT NULL,
		starts_at INTEGER NOT NULL,
		ends_at INTEGER NOT NULL,
		actor TEXT NOT NULL,
		state TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (instance, id)
	);
	CREATE INDEX silences_message ON silences(message_ref);
	CREATE INDEX silences_state ON silences(state);
	CREATE TABLE dedup (
		key TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	);
	CREATE TABLE processed_callbacks (
		id TEXT PRIMARY KEY,
		created_at INTEGER NOT NULL
	);
	CREATE TABLE pending_inputs (
		chat_id INTEGER NOT NULL,
		user_id INTEGER NOT NULL,
		token TEXT NOT NULL,
		op TEXT NOT NULL,
		prompt_message_id INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		PRIMARY KEY (chat_id, user_id)
	);`,
	// 2: acknowledgements per alert firing episode, kept across repeat notifications.
	`CREATE TABLE acks (
		instance TEXT NOT NULL,
		fingerprint TEXT NOT NULL,
		starts_at INTEGER NOT NULL,
		ack_by TEXT NOT NULL,
		ack_at INTEGER NOT NULL,
		PRIMARY KEY (instance, fingerprint, starts_at)
	);
	CREATE INDEX acks_ack_at ON acks(ack_at);`,
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (0)`); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d); refusing to downgrade", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = ?`, i+1); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// Cleanup removes expired rows and messages older than retention.
func (s *Store) Cleanup(ctx context.Context, retention time.Duration) (int64, error) {
	now := s.now()
	var total int64
	stmts := []struct {
		q    string
		args []any
	}{
		{`DELETE FROM callback_tokens WHERE expires_at < ?`, []any{ms(now)}},
		{`DELETE FROM dedup WHERE expires_at < ?`, []any{ms(now)}},
		{`DELETE FROM pending_inputs WHERE expires_at < ?`, []any{ms(now)}},
		{`DELETE FROM processed_callbacks WHERE created_at < ?`, []any{ms(now.Add(-48 * time.Hour))}},
		{`DELETE FROM silences WHERE state = 'expired' AND updated_at < ?`, []any{ms(now.Add(-retention))}},
		{`DELETE FROM messages WHERE created_at < ?`, []any{ms(now.Add(-retention))}},
		{`DELETE FROM acks WHERE ack_at < ?`, []any{ms(now.Add(-retention))}},
	}
	for _, st := range stmts {
		res, err := s.db.ExecContext(ctx, st.q, st.args...)
		if err != nil {
			return total, fmt.Errorf("cleanup: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n
	}
	return total, nil
}
