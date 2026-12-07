// Package single implements the workspace-wide SQLite storage contract.
package single

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"flashclaw/internal/storage/sqlite/single/db"
)

const Filename = "flashclaw.sqlite3"
const schemaVersion = 2

//go:embed schema.sql
var schema string

type Store struct {
	db          *sql.DB
	reader      *sql.DB
	queries     *db.Queries
	readQueries *db.Queries
}

func Open(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, true)
}

// OpenExisting opens a prepared database without creating or initializing it.
func OpenExisting(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, false)
}

func open(ctx context.Context, path string, create bool) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty workspace database path")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace database path: %w", err)
	}
	if err := CheckDatabaseDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	if create {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err == nil {
			if err := file.Close(); err != nil {
				return nil, fmt.Errorf("close new workspace database file: %w", err)
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create workspace database file: %w", err)
		}
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect workspace database file: %w", err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("workspace database file %q must be private and regular", filepath.Base(path+suffix))
		}
	}
	params := url.Values{
		"mode":    {"rw"},
		"_pragma": {"busy_timeout(5000)", "foreign_keys(1)", "synchronous(FULL)"},
		"_txlock": {"immediate"},
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}
	writer, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open workspace database: %w", err)
	}
	writer.SetMaxOpenConns(1)
	s := &Store{db: writer, queries: db.New(writer)}
	if err := s.initialize(ctx, create); err != nil {
		_ = writer.Close()
		return nil, err
	}
	params.Set("mode", "ro")
	params.Del("_txlock")
	dsn.RawQuery = params.Encode()
	reader, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open workspace history reader: %w", err)
	}
	reader.SetMaxOpenConns(2)
	s.reader = reader
	s.readQueries = db.New(reader)
	return s, nil
}

func (s *Store) initialize(ctx context.Context, create bool) error {
	err := s.transact(ctx, func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		switch version {
		case schemaVersion:
			var total, expected int
			if err := tx.QueryRowContext(ctx, `SELECT count(*), count(CASE WHEN name IN (
				'channel_chats','conversations','context_epochs','turns','turn_steps','tool_calls',
				'images','inbound_media','session_tickers','ticker_events','shell_jobs',
				'memory_rollup_settings','memory_rollup_results') THEN 1 END)
				FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*'`).Scan(&total, &expected); err != nil {
				return err
			}
			if total != 13 || expected != 13 {
				return errors.New("workspace database does not have the required 13 tables")
			}
			return nil
		case 0:
			if !create {
				return errors.New("workspace database was not initialized")
			}
			var objects int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'").Scan(&objects); err != nil {
				return err
			}
			if objects != 0 {
				return errors.New("unversioned workspace database already contains schema objects")
			}
			if _, err := tx.ExecContext(ctx, schema); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion))
			return err
		default:
			return fmt.Errorf("unsupported workspace schema version %d", version)
		}
	})
	if err != nil {
		return fmt.Errorf("initialize workspace schema: %w", err)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fmt.Errorf("enable workspace WAL: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("workspace SQLite journal mode is %q", mode)
	}
	return nil
}

func (s *Store) write(ctx context.Context, work func(*db.Queries) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		return work(s.queries.WithTx(tx))
	})
}

func (s *Store) transact(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workspace transaction: %w", err)
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workspace transaction: %w", err)
	}
	return nil
}

func (s *Store) Close() error { return errors.Join(s.reader.Close(), s.db.Close()) }

var ErrNotFound = errors.New("record unavailable in conversation")
var ErrConflict = errors.New("conversation state changed")

// CheckDatabaseDirectory applies the same policy to opening and creating a database.
func CheckDatabaseDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect workspace database directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return errors.New("workspace database parent must be a real directory without group or other write access")
	}
	return nil
}

// CheckFreshDestination rejects database sidecars and media or restart files
// left by another database at the same destination.
func CheckFreshDestination(path string) error {
	parent := filepath.Dir(path)
	if err := CheckDatabaseDirectory(parent); err != nil {
		return err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("inspect fresh database destination: %w", err)
	}
	base := filepath.Base(path)
	for _, entry := range entries {
		suffix, matches := strings.CutPrefix(entry.Name(), base)
		if !matches {
			continue
		}
		switch suffix {
		case "", "-wal", "-shm", "-journal", ".media", ".telegram-recovery":
			return fmt.Errorf("destination %q must be absent", entry.Name())
		}
		if strings.HasPrefix(suffix, ".telegram-recovery.") {
			return fmt.Errorf("destination %q must be absent", entry.Name())
		}
	}
	return nil
}

// CreateFresh prepares a database in the destination directory and publishes it
// only after the store closes. A concurrent initializer cannot replace it.
func CreateFresh(ctx context.Context, path string) error {
	parent := filepath.Dir(path)
	if err := CheckFreshDestination(path); err != nil {
		return err
	}
	temp, err := os.MkdirTemp(parent, ".flashclaw-init-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	staged := filepath.Join(temp, Filename)
	store, err := Open(ctx, staged)
	if err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}
	file, err := os.Open(staged)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := CheckFreshDestination(path); err != nil {
		return err
	}
	if err := os.Link(staged, path); err != nil {
		return fmt.Errorf("publish fresh workspace database: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return errors.Join(err, os.Remove(path), dir.Sync())
	}
	return nil
}
