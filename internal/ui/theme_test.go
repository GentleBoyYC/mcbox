package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// TestPaletteIsDistinct catches the class of mistake where two semantic states
// are given the same colour, which silently destroys the information the colour
// was supposed to carry.
func TestPaletteIsDistinct(t *testing.T) {
	semantic := map[string]lipgloss.Color{
		"emerald (healthy)": ColorEmerald,
		"amber (warning)":   ColorAmber,
		"crimson (error)":   ColorCrimson,
		"accent (focus)":    ColorAccent,
	}
	seen := map[lipgloss.Color]string{}
	for name, color := range semantic {
		if color == "" {
			t.Errorf("%s has an empty colour", name)
			continue
		}
		if prev, ok := seen[color]; ok {
			t.Errorf("%s and %s share colour %q, so state is not distinguishable", prev, name, color)
		}
		seen[color] = name
	}
}

// TestGlyphsAreSingleCell guards the layout. Wide emoji are the usual culprit:
// they occupy two cells, so every border and column drifts on terminals that
// render them at a different width. CLAUDE.md §4.3 forbids them.
func TestGlyphsAreSingleCell(t *testing.T) {
	glyphs := map[string]string{
		"Bullet":  GlyphBullet,
		"Check":   GlyphCheck,
		"Cross":   GlyphCross,
		"Pointer": GlyphPointer,
		"Divider": GlyphDivider,
		"Rule":    GlyphRule,
		"Arrow":   GlyphArrow,
		"Dot":     GlyphDot,
	}
	for name, glyph := range glyphs {
		if glyph == "" {
			t.Errorf("Glyph%s is empty", name)
			continue
		}
		// A single-cell glyph must occupy exactly one rune and be below the
		// emoji plane; the emoji blocks start at U+1F300.
		runes := []rune(glyph)
		if len(runes) != 1 {
			t.Errorf("Glyph%s = %q is %d runes, want exactly 1", name, glyph, len(runes))
			continue
		}
		if runes[0] >= 0x1F300 {
			t.Errorf("Glyph%s = %q is in the emoji plane (U+%04X); use a geometric symbol", name, glyph, runes[0])
		}
	}
}

// TestBadgesCoverEveryState makes sure no state falls through to a zero value.
func TestBadgesCoverEveryState(t *testing.T) {
	kinds := []BadgeKind{BadgeRunning, BadgeStopped, BadgeError, BadgeStarting, BadgeUnknown}
	seen := map[string]BadgeKind{}

	for _, kind := range kinds {
		label, style := Badge(kind)
		if label == "" {
			t.Errorf("Badge(%d) returned an empty label", kind)
			continue
		}
		if prev, ok := seen[label]; ok {
			t.Errorf("Badge(%d) and Badge(%d) share the label %q", prev, kind, label)
		}
		seen[label] = kind

		rendered := RenderBadge(kind)
		if !strings.Contains(rendered, label) {
			t.Errorf("RenderBadge(%d) = %q does not contain %q", kind, rendered, label)
		}
		if !strings.Contains(rendered, GlyphBullet) {
			t.Errorf("RenderBadge(%d) = %q is missing the status dot", kind, rendered)
		}
		_ = style // colour is asserted via the distinctness test above
	}
}

// TestBadgeLabelWordSize keeps the header from shearing: badges sit in a
// fixed-width bar next to CPU and memory figures.
func TestBadgeLabelWordSize(t *testing.T) {
	for _, kind := range []BadgeKind{BadgeRunning, BadgeStopped, BadgeError, BadgeStarting, BadgeUnknown} {
		label, _ := Badge(kind)
		if len(label) > 10 {
			t.Errorf("Badge(%d) label %q is %d chars; badges must stay under 10 to fit the header",
				kind, label, len(label))
		}
		if label != strings.ToUpper(label) {
			t.Errorf("Badge(%d) label %q is not uppercase; status badges are uppercase by design",
				kind, label)
		}
	}
}

