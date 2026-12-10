package oidckeys_test

import (
	"testing"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
	"github.com/hatch-work/hatchyard/internal/oidckeys/oidckeystest"
)

func TestMemStoreConformance(t *testing.T) {
	oidckeystest.StoreConformance(t, func(*testing.T) oidckeys.KeyStore { return oidckeys.NewMemStoreForTest() })
}
