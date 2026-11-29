//go:build race

package engine_test

// The race detector makes the largest days take many times as long, and the work
// bounds they are there for do not depend on it: it looks for races on smaller
// ones.
const degenerateOrders = 1200
