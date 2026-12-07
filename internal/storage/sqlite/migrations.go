package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
)

const workspaceApplicationID = 0x46434c57 // FCLW, set by the baseline migration.

//go:embed migrations/*.sql
var workspaceMigrations embed.FS

// MigrateExisting applies pending migrations to a prepared single database.
// Stop the service and back up the database before invoking this operation.
func MigrateExisting(ctx context.Context, path string) (err error) {
	writer, _, err := openWriter(path, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, writer.Close()) }()
	return prepareSchema(ctx, writer, workspaceMigrations, false, true)
}

func prepareSchema(ctx context.Context, writer *sql.DB, source fs.FS, create, upgrade bool) error {
	var appID int
	if err := writer.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return fmt.Errorf("identify workspace database: %w", err)
	}
	fresh := false
	switch appID {
	case workspaceApplicationID:
		var versionTable bool
		if err := writer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE type='table' AND name=?)`, goose.DefaultTablename).Scan(&versionTable); err != nil {
			return fmt.Errorf("find workspace migration history: %w", err)
		}
		if !versionTable {
			return errors.New("workspace database is missing its migration history")
		}
	case 0:
		var objects bool
		if err := writer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema
			WHERE name NOT GLOB 'sqlite_*')`).Scan(&objects); err != nil {
			return fmt.Errorf("inspect uninitialized workspace database: %w", err)
		}
		if objects {
			return errors.New("not a FlashClaw single database; old databases are not migrated")
		}
		if !create {
			return errors.New("workspace database was not initialized; use init-storage for a new workspace")
		}
		fresh = true
	default:
		return errors.New("not a FlashClaw single database")
	}
	migrations, err := fs.Sub(source, "migrations")
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, writer, migrations, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return fmt.Errorf("load workspace migrations: %w", err)
	}
	if !fresh {
		current, target, err := provider.GetVersions(ctx)
		if err != nil {
			return fmt.Errorf("read workspace migration version: %w", err)
		}
		if current == 0 || current > target {
			return fmt.Errorf("unsupported workspace schema version %d (binary supports up to %d)", current, target)
		}
		if !upgrade {
			pending, err := provider.HasPending(ctx)
			if err != nil {
				return fmt.Errorf("check workspace migration history: %w", err)
			}
			if pending {
				return fmt.Errorf("workspace schema needs upgrade from %d to %d; stop the service, back up, then run migrate-storage", current, target)
			}
			return nil
		}
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply workspace migrations: %w", err)
	}
	return nil
}
