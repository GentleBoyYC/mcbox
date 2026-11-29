package ui

// Tests for the two layout bugs found on a real Ubuntu host:
//
//  1. the header wrapped its trailing "B" onto a second line, because the memory
//     figure was always rendered at full width regardless of how much room was
//     left;
//  2. a burst of log output pushed the header and the key bar off the screen,
//     because the panel was allowed to return more lines than the terminal had.
//
// Both are arithmetic, so both are testable without a terminal.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/GentleBoyYC/mcbox/internal/infra"
	"github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// logLineForTest builds a log line the way the docker stream would deliver one.
func logLineForTest(text string) infra.LogLine {
	return infra.LogLine{Stream: "stdout", Text: text}
}

// lineWidths reports the display width of every line in a rendered block.
func lineWidths(block string) []int {
	lines := strings.Split(block, "\n")
	out := make([]int, len(lines))
	for i, line := range lines {
		out[i] = lipgloss.Width(line)
	}
	return out
}

// TestHeaderIsExactlyOneLineAtEveryWidth is the direct regression test for the
// wrapped "B". 80, 100 and 120 columns are the sizes named in the bug report, and
// 60/72 are added because a phone SSH client is narrower than a laptop.
func TestHeaderIsExactlyOneLineAtEveryWidth(t *testing.T) {
	widths := []int{60, 72, 80, 100, 120, 160, 200}

	for _, width := range widths {
		t.Run(fmt.Sprintf("%d_cols", width), func(t *testing.T) {
			cfg := testConfig()
			// The exact values from the report: 98% of 3139 MB.
			cfg.Address = "203.0.113.7:25565"
			model := sized(t, cfg, width, 40)
			model.statsOK = true
			model.stats.CPUPercent = 12.5
			model.stats.MemoryUsedMB = 3074
			model.stats.MemoryLimitMB = 3139
			model.stats.MemoryPercent = 3074.0 / 3139.0 * 100

			header := model.viewStatusBar()
			if strings.Contains(header, "\n") {
				t.Fatalf("header at %d cols wrapped onto %d lines:\n%s",
					width, strings.Count(header, "\n")+1, header)
			}
			if got := lipgloss.Width(header); got > width {
				t.Errorf("header at %d cols is %d cells wide, so it would wrap:\n%s", width, got, header)
			}
		})
	}
}

// TestHeaderNeverWrapsForExtremeValues makes sure the fallbacks hold for the
// numbers that break naive formatting: a full disk of logs, a 100% CPU reading,
// a 4-digit memory figure and a very long server name.
func TestHeaderNeverWrapsForExtremeValues(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*DashboardModel)
	}{
		{"100 percent cpu", func(m *DashboardModel) {
			m.stats.CPUPercent = 100
			m.stats.MemoryUsedMB = 3074
			m.stats.MemoryLimitMB = 3139
		}},
		{"five digit memory", func(m *DashboardModel) {
			m.stats.CPUPercent = 99.9
			m.stats.MemoryUsedMB = 65536
			m.stats.MemoryLimitMB = 65536
		}},
		{"long server name", func(m *DashboardModel) {
			m.cfg.ServerName = strings.Repeat("long-name-", 8)
			m.stats.CPUPercent = 12.5
			m.stats.MemoryUsedMB = 1024
			m.stats.MemoryLimitMB = 4096
		}},
		{"docker unreachable", func(m *DashboardModel) {
			m.dockerErr = fmt.Errorf("daemon down")
			m.stats.CPUPercent = 12.5
			m.stats.MemoryUsedMB = 1024
			m.stats.MemoryLimitMB = 4096
		}},
	}

	for _, tc := range cases {
		for _, width := range []int{60, 80, 100, 120} {
			t.Run(fmt.Sprintf("%s_at_%d", strings.ReplaceAll(tc.name, " ", "_"), width), func(t *testing.T) {
				model := sized(t, testConfig(), width, 40)
				model.statsOK = true
				tc.setup(model)

				header := model.viewStatusBar()
				if strings.Contains(header, "\n") {
					t.Errorf("header wrapped at %d cols:\n%s", width, header)
				}
				if got := lipgloss.Width(header); got > width {
					t.Errorf("header is %d cells at %d cols:\n%s", got, width, header)
				}
			})
		}
	}
}

