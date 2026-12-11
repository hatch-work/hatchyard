package cli

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
)

func TestAgentDataDiskReport(t *testing.T) {
	disk := installFakeDisk(t)
	rep, err := dataDiskReport(&config.Install{})
	if err != nil || rep.Expected {
		t.Fatalf("no disk: %+v %v", rep, err)
	}
	cfg := &config.Install{DataDisk: &config.DataDisk{UUID: "u"}}
	rep, _ = dataDiskReport(cfg)
	if !rep.Expected || !rep.Mounted || !rep.Bound || rep.SizeBytes != 100 || rep.UsedBytes != 10 {
		t.Fatalf("got %+v", rep)
	}
	disk.state = datadisk.State{}
	rep, _ = dataDiskReport(cfg)
	if !rep.Expected || rep.Mounted || rep.SizeBytes != 0 {
		t.Fatalf("missing: %+v", rep)
	}
}
