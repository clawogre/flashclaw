package single

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"flashclaw/internal/storage/sqlite/single/db"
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
	err := s.queries.ActivateRollups(ctx, db.ActivateRollupsParams{FirstDay: day, CalendarTz: zone})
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
	row, err := s.queries.GetRollupSettings(ctx)
	if err != nil {
		return RollupSettings{}, fmt.Errorf("read rollup settings: %w", err)
	}
	out := RollupSettings{FirstDay: row.FirstDay, Zone: row.CalendarTz}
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
	outcome, err := s.queries.GetRollupResult(ctx, db.GetRollupResultParams{Kind: kind, SourceDay: source})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return outcome, err
}

func (s *Store) CompleteRollup(ctx context.Context, kind, source, outcome string) error {
	if err := validateRollupKey(kind, source); err != nil {
		return err
	}
	return changed(s.queries.CompleteRollup(ctx, db.CompleteRollupParams{Kind: kind, SourceDay: source, Outcome: outcome}))
}