// TestHeaderKeepsIdentityWhenNarrow ensures truncation drops metrics, not the
// server name: an operator must always know which server they are looking at.
func TestHeaderKeepsIdentityWhenNarrow(t *testing.T) {
	cfg := testConfig()
	cfg.ServerName = "prod-survival"
	model := sized(t, cfg, 60, 40)
	model.statsOK = true
	model.stats.MemoryUsedMB = 3074
	model.stats.MemoryLimitMB = 3139

	header := model.viewStatusBar()
	if !strings.Contains(header, "prod-survival") {
		t.Errorf("header dropped the server name at 60 cols:\n%s", header)
	}
}

// TestHeaderModeSelection pins the thresholds so a future tweak to the budgets
// cannot silently reintroduce the overflow.
func TestHeaderModeSelection(t *testing.T) {
	full := compactMetricsBudget(HeaderModeFull)
	compact := compactMetricsBudget(HeaderModeCompact)

	tests := []struct {
		name   string
		budget int
		want   HeaderMode
	}{
		{"nothing left", 0, HeaderModeMinimal},
		{"a few cells", 8, HeaderModeMinimal},
		{"exactly minimal", compactMetricsBudget(HeaderModeMinimal), HeaderModeMinimal},
		{"one short of compact", compact - 1, HeaderModeMinimal},
		{"exactly compact", compact, HeaderModeCompact},
		{"one short of full", full - 1, HeaderModeCompact},
		{"exactly full", full, HeaderModeFull},
		{"plenty", 200, HeaderModeFull},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooseHeaderMode(tc.budget); got != tc.want {
				t.Errorf("chooseHeaderMode(%d) = %v, want %v", tc.budget, got, tc.want)
			}
		})
	}
}

// TestHeaderModeIsMonotonic: more room must never produce a *less* detailed
// header, which is the property a threshold table is easy to break.
func TestHeaderModeIsMonotonic(t *testing.T) {
	rank := func(m HeaderMode) int {
		switch m {
		case HeaderModeFull:
			return 2
		case HeaderModeCompact:
			return 1
		default:
			return 0
		}
	}

	prevRank := rank(chooseHeaderMode(0))
	for budget := 0; budget <= 200; budget++ {
		got := rank(chooseHeaderMode(budget))
		// Detail may increase as the budget grows, never decrease.
		if got < prevRank {
			t.Fatalf("chooseHeaderMode got *less* detailed as the budget grew: at %d it ranked %d after %d",
				budget, got, prevRank)
		}
		prevRank = got
	}

	// And the ends are pinned, so the loop above cannot pass by being constant.
	if chooseHeaderMode(0) != HeaderModeMinimal {
		t.Error("a zero budget should select the minimal mode")
	}
	if chooseHeaderMode(200) != HeaderModeFull {
		t.Error("a generous budget should select the full mode")
	}
}

// TestFormatMemoryPair is the formatting contract: every mode is bounded, and
// none of them emit NaN or a negative number.
func TestFormatMemoryPair(t *testing.T) {
	tests := []struct {
		name     string
		used     float64
		limit    float64
		mode     HeaderMode
		maxWidth int
	}{
		{"full typical", 3074, 3139, HeaderModeFull, 16},
		{"compact typical", 3074, 3139, HeaderModeCompact, 13},
		{"full zero", 0, 4096, HeaderModeFull, 16},
		{"compact zero", 0, 4096, HeaderModeCompact, 13},
		{"full max", 65536, 65536, HeaderModeFull, 16},
		{"compact max", 65536, 65536, HeaderModeCompact, 13},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatMemoryPair(tc.used, tc.limit, tc.mode)
			if strings.Contains(got, "NaN") || strings.Contains(got, "Inf") {
				t.Errorf("formatMemoryPair = %q contains a non-finite value", got)
			}
			if strings.Contains(got, "-") {
				t.Errorf("formatMemoryPair = %q contains a negative sign", got)
			}
			if w := lipgloss.Width(got); w > tc.maxWidth {
				t.Errorf("formatMemoryPair = %q is %d cells, budget is %d", got, w, tc.maxWidth)
			}
		})
	}
}

