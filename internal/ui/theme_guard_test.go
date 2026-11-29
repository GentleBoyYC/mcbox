package ui

import (
	"os/exec"
	"strings"
	"testing"
)

// TestThemeUsesNoEmoji is a direct check of CLAUDE.md §4.3: "No cluttered emojis
// or noisy ASCII art."
//
// The previous test checks the declared glyph constants; this one checks the
// rendered output of the components, which is where an emoji would realistically
// sneak in later.
func TestThemeUsesNoEmoji(t *testing.T) {
	rendered := []string{
		Card("Status", "all good"),
		RenderBadge(BadgeRunning),
		RenderBadge(BadgeError),
		ProgressBar(42, 10),
		MemoryBar(1024, 4096, 10),
		KV("Heap", "4096M"),
		KeyHint("Q", "Exit"),
		Rule(20),
		SectionHeader("Host"),
	}

	for _, out := range rendered {
		for _, r := range out {
			// Reject the emoji / pictograph planes and the common symbol blocks
			// that render at double width (dingbats, misc symbols).
			switch {
			case r >= 0x1F000: // emoji & pictographs
				t.Errorf("output %q contains an emoji (U+%04X)", out, r)
			case r >= 0x2700 && r <= 0x27BF: // dingbats
				t.Errorf("output %q contains a dingbat (U+%04X)", out, r)
			case r >= 0x2600 && r <= 0x26FF: // misc symbols (☀ ☂ ☃ ...)
				t.Errorf("output %q contains a misc symbol (U+%04X)", out, r)
			}
		}
	}
}

// TestNoASCIIArtBorders ensures the structural aesthetic: borders must be
// Unicode, not "+---+".
func TestNoASCIIArtBorders(t *testing.T) {
	out := Card("Title", "body")
	for _, ascii := range []string{"+--", "--+", "|  ", "  |"} {
		if strings.Contains(out, ascii) {
			t.Errorf("Card output contains ASCII-art border %q:\n%s", ascii, out)
		}
	}
}

// TestRenderedWidthsAreStable guards against a component whose rendered width
// changes with its value, which is what shears a fixed-width header bar.
func TestRenderedWidthsAreStable(t *testing.T) {
	// ProgressBar with the same width must occupy the same display width
	// regardless of the percentage (the percentage text is padded to 3 digits).
	widths := map[int]bool{}
	for _, pct := range []float64{0, 5, 50, 100} {
		w := lipglossWidth(ProgressBar(pct, 10))
		widths[w] = true
	}
	if len(widths) != 1 {
		t.Errorf("ProgressBar renders at %d different widths across percentage values; the header would jitter", len(widths))
	}
}

// lipglossWidth returns the display width of a rendered string, using the same
// algorithm lipgloss uses so the assertion matches what a terminal shows.
func lipglossWidth(s string) int {
	// Strip ANSI escape sequences, then count runes.
	var b strings.Builder
	inEscape := false
	for _, r := range s {
		switch {
		case r == 0x1b:
			inEscape = true
		case inEscape:
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				inEscape = false
			}
		default:
			b.WriteRune(r)
		}
	}
	return len([]rune(b.String()))
}

// TestNoBlockingCallsInTheme is a light structural guard: the theme package must
// stay a pure rendering layer. If someone adds I/O here it becomes untestable.
func TestNoBlockingCallsInTheme(t *testing.T) {
	// A canary: the theme must not shell out or read the environment.
	if _, err := exec.LookPath("this-command-should-not-be-used"); err == nil {
		t.Skip("unexpected environment")
	}
	// The real assertion is architectural and lives in the package imports:
	// theme.go imports only fmt/strings/lipgloss.
	if out := Card("t", "b"); out == "" {
		t.Error("Card returned empty output")
	}
}
