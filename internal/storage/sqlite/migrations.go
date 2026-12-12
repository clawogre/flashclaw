package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/pressly/goose/v3"
	"go.uber.org/zap"

	"flashclaw/internal/servicelog"
)

const workspaceApplicationID = 0x46434c57 // FCLW, set by the baseline migration.

//go:embed migrations/*.sql
var workspaceMigrations embed.FS

func prepareSchema(ctx context.Context, writer *sql.DB, source fs.FS, path string, create bool) (result error) {
	start := time.Now()
	outcome, stage := "failed", "identify"
	pathField := zap.String("db_path", path)
	var versions []zap.Field
	var appliedVersions []int64
	defer func() {
		fields := []zap.Field{pathField, zap.String("stage", stage), zap.String("outcome", outcome),
			zap.Duration("elapsed", time.Since(start)), zap.Error(result)}
		if len(appliedVersions) != 0 {
			versions = append(versions, zap.Int64s("applied_versions", appliedVersions))
		}
		servicelog.Debug(ctx, "workspace schema preparation finished", append(fields, versions...)...)
	}()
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
			return errors.New("workspace database was not initialized")
		}
		fresh = true
	default:
		return errors.New("not a FlashClaw single database")
	}
	stage = "load_migrations"
	migrations, err := fs.Sub(source, "migrations")
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, writer, migrations, goose.WithDisableGlobalRegistry(true),
		goose.WithVerbose(true), goose.WithSlog(slog.New(migrationLog{path: path, recordVersion: func(version int64) {
			appliedVersions = append(appliedVersions, version)
		}})))
	if err != nil {
		return fmt.Errorf("load workspace migrations: %w", err)
	}
	stage = "read_versions"
	var current, target int64
	if fresh {
		// A fresh database has no published schema yet. Derive the target
		// from loaded sources without initializing Goose metadata early.
		sources := provider.ListSources()
		target = sources[len(sources)-1].Version
	} else {
		var err error
		current, target, err = provider.GetVersions(ctx)
		if err != nil {
			if target > 0 {
				versions = append(versions, zap.Int64("target_version", target))
			}
			return fmt.Errorf("read workspace migration version: %w", err)
		}
	}
	versions = append(versions, zap.Int64("previous_version", current), zap.Int64("target_version", target))
	if !fresh && (current == 0 || current > target) {
		stage = "check_versions"
		return fmt.Errorf("unsupported workspace schema version %d (binary supports up to %d)", current, target)
	}
	stage = "apply_migrations"
	servicelog.Debug(ctx, "workspace schema migration check", pathField,
		zap.Int64("previous_version", current), zap.Int64("target_version", target), zap.Bool("fresh", fresh))
	applied, err := provider.Up(ctx)
	if partial, ok := errors.AsType[*goose.PartialError](err); ok {
		versions = append(versions, zap.Int64("failed_migration_version", partial.Failed.Source.Version))
	}
	if err != nil {
		return fmt.Errorf("apply workspace migrations: %w", err)
	}
	switch {
	case fresh:
		outcome = "initialized"
	case len(applied) != 0:
		outcome = "migrated"
	default:
		outcome = "already_current"
	}
	return nil
}

// Goose emits each completion synchronously after applying the migration,
// before it runs the next step or checks the final schema version. Do not
// forward free-form Goose messages or include SQL in these per-version rows.
type migrationLog struct {
	path          string
	recordVersion func(int64)
}

func (h migrationLog) Enabled(_ context.Context, level slog.Level) bool {
	return level == slog.LevelInfo
}

func (h migrationLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message != "migration completed" {
		return nil
	}
	var version int64
	var direction string
	record.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "version":
			version = attr.Value.Int64()
		case "direction":
			direction = attr.Value.String()
		}
		return true
	})
	if direction == "up" && version > 0 {
		h.recordVersion(version)
		servicelog.Debug(ctx, "workspace schema migration applied", zap.String("db_path", h.path), zap.Int64("version", version))
	}
	return nil
}

// This handler only consumes the attributes on Goose's per-step records.
func (h migrationLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h migrationLog) WithGroup(string) slog.Handler      { return h }