// TestFormatMemoryPairHandlesGarbage covers the NaN/negative inputs that come
// from a docker stats sample taken before the container is up.
func TestFormatMemoryPairHandlesGarbage(t *testing.T) {
	inputs := [][2]float64{
		{-1, -1},
		{0, 0},
		{1024, 0},
		{1e300, 1e300},
	}
	for _, in := range inputs {
		for _, mode := range []HeaderMode{HeaderModeFull, HeaderModeCompact, HeaderModeMinimal} {
			got := formatMemoryPair(in[0], in[1], mode)
			if strings.Contains(got, "NaN") || strings.Contains(got, "Inf") || strings.Contains(got, "-") {
				t.Errorf("formatMemoryPair(%v, %v, %v) = %q is not safe to print", in[0], in[1], mode, got)
			}
		}
	}
}

// TestViewportHeightFormula pins `max(5, term - chrome)` exactly as specified.
func TestViewportHeightFormula(t *testing.T) {
	const chrome = 6 // header + rule + tabs + rule + keys, roughly
	tests := []struct {
		term int
		want int
	}{
		{40, 34},
		{30, 24},
		{20, 14},
		{11, 5},
		{10, 5},
		{6, 5},
		{1, 5},
		{0, 5},
		{-10, 5},
	}
	for _, tc := range tests {
		if got := viewportHeight(tc.term, chrome); got != tc.want {
			t.Errorf("viewportHeight(%d, %d) = %d, want %d", tc.term, chrome, got, tc.want)
		}
	}
}

// TestViewportHeightNeverExceedsTerminal is the safety property: chrome plus
// viewport must fit, or the screen scrolls.
func TestViewportHeightNeverExceedsTerminal(t *testing.T) {
	for term := MinDashboardHeight; term <= 200; term++ {
		for chrome := 1; chrome <= 12; chrome++ {
			vp := viewportHeight(term, chrome)
			if chrome+vp > term && vp != minViewportHeight {
				t.Errorf("term=%d chrome=%d viewport=%d: chrome+viewport=%d exceeds the terminal",
					term, chrome, vp, chrome+vp)
			}
		}
	}
}

// TestViewTotalHeightIsAlwaysTerminalHeight is the headline regression test for
// the "header scrolled away" bug: whatever the model state, View() must return
// exactly the terminal height, so the header is on line 1 and the key bar on the
// last line.
func TestViewTotalHeightIsAlwaysTerminalHeight(t *testing.T) {
	sizes := []struct{ w, h int }{
		{60, 16}, {80, 24}, {100, 30}, {120, 40}, {200, 60},
	}

	for _, size := range sizes {
		t.Run(fmt.Sprintf("%dx%d", size.w, size.h), func(t *testing.T) {
			model := sized(t, testConfig(), size.w, size.h)
			model.statsOK = true
			model.stats.MemoryUsedMB = 3074
			model.stats.MemoryLimitMB = 3139

			// Flood the console: this is the state that used to break the layout.
			for i := 0; i < 500; i++ {
				model.appendLogLine(logLineForTest(fmt.Sprintf("[12:00:%02d] [INFO] chunk line %d", i%60, i)))
			}

			out := model.View()
			lines := strings.Split(out, "\n")
			if len(lines) != size.h {
				t.Errorf("View() rendered %d lines at %dx%d, want exactly %d",
					len(lines), size.w, size.h, size.h)
			}

			// The key bar must be on the last line, always.
			last := lines[len(lines)-1]
			if !strings.Contains(last, "[Q]") {
				t.Errorf("the last line is not the key bar:\n%q", last)
			}

			// The header must be on the first line, always.
			first := lines[0]
			if !strings.Contains(first, testConfig().ServerName) {
				t.Errorf("the first line is not the header:\n%q", first)
			}
		})
	}
}

