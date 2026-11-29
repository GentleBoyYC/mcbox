// Package ui is the Charm-based terminal interface: the Huh setup wizard and the
// Bubble Tea dashboard.
//
// Architecture rule (CLAUDE.md §3): this package may import internal/core and
// internal/infra, but neither of them may ever import this package. The UI is a
// presentation layer only — every rule about memory, ports, archives and
// containers lives below it.
package ui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// The palette is deliberately small and desaturated. CLAUDE.md §4.3 asks for a
// restrained Apple/Keynote look: slate greys as the structural colour, and
// colour used *only* to carry state. A screen where everything is coloured
// carries no information.
//
// Every colour is an ANSI-256 index so the same binary looks correct over SSH in
// a terminal with no truecolour support, which is the actual deployment target.
const (
	// Structural greys. These carry the layout, never meaning.
	ColorSlate      lipgloss.Color = "250" // primary body text
	ColorSlateDim   lipgloss.Color = "245" // secondary text, hints
	ColorSlateFaint lipgloss.Color = "240" // borders, dividers
	ColorInk        lipgloss.Color = "255" // emphasised text on light surfaces
	ColorPaper      lipgloss.Color = "235" // panel background

	// Semantic colours. One meaning each; never reused for decoration.
	ColorEmerald lipgloss.Color = "41"  // healthy / running / success
	ColorAmber   lipgloss.Color = "214" // warning / degraded / pending
	ColorCrimson lipgloss.Color = "203" // error / stopped / failed
	ColorAccent  lipgloss.Color = "111" // focus, selection, key hints
)

// Glyphs are plain geometric Unicode: no emoji, no box-drawing art.
//
// Wide emoji render at unpredictable widths across terminals, which shears the
// layout on the very machines this runs on. These are all single-cell.
const (
	GlyphBullet  = "●" // status dot
	GlyphCheck   = "✓" // success
	GlyphCross   = "✗" // failure
	GlyphPointer = "▸" // selection / list cursor
	GlyphDivider = "│" // vertical rule between columns
	GlyphRule    = "─" // horizontal rule
	GlyphArrow   = "›" // breadcrumb separator
	GlyphDot     = "·" // inline separator
)

// Layout constants. Keeping them here means the wizard and the dashboard cannot
// drift apart visually.
const (
	// MinDashboardWidth is the narrowest terminal the dashboard will render in.
	// Below this the header would wrap and the layout would shear, so the
	// dashboard shows a "resize your terminal" notice instead.
	MinDashboardWidth = 60
	// MinDashboardHeight is the shortest terminal the dashboard will render in.
	MinDashboardHeight = 16

	// ContentPadding is the horizontal breathing room inside a card.
	ContentPadding = 2
	// ProgressBarWidth is the cell count of a stat bar.
	ProgressBarWidth = 24
)

// Style is the shared style bundle. It is built once at package init from the
// palette above so that callers reference semantic names (Style.Error) and never
// raw colour indexes.
type Style struct {
	// Structure
	Title     lipgloss.Style
	Subtitle  lipgloss.Style
	Body      lipgloss.Style
	Hint      lipgloss.Style
	Divider   lipgloss.Style
	Card      lipgloss.Style
	CardTitle lipgloss.Style
	Focus     lipgloss.Style
	Selected  lipgloss.Style

	// State
	Success lipgloss.Style
	Warning lipgloss.Style
	Error   lipgloss.Style
	Accent  lipgloss.Style
}

// DefaultStyle returns the palette wired into styles.
func DefaultStyle() Style {
	return Style{
		Title: lipgloss.NewStyle().
			Foreground(ColorInk).
			Bold(true),
		Subtitle: lipgloss.NewStyle().
			Foreground(ColorSlateDim),
		Body: lipgloss.NewStyle().
			Foreground(ColorSlate),
		Hint: lipgloss.NewStyle().
			Foreground(ColorSlateFaint),
		Divider: lipgloss.NewStyle().
			Foreground(ColorSlateFaint),
		Card: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(ColorSlateFaint).
			Padding(0, ContentPadding),
		CardTitle: lipgloss.NewStyle().
			Foreground(ColorInk).
			Bold(true),
		Focus: lipgloss.NewStyle().
			Foreground(ColorAccent).
			Bold(true),
		Selected: lipgloss.NewStyle().
			Foreground(ColorAccent),
		Success: lipgloss.NewStyle().Foreground(ColorEmerald),
		Warning: lipgloss.NewStyle().Foreground(ColorAmber),
		Error:   lipgloss.NewStyle().Foreground(ColorCrimson),
		Accent:  lipgloss.NewStyle().Foreground(ColorAccent),
	}
}

