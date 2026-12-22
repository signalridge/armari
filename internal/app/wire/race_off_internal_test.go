//go:build !race

package wire

// raceDetector is the in-package twin of raceEnabled in wire_test.
const raceDetector = false
