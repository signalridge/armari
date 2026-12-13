//go:build race

package library_test

// raceEnabled is true when the race detector is on (it slows SQLite about 30x).
const raceEnabled = true