// Theme is the process-wide style bundle used by the wizard and the dashboard.
var Theme = DefaultStyle()

// -----------------------------------------------------------------------------
// Status badges
// -----------------------------------------------------------------------------

// BadgeKind is the state a badge communicates. The set is closed on purpose: a
// new state must be given a colour deliberately, not inherit a default.
type BadgeKind int

const (
	BadgeRunning BadgeKind = iota
	BadgeStopped
	BadgeError
	BadgeStarting
	BadgeUnknown
)

// Badge returns the text and style for a container state.
//
// The wording is what the operator sees; it never includes the raw docker state
// string, which is jargon ("restarting" vs "Restarting") that changes between
// daemon versions.
func Badge(kind BadgeKind) (label string, style lipgloss.Style) {
	switch kind {
	case BadgeRunning:
		return "RUNNING", Theme.Success
	case BadgeStopped:
		return "STOPPED", Theme.Subtitle
	case BadgeError:
		return "ERROR", Theme.Error
	case BadgeStarting:
		return "STARTING", Theme.Warning
	default:
		return "UNKNOWN", Theme.Warning
	}
}

// RenderBadge renders a status badge as "● RUNNING" with its own colour.
func RenderBadge(kind BadgeKind) string {
	label, style := Badge(kind)
	return style.Render(GlyphBullet + " " + label)
}

// -----------------------------------------------------------------------------
// Progress bars
// -----------------------------------------------------------------------------

// ProgressBar renders a fixed-width bar using block characters, plus the
// percentage. width is the number of cells; it is clamped to at least 1 so a
// tiny terminal cannot produce a negative repeat count (which would panic).
//
// The colour thresholds are the point: green under 70%, amber to 90%, crimson
// above. A bar that is always one colour makes the operator read the number.
func ProgressBar(percent float64, width int) string {
	if width < 1 {
		width = 1
	}
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}

	filled := int(percent / 100 * float64(width))
	if filled > width {
		filled = width
	}
	if percent > 0 && filled == 0 {
		filled = 1 // never show an empty bar for a non-zero value
	}

	style := Theme.Success
	switch {
	case percent >= 90:
		style = Theme.Error
	case percent >= 70:
		style = Theme.Warning
	}

	bar := style.Render(strings.Repeat("█", filled)) +
		Theme.Hint.Render(strings.Repeat("░", width-filled))
	return fmt.Sprintf("%s %3.0f%%", bar, percent)
}

// MemoryBar renders "used / limit MB" with a bar, which is how the dashboard
// header shows container memory pressure.
func MemoryBar(usedMB, limitMB float64, width int) string {
	percent := 0.0
	if limitMB > 0 {
		percent = usedMB / limitMB * 100
	}
	return fmt.Sprintf("%s %s %s %s",
		ProgressBar(percent, width),
		Theme.Body.Render(fmt.Sprintf("%.0f", usedMB)),
		Theme.Hint.Render("/"),
		Theme.Subtitle.Render(fmt.Sprintf("%.0f MB", limitMB)),
	)
}

// -----------------------------------------------------------------------------
// Small layout helpers
// -----------------------------------------------------------------------------

// Card renders a bordered panel with a title line.
func Card(title, body string) string {
	inner := Theme.CardTitle.Render(title)
	if body != "" {
		inner += "\n" + body
	}
	return Theme.Card.Render(inner)
}

// KV renders an aligned "label  value" row, used by the doctor panel.
func KV(label, value string) string {
	return Theme.Subtitle.Render(label) + "  " + Theme.Body.Render(value)
}

// KeyHint renders a keybinding hint as "[Q] Exit".
func KeyHint(key, label string) string {
	return Theme.Accent.Render("["+key+"]") + " " + Theme.Hint.Render(label)
}

// Rule renders a horizontal divider of the given width.
func Rule(width int) string {
	if width < 1 {
		width = 1
	}
	return Theme.Divider.Render(strings.Repeat(GlyphRule, width))
}

// SectionHeader renders a screen section heading with a leading pointer glyph so
// that the eye finds it without a colour change.
func SectionHeader(text string) string {
	return Theme.Accent.Render(GlyphPointer) + " " + Theme.Title.Render(text)
}