// TestProgressBarClamps is the panicking case: strings.Repeat with a negative
// count panics, so every out-of-range percentage must be clamped first.
func TestProgressBarClamps(t *testing.T) {
	cases := []struct {
		percent float64
		width   int
	}{
		{-100, 10}, {-1, 10}, {0, 10}, {50, 10}, {100, 10}, {1000, 10},
		{50, 0}, {50, -5}, {1e9, 1},
	}
	for _, tc := range cases {
		// The assertion is "does not panic"; Render output is checked separately.
		out := ProgressBar(tc.percent, tc.width)
		if out == "" {
			t.Errorf("ProgressBar(%v, %d) returned an empty string", tc.percent, tc.width)
		}
	}
}

// TestProgressBarReportsPercent asserts the number is always shown: the bar is a
// quick read, the number is the fact.
func TestProgressBarReportsPercent(t *testing.T) {
	for _, pct := range []float64{0, 7, 42, 73, 99, 100} {
		out := ProgressBar(pct, 10)
		if !strings.Contains(out, "%") {
			t.Errorf("ProgressBar(%v) = %q does not show a percentage", pct, out)
		}
	}
}

// TestProgressBarFillCount verifies the fill width actually tracks the value.
func TestProgressBarFillCount(t *testing.T) {
	const width = 20
	cases := []struct {
		percent    float64
		wantFilled int
	}{
		{0, 0}, {50, 10}, {100, 20}, {1, 1}, // 1% must still show something
	}
	for _, tc := range cases {
		out := ProgressBar(tc.percent, width)
		filled := strings.Count(out, "█")
		if filled != tc.wantFilled {
			t.Errorf("ProgressBar(%v, %d) drew %d filled cells, want %d", tc.percent, width, filled, tc.wantFilled)
		}
	}
}

// TestMemoryBar covers the divide-by-zero case that would otherwise print NaN.
func TestMemoryBar(t *testing.T) {
	out := MemoryBar(1500, 4000, 10)
	if !strings.Contains(out, "1500") || !strings.Contains(out, "4000") {
		t.Errorf("MemoryBar = %q, want both the used and limit figures", out)
	}
	if strings.Contains(out, "NaN") || strings.Contains(out, "+Inf") {
		t.Errorf("MemoryBar = %q contains a non-finite percentage", out)
	}

	// A zero limit must not divide by zero.
	out = MemoryBar(0, 0, 10)
	if strings.Contains(out, "NaN") || strings.Contains(out, "+Inf") {
		t.Errorf("MemoryBar with a zero limit = %q contains a non-finite percentage", out)
	}
}

// TestCardHasRoundedBorder checks the structural aesthetic requirement.
func TestCardHasRoundedBorder(t *testing.T) {
	out := Card("Content", "body text")
	// The rounded border corners. Asserting the exact glyphs keeps a future
	// refactor from silently switching to a double or ASCII border.
	for _, corner := range []string{"╭", "╮", "╰", "╯"} {
		if !strings.Contains(out, corner) {
			t.Errorf("Card output is missing the rounded corner %q:\n%s", corner, out)
		}
	}
	for _, ascii := range []string{"+---", "|  ", "==="} {
		if strings.Contains(out, ascii) {
			t.Errorf("Card output contains ASCII art %q; use a rounded Unicode border", ascii)
		}
	}
	if !strings.Contains(out, "Content") {
		t.Errorf("Card output is missing its title:\n%s", out)
	}
}

// TestKeyHintAlwaysRendersQ is the CLAUDE.md §4.3 hard requirement: every screen
// must show a clear way out to the native shell.
func TestKeyHintAlwaysRendersQ(t *testing.T) {
	out := KeyHint("Q", "Exit to Linux shell")
	if !strings.Contains(out, "Q") || !strings.Contains(out, "Exit") {
		t.Errorf("KeyHint = %q, want the key and its label", out)
	}
}

// TestRuleWidth prevents a negative repeat count panic.
func TestRuleWidth(t *testing.T) {
	for _, w := range []int{-5, 0, 1, 10} {
		if out := Rule(w); out == "" {
			t.Errorf("Rule(%d) returned an empty string", w)
		}
	}
}

// TestSectionHeaderHasPointer checks the glyph-based hierarchy.
func TestSectionHeaderHasPointer(t *testing.T) {
	out := SectionHeader("Host")
	if !strings.Contains(out, GlyphPointer) || !strings.Contains(out, "Host") {
		t.Errorf("SectionHeader = %q, want a pointer glyph and the text", out)
	}
}
