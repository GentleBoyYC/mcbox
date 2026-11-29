package ui

// Terminal geometry and layout helpers.
//
// These live in their own file because the two layout bugs they fix were both
// "the arithmetic was inlined and nobody could test it":
//
//  1. the header could be one cell wider than the terminal, so the trailing `B`
//     of `3074 / 3139 MB` wrapped onto its own line;
//  2. a panel that returned more lines than it was given pushed the header and
//     the key bar off the screen, because the total was never clamped.
//
// Everything here is a pure function of integers and strings, so the layout can
// be asserted at 80, 100 and 120 columns without a terminal.

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// Layout constants. They are named rather than inlined so that the tests and the
// renderer cannot disagree about how tall a chrome line is.
const (
	// minViewportHeight is the smallest log viewport worth drawing. Below it the
	// panel shows a single line of content; scrollback is meaningless.
	minViewportHeight = 5

	// metricCompactWidth is the column budget below which the header switches to
	// the compact memory rendering ("3.0G/3.1G" instead of "3074 / 3139 MB").
	// It is the width the metrics block needs; see compactMetricsBudget.
	metricCompactWidth = 26
)

// HeaderMode is how much detail the status bar can afford at a given width.
type HeaderMode int

const (
	// HeaderModeFull shows CPU, a bar and the exact memory figures.
	HeaderModeFull HeaderMode = iota
	// HeaderModeCompact drops the bar and shortens the memory figures.
	HeaderModeCompact
	// HeaderModeMinimal shows CPU only; memory does not fit at all.
	HeaderModeMinimal
)

// String makes failure messages readable.
func (m HeaderMode) String() string {
	switch m {
	case HeaderModeFull:
		return "full"
	case HeaderModeCompact:
		return "compact"
	default:
		return "minimal"
	}
}

// formatMemoryPair renders "used / limit MB" in the shortest form that is still
// unambiguous, for the given remaining column budget.
//
// This is the fix for the wrapped `B`. The previous code always rendered
// "3074 / 3139 MB", which is 14 cells, and the header had already spent its
// budget on the server name, the address, the badge and the CPU figure. Below
// roughly 100 columns that overflowed by one cell and the terminal wrapped the
// tail.
//
// Two renderings are offered, and the caller picks by budget:
//
//	full    "3074 / 3139 MB"   (14 cells)
//	compact "3074/3139M"       (11 cells)
//
// Both keep the unit explicit. A pure gigabyte rendering ("3.0G/3.1G") is not
// used: at 4 GB it rounds two distinct numbers to the same string, which is
// exactly the situation where an operator is trying to see the difference.
func formatMemoryPair(usedMB, limitMB float64, mode HeaderMode) string {
	used := clampNonNegative(usedMB)
	limit := clampNonNegative(limitMB)

	switch mode {
	case HeaderModeFull:
		return fmt.Sprintf("%.0f / %.0f MB", used, limit)
	case HeaderModeCompact:
		return fmt.Sprintf("%.0f/%.0fM", used, limit)
	default:
		// Minimal does not render memory at all; returning the compact form keeps
		// the function total and makes the width assertions meaningful.
		return fmt.Sprintf("%.0f/%.0fM", used, limit)
	}
}

