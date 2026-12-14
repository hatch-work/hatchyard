//go:build !race

package connector

// slowdown stretches every wait in the end-to-end tests (3 under the race
// detector, slow_race_test.go).
const slowdown = 1
