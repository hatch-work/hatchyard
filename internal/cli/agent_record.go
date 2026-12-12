package cli

// The agent keeps the setup record on the data disk up to date
// (setup_record.go): after every request it runs, and every hour, so a
// server lost without a park comes back with its cluster as it was at
// most an hour before. The apps' data on the disk is always current.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
)

const (
	// agentRecordEvery is how often the agent writes the setup record.
	agentRecordEvery = time.Hour
	// agentRecordWarnEvery is how often, at most, it says it cannot.
	agentRecordWarnEvery = 24 * time.Hour
)

// writeRecordNow writes the setup record; tests replace it.
var writeRecordNow = func(ctx context.Context, dir string, cfg *config.Install) error {
	return writeSetupRecord(ctx, dir, cfg, false, nil)
}

// maybeWriteRecord writes the setup record when it is due: an hour after
// the last one, or after a request ran (recordDue).
func (a *agent) maybeWriteRecord(ctx context.Context) {
	now := time.Now()
	if !a.recordDue && !a.lastRecord.IsZero() && now.Sub(a.lastRecord) < agentRecordEvery {
		return
	}
	a.recordDue, a.lastRecord = false, now
	cfg, err := config.LoadInstall(a.dir)
	if err != nil || cfg.DataDisk == nil {
		return
	}
	err = writeRecordNow(ctx, a.dir, cfg)
	if err == nil {
		return
	}
	if !a.recordWarned.IsZero() && now.Sub(a.recordWarned) < agentRecordWarnEvery && !errors.Is(err, context.Canceled) {
		return
	}
	a.recordWarned = now
	a.logf(ctx, slog.LevelWarn, "could not write the setup record to the data disk: %s", a.scrub(sentence(err)))
}
