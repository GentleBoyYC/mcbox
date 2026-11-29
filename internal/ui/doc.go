// Package ui hosts the Charm-based terminal interface: the Huh setup wizard and
// the Bubble Tea dashboard.
//
// Architecture rule (CLAUDE.md §3): this package may import internal/core and
// internal/infra, but neither of them may ever import this package. Phase 1
// deliberately ships no UI code — the package exists so the boundary is fixed
// before the first screen is written.
package ui
