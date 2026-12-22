// Package store provides SQLite-backed persistence for kaitsumami.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned by lookups/mutations that target a row which
// doesn't exist.
var ErrNotFound = errors.New("store: not found")

// Store holds the two connection pools required to use SQLite safely from a
// concurrent Go process: a read pool with several connections, and a write
// pool limited to a single connection so writes are serialized by the
// application instead of colliding on SQLITE_BUSY.
type Store struct {
	Read  *sql.DB
	Write *sql.DB
}

// Open opens (creating if necessary) the SQLite database at path, applies
// pending migrations, and returns a ready-to-use Store. Callers must call
// Close when done.
func Open(path string) (*Store, error) {
	writeDB, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("store: open write db: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	if _, err := writeDB.Exec("PRAGMA journal_mode = WAL"); err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("store: enable WAL: %w", err)
	}
	if err := migrate(writeDB); err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	readDB, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("store: open read db: %w", err)
	}
	readDB.SetMaxOpenConns(max(1, runtime.NumCPU()))
	return &Store{Read: readDB, Write: writeDB}, nil
}

// Close releases both connection pools.
func (s *Store) Close() error {
	return errors.Join(s.Write.Close(), s.Read.Close())
}

// dsn puts every per-connection pragma in the DSN, so the driver reapplies
// them to each new physical connection of the pools.
func dsn(path string) string {
	return path + "?_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)" +
		"&_pragma=foreign_keys(ON)&_pragma=synchronous(NORMAL)"
}

// Not "url_secret": v2026.1221.x put that one in the URL itself, so it may sit
// in access logs.
const feedKeySetting = "feed_key"

// FeedKey returns the random key the feeds' unguessable URLs are derived
// from, creating it on first use. It lives in the DB so that a restored
// backup keeps the URLs already registered in the feed reader.
func (s *Store) FeedKey(ctx context.Context) (string, error) {
	var v string
	err := s.Read.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, feedKeySetting).Scan(&v)
	if err == nil {
		return v, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store: read feed key: %w", err)
	}
	fresh, err := newKey()
	if err != nil {
		return "", err
	}
	// DO NOTHING + re-read: a concurrent `kaitsumami url` may have won.
	if _, err := s.Write.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`, feedKeySetting, fresh); err != nil {
		return "", fmt.Errorf("store: save feed key: %w", err)
	}
	if err := s.Write.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, feedKeySetting).Scan(&v); err != nil {
		return "", fmt.Errorf("store: read feed key: %w", err)
	}
	return v, nil
}

// RotateFeedKey replaces the key, so every feed moves to a new URL.
func (s *Store) RotateFeedKey(ctx context.Context) (string, error) {
	fresh, err := newKey()
	if err != nil {
		return "", err
	}
	if _, err := s.Write.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		feedKeySetting, fresh); err != nil {
		return "", fmt.Errorf("store: rotate feed key: %w", err)
	}
	return fresh, nil
}

func newKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("store: generate feed key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
