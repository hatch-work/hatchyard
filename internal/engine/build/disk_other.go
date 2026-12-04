//go:build !linux

package build

import "errors"

// fsUsage needs Linux, where the agent runs next to the registry's volume.
func fsUsage(string) (float64, error) {
	return 0, errors.New("checking the registry's disk needs the agent on the stack's Linux machine")
}
