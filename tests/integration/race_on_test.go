//go:build race

package integration

// raceEnabled: the race detector slows code several times over, so speed
// targets (AC-40) are reported, not enforced, in a -race run.
const raceEnabled = true
