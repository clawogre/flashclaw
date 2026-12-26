package sqlite

import (
	"context"
	"errors"
	"fmt"
	"time"

	"flashclaw/internal/storage/sqlite/db"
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
