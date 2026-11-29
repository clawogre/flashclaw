package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"git.wolfogre.com/clawogre/flashclaw/internal/conversation"
	"git.wolfogre.com/clawogre/flashclaw/internal/storage/sqlite/db"
	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type Store struct {
	conn *sql.DB
	q    *db.Queries
}

var _ conversation.History = (*Store)(nil)

func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty database path")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := privateFiles(path); err != nil {
		return nil, fmt.Errorf("prepare private database: %w", err)
	}
	ds := url.URL{Scheme: "file", Path: path}
	args := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(5000)", "foreign_keys(1)"}}
	ds.RawQuery = args.Encode()
	conn, err := sql.Open("sqlite", ds.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if err := setup(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &Store{conn: conn, q: db.New(conn)}, nil
}

func setup(ctx context.Context, conn *sql.DB) error {
	var journal string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&journal); err != nil {
		return fmt.Errorf("enable SQLite WAL: %w", err)
	}
	if !strings.EqualFold(journal, "wal") {
		return errors.New("SQLite did not enable WAL")
	}
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("load SQLite migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, conn, migrations)
	if err != nil {
		return fmt.Errorf("initialize SQLite migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply SQLite migrations: %w", err)
	}
	return nil
}

func privateFiles(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	d, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !d.IsDir() || d.Mode().Perm()&0077 != 0 {
		return errors.New("database directory must be private (0700)")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		if err := f.Close(); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if suffix != "" && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("database file %q must be private and regular (0600)", filepath.Base(path+suffix))
		}
	}
	return nil
}

func (s *Store) Close() error { return s.conn.Close() }

func (s *Store) Recent(ctx context.Context, key conversation.Key, limit int) ([]conversation.Turn, error) {
	if limit <= 0 {
		return nil, errors.New("positive history limit required")
	}
	rows, err := s.q.ListRecentTurns(ctx, db.ListRecentTurnsParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), TurnLimit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	turns := make([]conversation.Turn, 0, len(rows))
	for _, row := range rows {
		turns = append(turns, conversation.Turn{User: row.UserText, Assistant: row.AssistantText})
	}
	slices.Reverse(turns)
	return turns, nil
}

func (s *Store) Append(ctx context.Context, key conversation.Key, turn conversation.Turn) error {
	return s.q.InsertTurn(ctx, db.InsertTurnParams{
		ChatID: key.ChatID, ThreadID: int64(key.ThreadID), UserText: turn.User, AssistantText: turn.Assistant,
	})
}