// clampNonNegative maps NaN, ±Inf and negatives to 0 so that formatting can never
// emit "NaN" into the header.
func clampNonNegative(v float64) float64 {
	if v != v { // NaN
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1e12 {
		return 1e12
	}
	return v
}

// compactMetricsBudget returns how many columns a header needs for the given
// mode, used to decide the mode before rendering.
//
// These are measured from what viewMetrics() actually emits, with one digit of
// headroom per figure because the CPU reading is printed to one decimal and can
// reach "100.0%":
//
//	full     "cpu 12.5%  │  mem ██████░░░░░░ 38% 3074 / 3139 MB"  ≈ 50
//	compact  "cpu 12.5%  │  mem 3074/3139M"                       ≈ 26
//	minimal  "cpu 12.5%"                                          ≈  9
//
// The full figure is dominated by the progress bar (ProgressBarWidth/2 = 12) and
// the 14-cell "3074 / 3139 MB" pair. Dropping both is what makes the compact mode
// fit an 80-column terminal next to a typical server name and address.
func compactMetricsBudget(mode HeaderMode) int {
	switch mode {
	case HeaderModeFull:
		// cpu(9) + separator(5) + "mem "(4) + bar(12+1) + pair(16) + slack(3)
		return 9 + 5 + 4 + ProgressBarWidth/2 + 1 + 16 + 3
	case HeaderModeCompact:
		// cpu(9) + separator(5) + "mem "(4) + pair(11) + slack(3)
		return 9 + 5 + 4 + 11 + 3
	default:
		return 9
	}
}

// chooseHeaderMode picks the richest mode that fits in budget columns.
func chooseHeaderMode(budget int) HeaderMode {
	switch {
	case budget >= compactMetricsBudget(HeaderModeFull):
		return HeaderModeFull
	case budget >= compactMetricsBudget(HeaderModeCompact):
		return HeaderModeCompact
	default:
		return HeaderModeMinimal
	}
}

// headerChromeHeight reports how many lines the header, tab bar and key bar will
// occupy at a given width.
//
// It is the single source of truth for "how much of the terminal is not the
// panel". View() uses it to size the viewport, and the layout tests use it to
// assert that the total can never exceed the terminal height.
func headerChromeHeight(width int, tabLines, keyLines int) int {
	// Header is one line at any width that renders the full layout (the
	// narrow-terminal two-line fallback is below MinDashboardWidth), plus one
	// rule under the header and one above the key bar.
	const (
		headerLines = 1
		rules       = 2
	)
	return headerLines + tabLines + keyLines + rules
}

// viewportHeight computes the height available to the active panel.
//
// The formula is the one CLAUDE.md-adjacent bug report specified:
//
//	viewportHeight = max(5, termHeight - headerHeight - footerHeight)
//
// with the tab bar and the two rules counted as part of the chrome. Clamping to
// at least minViewportHeight keeps a panel readable on a short terminal; View()
// separately refuses to draw at all below MinDashboardHeight, so the clamp is a
// safety net rather than the normal path.
func viewportHeight(termHeight, chromeHeight int) int {
	h := termHeight - chromeHeight
	if h < minViewportHeight {
		return minViewportHeight
	}
	return h
}

// wrapLogLine wraps one log line to width columns and reports how many rows it
// occupies.
//
// Log lines are not prose: a stack trace has no spaces to break on, and a
// truncated line loses the exception message that makes the line useful. So this
// is a hard character wrap, not a word wrap, and it counts rows from the wrapped
// output rather than from a heuristic.
//
// The function returns the wrapped text and the row count. Callers use the row
// count to charge the viewport for a long line instead of letting it overflow.
func wrapLogLine(text string, width int) (string, int) {
	if width <= 0 {
		return "", 1
	}
	if text == "" {
		return "", 1
	}

	// Work in display cells, not runes: a CJK character is two cells wide and
	// counting runes under-reports the rows by half.
	var (
		builder strings.Builder
		cells   int
		rows    = 1
	)
	for _, r := range text {
		w := runeCellWidth(r)
		if cells+w > width {
			builder.WriteString("\n")
			rows++
			cells = 0
			// A single character wider than the whole viewport (a very narrow
			// terminal) is emitted anyway rather than looping forever.
			if w > width {
				builder.WriteRune(r)
				cells = w
				continue
			}
		}
		builder.WriteRune(r)
		cells += w
	}
	return builder.String(), rows
}

// runeCellWidth reports the display width of a rune in terminal cells.
//
// It covers what actually appears in Minecraft logs: ASCII, and CJK from
// localized server messages and player names. Combining marks are zero width.
func runeCellWidth(r rune) int {
	switch {
	case r == 0:
		return 0
	case r < 0x20: // control characters are not drawn
		return 0
	case r < 0x7F:
		return 1
	case r >= 0x0300 && r <= 0x036F: // combining diacritical marks
		return 0
	case r >= 0x1100 && (r <= 0x115F || // Hangul Jamo
		r == 0x2329 || r == 0x232A ||
		(r >= 0x2E80 && r <= 0xA4CF) || // CJK radicals .. Yi
		(r >= 0xAC00 && r <= 0xD7A3) || // Hangul syllables
		(r >= 0xF900 && r <= 0xFAFF) || // CJK compatibility ideographs
		(r >= 0xFE30 && r <= 0xFE6F) || // CJK compatibility forms
		(r >= 0xFF00 && r <= 0xFF60) || // fullwidth forms
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF)): // emoji (defensive; mcbox avoids them)
		return 2
	default:
		return 1
	}
}

// wrapLogLines wraps a block of log lines and returns the wrapped lines plus the
// total row count.
func wrapLogLines(lines []string, width int) ([]string, int) {
	out := make([]string, 0, len(lines))
	total := 0
	for _, line := range lines {
		wrapped, rows := wrapLogLine(line, width)
		if wrapped == "" {
			out = append(out, "")
			total++
			continue
		}
		for _, sub := range strings.Split(wrapped, "\n") {
			out = append(out, sub)
		}
		total += rows
	}
	return out, total
}

// stackAtBottom pads lines with blank rows so that content is anchored to the
// bottom of a fixed-height area, which is how a log viewport behaves: new output
// appears at the bottom and the region above it stays empty until it fills.
//
// Using this instead of "print what you have" is what keeps the surrounding
// chrome from moving when only two log lines exist.
func stackAtBottom(lines []string, height int) []string {
	if height <= 0 {
		return nil
	}
	if len(lines) >= height {
		return lines[len(lines)-height:]
	}
	out := make([]string, 0, height)
	pad := height - len(lines)
	for i := 0; i < pad; i++ {
		out = append(out, "")
	}
	out = append(out, lines...)
	return out
}

// fitLineWidth truncates or pads a rendered line to exactly width cells.
//
// "Exactly" is the important word: the header is assembled from several styled
// segments, and any segment whose display width differs from what its byte length
// suggests (ANSI escapes, wide runes) makes the sum wrong. Forcing the final line
// to the terminal width is the belt-and-braces guarantee that the header occupies
// one row and no more.
func fitLineWidth(line string, width int) string {
	if width <= 0 {
		return ""
	}
	current := lipgloss.Width(line)
	if current == width {
		return line
	}
	if current > width {
		return lipgloss.NewStyle().MaxWidth(width).Render(line)
	}
	return line + strings.Repeat(" ", width-current)
}

// truncateToWidth shortens a string to at most width display cells, appending an
// ellipsis when it had to cut. It never returns a string wider than width.
func truncateToWidth(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if lipgloss.Width(text) <= width {
		return text
	}
	if width <= 3 {
		// No room for an ellipsis; just hard-cut.
		out := make([]rune, 0, width)
		cells := 0
		for _, r := range text {
			w := runeCellWidth(r)
			if cells+w > width {
				break
			}
			out = append(out, r)
			cells += w
		}
		return string(out)
	}
	target := width - 3 // reserve "…" (1 cell) plus the padding around it
	out := make([]rune, 0, len(text))
	cells := 0
	for _, r := range text {
		w := runeCellWidth(r)
		if cells+w > target {
			break
		}
		out = append(out, r)
		cells += w
	}
	return string(out) + "…"
}
