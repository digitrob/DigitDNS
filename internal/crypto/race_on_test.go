//go:build race

package crypto

// raceDetectorEnabled lets timing-sensitive tests describe the cost of the
// production build; the race detector's instrumentation inflates CPU-bound work
// by several times and would make those assertions meaningless.
const raceDetectorEnabled = true
