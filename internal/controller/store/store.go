// Package store is the controller's single-writer SQLite store
// implementing model.Store on
// modernc.org/sqlite. The pool is capped at one connection, so every method
// is serialised; multi-statement writes run inside an explicit BEGIN
// IMMEDIATE transaction on a dedicated connection.
//
// See schema.go for the lease storage design (unreleased leases live in
// fleet_host_leases, finished ones in fleet_lease_history, epochs in
// fleet_lease_epochs) and the timestamp format.
//
// SetPlacementState moves a placement to FAILED without touching its lease
// (the seat then frees through Expire, or through Release before the state
// change); Release is the call that ends a placement and frees its lease.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Store implements model.Store.
type Store struct {
	db *sql.DB
}

// queryer is the subset of *sql.DB and *sql.Conn the helpers need.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Open opens (creating if needed) the SQLite file at path and runs the DDL.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("store: empty path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: create dir: %w", err)
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schemaDDL); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ddl: %w", err)
	}
	if err := migrateAccounting(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateHosts(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateHostFacts(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateHalt(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateProviders(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateQueue(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateNotices(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateUptime(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateStop(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateDeadline(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateEndReason(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateMaintenance(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return &Store{db: db}, nil
}

// DB returns the underlying handle (tests and diagnostics).
func (s *Store) DB() *sql.DB { return s.db }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// withTx runs fn inside BEGIN IMMEDIATE ... COMMIT on one dedicated
// connection; any error (or panic) rolls back.
func (s *Store) withTx(ctx context.Context, fn func(q queryer) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err = fn(conn); err != nil {
		return err
	}
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	done = true
	return nil
}

// tsLayout is fixed-width RFC3339Nano in UTC.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

func ts(t time.Time) string { return t.UTC().Format(tsLayout) }

func nullTS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(*t)
}

func parseTS(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: bad timestamp %q: %w", s, err)
	}
	return t.UTC(), nil
}

func parseNullTS(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTS(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nullInt(i *int) any {
	if i == nil {
		return nil
	}
	return *i
}

// collect drains rows, closing them, so the connection is free afterwards.
func collect(rows *sql.Rows, scan func() error) error {
	defer rows.Close()
	for rows.Next() {
		if err := scan(); err != nil {
			return err
		}
	}
	return rows.Err()
}
