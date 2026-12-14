//go:build race

package connector

// slowdown stretches every wait in the end-to-end tests: the race
// detector runs code several times slower, and CI runs it beside other
// packages on two cores.
const slowdown = 3
