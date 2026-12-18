package aproxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"flashclaw/internal/model"
)

const snapshotDir = "/tmp/a-proxy"
const snapshotTailLimit int64 = 512 << 10

func Usage(ctx context.Context) (model.AccountUsage, error) {
	return usageAt(ctx, snapshotDir, time.Now())
}

func usageAt(ctx context.Context, dir string, now time.Time) (model.AccountUsage, error) {
	usage := new(model.AProxyUsage)
	out := model.AccountUsage{AProxy: usage}
	if err := ctx.Err(); err != nil {
		return model.AccountUsage{}, err
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		status := model.SnapshotStatus{Invalid: !errors.Is(err, os.ErrNotExist)}
		usage.ModelsStatus, usage.QuotaStatus = status, status
		return out, nil
	}
	defer unix.Close(fd)
	var dirStat unix.Stat_t
	if unix.Fstat(fd, &dirStat) != nil || dirStat.Mode&0022 != 0 {
		usage.ModelsStatus, usage.QuotaStatus = model.SnapshotStatus{Invalid: true}, model.SnapshotStatus{Invalid: true}
		return out, nil
	}
	date := now.Format("2006-01-02")
	usage.Models, usage.ModelsStatus = snapshot(ctx, fd, dirStat.Uid, "models."+date+".json", parseModels)
	usage.Monthly, usage.QuotaStatus = snapshot(ctx, fd, dirStat.Uid, "usage."+date+".json", parseUsage)
	if err := ctx.Err(); err != nil {
		return model.AccountUsage{}, err
	}
	return out, nil
}

func snapshot[T any](ctx context.Context, dir int, owner uint32, name string, parse func([]byte) (T, bool)) (T, model.SnapshotStatus) {
	var zero T
	var status model.SnapshotStatus
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		status.Invalid = !errors.Is(err, os.ErrNotExist)
		return zero, status
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		status.Invalid = true
		return zero, status
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != owner || st.Nlink != 1 {
		status.Invalid = true
		return zero, status
	}
	status.FileModified = info.ModTime()
	// Take a bounded tail using the same inode and size used for mtime.
	offset := max(0, info.Size()-snapshotTailLimit)
	if offset > 0 {
		// Include the previous byte to detect whether the tail starts on a line boundary.
		offset--
	}
	data, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil || int64(len(data)) != info.Size()-offset {
		status.Invalid = true
		return zero, status
	}
	if info.Size() > snapshotTailLimit {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			status.Invalid = true
			return zero, status
		}
	}
	for len(data) != 0 && ctx.Err() == nil {
		i := bytes.LastIndexByte(data, '\n')
		line := bytes.TrimSpace(data[i+1:])
		data = data[:max(i, 0)]
		if len(line) == 0 {
			continue
		}
		if value, ok := parse(line); ok {
			return value, status
		}
		status.Fallback = true
	}
	status.Invalid, status.Fallback = true, false
	return zero, status
}

type envelope[T any] struct {
	OK   bool `json:"ok"`
	Data T    `json:"data"`
}

func parseModels(line []byte) ([]model.AProxyModelLoad, bool) {
	var env envelope[[]struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		Load          string `json:"load"`
		DisplayFactor string `json:"displayFactor"`
	}]
	if json.Unmarshal(line, &env) != nil || !env.OK || env.Data == nil {
		return nil, false
	}
	models := make([]model.AProxyModelLoad, 0, len(env.Data))
	for _, raw := range env.Data {
		if raw.ID == "" {
			return nil, false
		}
		name := model.ProviderLabel(raw.Name)
		if name == "" {
			name = model.ProviderLabel(raw.ID)
		}
		if name == "" {
			return nil, false
		}
		factor := ""
		if _, ok := factorValue(raw.DisplayFactor); ok {
			factor = raw.DisplayFactor
		}
		models = append(models, model.AProxyModelLoad{Name: name, Load: raw.Load, Factor: factor})
	}
	slices.SortFunc(models, func(a, b model.AProxyModelLoad) int {
		if order := cmp.Compare(loadRank(b.Load), loadRank(a.Load)); order != 0 {
			return order
		}
		af, _ := factorValue(a.Factor)
		bf, _ := factorValue(b.Factor)
		if order := cmp.Compare(bf, af); order != 0 {
			return order
		}
		return strings.Compare(a.Name, b.Name)
	})
	return models, true
}

func loadRank(load string) int {
	switch load {
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

var decimalText = regexp.MustCompile(`^[0-9]{1,20}(\.[0-9]{1,20})?$`)
var unitText = regexp.MustCompile(`^[A-Z]{1,12}$`)

func decimal(text string) (float64, bool) {
	if !decimalText.MatchString(text) {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	return value, err == nil && !math.IsNaN(value) && !math.IsInf(value, 0)
}

func factorValue(factor string) (float64, bool) {
	text, ok := strings.CutSuffix(factor, "x")
	if !ok {
		return 0, false
	}
	return decimal(text)
}

func parseUsage(line []byte) (*model.AProxyQuota, bool) {
	var env envelope[struct {
		Windows []struct {
			Level string `json:"level"`
			Quota struct {
				Total     string `json:"total"`
				Used      string `json:"used"`
				Remaining string `json:"remaining"`
				Unit      string `json:"unit"`
				ResetAt   string `json:"resetAt"`
			} `json:"quota"`
		} `json:"windows"`
	}]
	if json.Unmarshal(line, &env) != nil || !env.OK || env.Data.Windows == nil {
		return nil, false
	}
	for _, window := range env.Data.Windows {
		if window.Level != "subscribe_window" {
			continue
		}
		q := window.Quota
		total, totalOK := decimal(q.Total)
		used, usedOK := decimal(q.Used)
		remaining, remainingOK := decimal(q.Remaining)
		reset, err := time.Parse(time.RFC3339Nano, q.ResetAt)
		if !totalOK || !usedOK || !remainingOK || err != nil || !unitText.MatchString(q.Unit) {
			return nil, false
		}
		return &model.AProxyQuota{Total: total, Used: used, Remaining: remaining, Unit: q.Unit, Reset: reset}, true
	}
	return nil, true
}
