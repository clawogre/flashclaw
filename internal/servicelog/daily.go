// Package servicelog provides the private daily file sink for the service logger.
package servicelog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	dateLayout       = "060102"
	maintenanceEvery = time.Hour
)

// ActiveError means the service could no longer write its current log.
// Archive maintenance failures never use this type.
type ActiveError struct {
	Op   string
	Path string
	Err  error
}

func (e *ActiveError) Error() string {
	return fmt.Sprintf("%s service log %q: %v", e.Op, e.Path, e.Err)
}
func (e *ActiveError) Unwrap() error { return e.Err }

// Daily owns the file sink and its maintenance loop. Close it after all service
// workers have stopped. Stderr is separate so a broken file can still be reported.
type Daily struct {
	dir    string
	now    func() time.Time
	stderr *zap.Logger
	fatal  context.CancelCauseFunc
	stop   context.CancelFunc
	done   chan struct{}

	mu      sync.Mutex
	name    string
	file    *os.File
	failure *ActiveError
}

func Open(ctx context.Context, dir string, stderr *zap.Logger, fatal context.CancelCauseFunc) (*Daily, error) {
	return open(ctx, dir, stderr, fatal, time.Now)
}

func open(ctx context.Context, dir string, stderr *zap.Logger, fatal context.CancelCauseFunc, now func() time.Time) (*Daily, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, &ActiveError{"create directory for", dir, err}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, &ActiveError{"inspect directory for", dir, err}
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, &ActiveError{"open directory for", dir, errors.New("log directory must be private and not a symlink")}
	}
	work, stop := context.WithCancel(ctx)
	d := &Daily{dir: dir, now: now, stderr: stderr, fatal: fatal, stop: stop, done: make(chan struct{})}
	if err := d.switchDay(now()); err != nil {
		stop()
		return nil, err
	}
	go d.run(work)
	return d, nil
}

// Logger preserves the stderr core and adds all service log levels to the file.
func (d *Daily) Logger() *zap.Logger {
	enc := zap.NewProductionEncoderConfig()
	enc.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	file := zapcore.NewCore(zapcore.NewJSONEncoder(enc), d, zap.DebugLevel)
	return d.stderr.WithOptions(zap.WrapCore(func(stderr zapcore.Core) zapcore.Core {
		return zapcore.NewTee(stderr, file)
	}))
}

func (d *Daily) switchDay(now time.Time) *ActiveError {
	name := now.Format(dateLayout) + ".log"
	if name == d.name {
		return nil
	}
	path := filepath.Join(d.dir, name)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
			return &ActiveError{"open", path, errors.New("log file must be private, regular, and not a symlink")}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &ActiveError{"inspect", path, err}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return &ActiveError{"open", path, err}
	}
	if d.file != nil {
		if err := d.file.Close(); err != nil {
			_ = file.Close()
			return &ActiveError{"close", filepath.Join(d.dir, d.name), err}
		}
	}
	d.name, d.file = name, file
	return nil
}

func (d *Daily) Write(p []byte) (n int, err error) {
	err = d.withCurrent(func() *ActiveError {
		count, cause := d.file.Write(p)
		n = count
		if cause == nil && n != len(p) {
			cause = io.ErrShortWrite
		}
		if cause != nil {
			return &ActiveError{"write", filepath.Join(d.dir, d.name), cause}
		}
		return nil
	})
	return n, err
}

func (d *Daily) Sync() error {
	return d.withCurrent(func() *ActiveError {
		if err := d.file.Sync(); err != nil {
			return &ActiveError{"sync", filepath.Join(d.dir, d.name), err}
		}
		return nil
	})
}

func (d *Daily) withCurrent(action func() *ActiveError) error {
	d.mu.Lock()
	if d.failure != nil {
		err := d.failure
		d.mu.Unlock()
		return err
	}
	err := d.switchDay(d.now())
	if err == nil && action != nil {
		err = action()
	}
	d.failure = err
	d.mu.Unlock()
	if err != nil {
		d.stderr.Error("Active service log unavailable; stopping FlashClaw", zap.Error(err))
		d.fatal(err)
		return err
	}
	return nil
}

func (d *Daily) run(ctx context.Context) {
	defer close(d.done)
	for ctx.Err() == nil {
		now := d.now()
		if d.withCurrent(nil) != nil {
			return
		}
		timer := time.NewTimer(nextWake(now))
		d.maintain(ctx, now)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func midnight(now time.Time) time.Time {
	y, m, day := now.Date()
	return time.Date(y, m, day, 0, 0, 0, 0, now.Location())
}

func nextWake(now time.Time) time.Duration {
	return min(maintenanceEvery, midnight(now).AddDate(0, 0, 1).Sub(now))
}

func (d *Daily) Close() error {
	d.stop()
	<-d.done
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.file.Close(); err != nil && d.failure == nil {
		d.failure = &ActiveError{"close", filepath.Join(d.dir, d.name), err}
	}
	if d.failure != nil {
		return d.failure
	}
	return nil
}
