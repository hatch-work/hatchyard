package bundles_test

import (
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The installer's Gateway port is exactly a subset of the operator client.
var _ bundles.Gateway = (*client.Client)(nil)
