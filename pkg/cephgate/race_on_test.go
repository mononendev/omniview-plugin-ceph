//go:build race

package cephgate_test

// raceOn: the tests run with the race detector, which makes the exhaustive orders of four gates take minutes. The job
// "Change safety" runs them without it.
const raceOn = true
