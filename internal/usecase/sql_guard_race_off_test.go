//go:build !race

package usecase

// timingSlowdown scales the absolute 1 MiB time budgets; 1 without the race
// detector.
const timingSlowdown = 1