// TestViewHeaderAndKeyBarSurviveLogFlood is the behavioural half: after the flood
// the header is still one line and the key bar is still present.
func TestViewHeaderAndKeyBarSurviveLogFlood(t *testing.T) {
	model := sized(t, testConfig(), 100, 24)
	for i := 0; i < 2000; i++ {
		model.appendLogLine(logLineForTest(strings.Repeat("x", 300)))
	}
	out := model.View()
	lines := strings.Split(out, "\n")

	if len(lines) != 24 {
		t.Fatalf("View() = %d lines, want 24", len(lines))
	}
	for i, line := range lines {
		if w := lipgloss.Width(line); w > 100 {
			t.Errorf("line %d is %d cells wide, terminal is 100:\n%q", i, w, line)
		}
	}
	if !strings.Contains(lines[23], "Exit to Shell") {
		t.Errorf("last line is not the key bar: %q", lines[23])
	}
}

// TestEveryPanelRespectsItsHeight walks all four tabs, because the original bug
// was panel-specific: the console was fine, the doctor panel was not.
func TestEveryPanelRespectsItsHeight(t *testing.T) {
	for tab := dashboardTab(0); tab < tabCount; tab++ {
		t.Run(tab.title(), func(t *testing.T) {
			model := sized(t, testConfig(), 100, 30)
			model.tab = tab
			model.statsOK = true
			for i := 0; i < 800; i++ {
				model.appendLogLine(logLineForTest(fmt.Sprintf("line %d", i)))
			}

			out := model.View()
			if got := len(strings.Split(out, "\n")); got != 30 {
				t.Errorf("panel %s rendered %d lines, want 30", tab.title(), got)
			}
			for i, line := range strings.Split(out, "\n") {
				if w := lipgloss.Width(line); w > 100 {
					t.Errorf("panel %s line %d is %d cells wide", tab.title(), i, w)
				}
			}
		})
	}
}

// TestResizeKeepsLayoutSane covers the WindowSizeMsg path, which is how a tmux
// pane being resized reaches the model.
func TestResizeKeepsLayoutSane(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	model.statsOK = true
	for i := 0; i < 300; i++ {
		model.appendLogLine(logLineForTest(fmt.Sprintf("line %d", i)))
	}

	sizes := []struct{ w, h int }{{120, 40}, {100, 30}, {80, 24}, {140, 50}, {60, 16}}
	for _, size := range sizes {
		model.Update(tea.WindowSizeMsg{Width: size.w, Height: size.h})
		out := model.View()
		lines := strings.Split(out, "\n")
		if len(lines) > size.h {
			t.Errorf("after resize to %dx%d, View() rendered %d lines", size.w, size.h, len(lines))
		}
		for i, line := range lines {
			if w := lipgloss.Width(line); w > size.w {
				t.Errorf("after resize to %dx%d, line %d is %d cells wide:\n%q",
					size.w, size.h, i, w, line)
			}
		}
	}
}

// TestTooSmallNoticeStillFits checks the fallback branch does not itself overflow.
func TestTooSmallNoticeStillFits(t *testing.T) {
	sizes := []struct{ w, h int }{{40, 10}, {30, 8}, {20, 6}, {59, 15}}
	for _, size := range sizes {
		model := sized(t, testConfig(), size.w, size.h)
		out := model.View()
		for i, line := range strings.Split(out, "\n") {
			// The notice may be padded or clipped, but must not exceed the width
			// by more than the box border in the wider branch.
			if w := lipgloss.Width(line); w > size.w+4 {
				t.Errorf("too-small notice at %dx%d line %d is %d cells:", size.w, size.h, i, w)
			}
		}
		if !strings.Contains(out, "Q") {
			t.Errorf("too-small notice at %dx%d does not offer the Q exit", size.w, size.h)
		}
	}
}
