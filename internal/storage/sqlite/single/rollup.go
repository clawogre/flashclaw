package single

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type RollupSettings struct {
	FirstDay string
	Zone     string
}

func (s *Store) ActivateRollups(ctx context.Context, day, zone string) (RollupSettings, error) {
	if _, err := calendarDay(day); err != nil {
		return RollupSettings{}, err
	}
	if err := validateZone(zone); err != nil {
		return RollupSettings{}, err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO memory_rollup_settings(id,first_day,calendar_tz)
		VALUES(1,?,?) ON CONFLICT(id) DO NOTHING`, day, zone)
	if err != nil {
		return RollupSettings{}, fmt.Errorf("activate memory rollups: %w", err)
	}
	return s.RollupSettings(ctx)
}

func validateZone(zone string) error {
	if zone == "" || zone == "Local" {
		return errors.New("rollup calendar requires a named time zone")
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return fmt.Errorf("load rollup calendar zone: %w", err)
	}
	return nil
}

func (s *Store) RollupSettings(ctx context.Context) (RollupSettings, error) {
	var out RollupSettings
	err := s.db.QueryRowContext(ctx, "SELECT first_day,calendar_tz FROM memory_rollup_settings WHERE id=1").
		Scan(&out.FirstDay, &out.Zone)
	if err != nil {
		return RollupSettings{}, fmt.Errorf("read rollup settings: %w", err)
	}
	if _, err := calendarDay(out.FirstDay); err != nil {
		return RollupSettings{}, err
	}
	return out, validateZone(out.Zone)
}

func validateRollupKey(kind, source string) error {
	day, err := calendarDay(source)
	if err != nil {
		return err
	}
	if kind != "day_to_week" && (kind != "week_to_month" || day.Weekday() != time.Monday) {
		return errors.New("invalid memory rollup source")
	}
	return nil
}

func (s *Store) RollupResult(ctx context.Context, kind, source string) (string, error) {
	if err := validateRollupKey(kind, source); err != nil {
		return "", err
	}
	var outcome string
	err := s.db.QueryRowContext(ctx, "SELECT outcome FROM memory_rollup_results WHERE kind=? AND source_day=?", kind, source).Scan(&outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return outcome, err
}

func (s *Store) CompleteRollup(ctx context.Context, kind, source, outcome string) error {
	if err := validateRollupKey(kind, source); err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `INSERT INTO memory_rollup_results(kind,source_day,outcome)
		VALUES(?,?,?) ON CONFLICT(kind,source_day) DO UPDATE SET outcome=excluded.outcome
		WHERE memory_rollup_results.outcome=excluded.outcome`, kind, source, outcome))
}
