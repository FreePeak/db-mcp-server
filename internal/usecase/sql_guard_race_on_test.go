//go:build race

package usecase

// timingSlowdown scales the absolute 1 MiB time budgets. The race detector
// slows this byte loop by roughly 40x, so the 2s budget is scaled to 60s.
const timingSlowdown = 30
