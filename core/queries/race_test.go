//go:build race

package queries

// raceOn: the race detector slows the engine several times over, so timing guards skip.
const raceOn = true
