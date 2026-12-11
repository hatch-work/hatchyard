package cli

// The agent looks at the data disk every minute and sends what it sees to
// the gateway, whose health check raises data_disk_missing and
// data_disk_full (gateway/health_disk.go). The gateway runs in a pod and
// cannot see the server's mounts. A server without a data disk sends that
// it has none, so a problem left from before an undone move clears.

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// agentDiskEvery is how often the agent looks at the data disk.
	agentDiskEvery = time.Minute
	// agentDiskWarnEvery is how often, at most, it logs that it could not
	// send what it saw.
	agentDiskWarnEvery = time.Hour
)

// diskReporter sends the agent's look to the gateway. Tests replace it.
var diskReporter = func(dir string) (func(ctx context.Context, rep gateway.DataDiskReport) error, error) {
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return nil, err
	}
	ak := agentKey(dir)
	if ak == "" {
		return nil, fmt.Errorf("this box has no agent key (%s). Run hatchyard upgrade on the box to make one", filepath.Join(dir, agentKeyFile))
	}
	return client.New(cfg.Gateway.URL, ak).ReportDataDisk, nil
}

// dataDiskReport is what the agent sees of the data disk: whether one is
// expected (hatchyard.yaml), and how it stands.
func dataDiskReport(cfg *config.Install) (gateway.DataDiskReport, error) {
	if cfg.DataDisk == nil || diskDeps.goos() != "linux" {
		return gateway.DataDiskReport{}, nil
	}
	st, err := diskDeps.status()
	if err != nil {
		return gateway.DataDiskReport{}, err
	}
	rep := gateway.DataDiskReport{Expected: true, Mounted: st.Mounted}
	if st.Mounted {
		rep.Marker, rep.Bound, rep.SizeBytes, rep.UsedBytes = st.Marker, st.Bound, st.Size, st.Used
	}
	return rep, nil
}

// maybeReportDataDisk looks at the data disk and tells the gateway, once a
// minute.
func (a *agent) maybeReportDataDisk(ctx context.Context) {
	now := time.Now()
	if !a.lastDisk.IsZero() && now.Sub(a.lastDisk) < agentDiskEvery {
		return
	}
	a.lastDisk = now
	expected := false
	err := func() error {
		cfg, err := config.LoadInstall(a.dir)
		if err != nil {
			return err
		}
		expected = cfg.DataDisk != nil
		rep, err := dataDiskReport(cfg)
		if err != nil {
			return err
		}
		send, err := diskReporter(a.dir)
		if err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := send(cctx, rep); err != nil {
			return fmt.Errorf("could not tell the gateway how the data disk stands: %w", err)
		}
		return nil
	}()
	// Without a data disk there is nothing to warn about: an older gateway
	// that does not take the report yet is fine.
	if err != nil && expected && ctx.Err() == nil && (a.diskWarned.IsZero() || now.Sub(a.diskWarned) >= agentDiskWarnEvery) {
		a.diskWarned = now
		a.logf(ctx, slog.LevelWarn, "%s The health check cannot warn about the data disk until this works.", a.scrub(sentence(err)))
	}
}
