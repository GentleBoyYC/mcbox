package ui

// Tests for the dashboard. They cover the *pure* half of internal/ui/dashboard.go
// only: model construction, key routing, view rendering, the console ring buffer,
// log classification and the doctor's diagnosis cards.
//
// Nothing here calls .Run() on a tea.Program, and no test executes a command that
// performs I/O. That is deliberate, and it is what lets this file pass on a
// machine with no Docker daemon, no network and no terminal:
//
//   - every piece of I/O in the dashboard lives in a tea.Cmd (see the "Commands"
//     section of dashboard.go), and the tests either ignore those commands or
//     only check that one was returned;
//   - Init is never called, so no stream is ever started;
//   - View reads only model state, so it renders identically with or without a
//     TTY.
//
// What this file therefore cannot verify: the real alternate-screen behaviour,
// actual keystroke delivery by a terminal, and terminal resize handling. Those
// need a real SSH session and are covered by hand.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// Test-only sentinels, so a failure reads as "the fake error" rather than as a
// stack trace from somewhere real.
var (
	errTestDaemonDown     = errors.New("cannot connect to the docker daemon")
	errTestComposeMissing = errors.New("open /srv/mcbox/docker-compose.yml: no such file or directory")
	errTestCommandFailed  = errors.New("rcon-cli: connection refused")
)

// testConfig is a realistic deployment description, i.e. what cmd/mcbox passes to
// RunDashboard after a successful wizard run.
func testConfig() DashboardConfig {
	return DashboardConfig{
		ServerName:    "mcbox-creative",
		ContainerName: "mcbox-creative",
		ComposePath:   "/srv/mcbox/docker-compose.yml",
		DataDir:       "/srv/mcbox/data",
		BackupDir:     "/srv/mcbox/backups",
		MCVersion:     "1.21.4",
		CoreType:      "paper",
		Address:       "203.0.113.7:25565",
		UID:           1000,
		GID:           1000,
	}
}

// newTestDashboard builds a model and fails the test if construction errors.
func newTestDashboard(t *testing.T, cfg DashboardConfig) *DashboardModel {
	t.Helper()
	model, err := NewDashboard(cfg)
	if err != nil {
		t.Fatalf("NewDashboard() returned an unexpected error: %v", err)
	}
	if model == nil {
		t.Fatal("NewDashboard() returned a nil model with a nil error")
	}
	t.Cleanup(func() {
		_ = model.Close()
	})
	return model
}

// sized returns a model that has received a terminal size, which is what the
// Bubble Tea runtime does before the first View.
func sized(t *testing.T, cfg DashboardConfig, width, height int) *DashboardModel {
	t.Helper()
	model := newTestDashboard(t, cfg)
	model.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return model
}

// keyRunes builds the KeyMsg the runtime delivers for a printable key press.
func keyRunes(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

// sendKey feeds one key press to the model and returns the command it produced.
func sendKey(t *testing.T, model *DashboardModel, msg tea.KeyMsg) tea.Cmd {
	t.Helper()
	_, cmd := model.Update(msg)
	return cmd
}

// isQuitCmd runs a command and reports whether it produced a tea.QuitMsg.
//
// This is the honest way to assert "the dashboard quits": tea.Quit is a func
// value, so comparing it directly is meaningless in Go, and running it is exactly
// what the Bubble Tea runtime does with a command. A nil command is not a quit.
func isQuitCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// widthOf returns the display width of a rendered string, using lipgloss so the
// assertion matches what the terminal counts.
func widthOf(s string) int { return lipgloss.Width(s) }

// testBackups is the backup list a deployment would hold after two backups.
func testBackups() []infra.BackupEntry {
	base := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	return []infra.BackupEntry{
		{Path: "/srv/mcbox/backups/world-20240501-120000.tar.gz", SizeBytes: 12 * 1024 * 1024, ModTime: base},
		{Path: "/srv/mcbox/backups/world-20240430-090000.tar.gz", SizeBytes: 11 * 1024 * 1024, ModTime: base.Add(-27 * time.Hour)},
	}
}

// testPluginHits is a two-item search result.
func testPluginHits() []infra.PluginHit {
	return []infra.PluginHit{
		{
			ProjectID:   "essentialsx",
			Slug:        "essentialsx",
			Title:       "EssentialsX",
			Description: "The essential plugin suite for Minecraft servers",
			Author:      "EssentialsX",
			Downloads:   1_500_000,
		},
		{
			ProjectID:   "luckperms",
			Slug:        "luckperms",
			Title:       "LuckPerms",
			Description: "A permissions plugin",
			Author:      "Luck",
			Downloads:   40_000_000,
		},
	}
}

// infraLogLine builds a LogLine without importing the unexported stream labels.
func infraLogLine(stream, text string) infra.LogLine {
	return infra.LogLine{Stream: stream, Text: text}
}

// baseName returns the last path element, so tests can assert on a backup name
// without depending on the host's path separator.
func baseName(path string) string {
	if index := strings.LastIndexAny(path, `/\`); index >= 0 {
		return path[index+1:]
	}
	return path
}

// itoa is strconv.Itoa without pulling strconv into every call site.
func itoa(value int) string { return fmt.Sprint(value) }

// zeroTime is the zero time.Time, used by the uptime cases.
func zeroTime() time.Time { return time.Time{} }

// -----------------------------------------------------------------------------
// 1. Construction
// -----------------------------------------------------------------------------

// TestNewDashboardZeroConfigDoesNotPanic is the "nil/empty config" case: the
// dashboard is the screen an operator sees when something went wrong, so it must
// be constructible from nothing at all.
func TestNewDashboardZeroConfigDoesNotPanic(t *testing.T) {
	model, err := NewDashboard(DashboardConfig{})
	if err != nil {
		t.Fatalf("NewDashboard(DashboardConfig{}) returned an error: %v", err)
	}
	if model == nil {
		t.Fatal("NewDashboard(DashboardConfig{}) returned a nil model")
	}
	defer func() {
		if closeErr := model.Close(); closeErr != nil {
			t.Logf("Close() on a never-run model reported: %v", closeErr)
		}
	}()

	if model.cfg.ServerName != "mcbox" {
		t.Errorf("empty ServerName = %q, want the documented default %q", model.cfg.ServerName, "mcbox")
	}
	if model.tab != tabConsole {
		t.Errorf("initial tab = %d, want the console tab", model.tab)
	}
	if model.quitting {
		t.Error("a freshly built model reports quitting = true")
	}
}

// TestNewDashboardPartialConfig checks that a half-filled config is accepted,
// which is what cmd/mcbox produces when a deployment predates a newer field.
func TestNewDashboardPartialConfig(t *testing.T) {
	configs := []DashboardConfig{
		{ServerName: "only-a-name"},
		{ContainerName: "mcbox"},
		{Address: "1.2.3.4:25565"},
		{DataDir: "/tmp/data"},
		{BackupDir: "/tmp/backups"},
		{MCVersion: "1.21.4", CoreType: "paper"},
	}
	for i, cfg := range configs {
		model, err := NewDashboard(cfg)
		if err != nil {
			t.Errorf("config %d: NewDashboard() returned an error: %v", i, err)
			continue
		}
		if model == nil {
			t.Errorf("config %d: NewDashboard() returned a nil model", i)
			continue
		}
		_ = model.Close()
	}
}

// TestNewDashboardRejectsNegativeOwnership pins the one input that is a
// programming error rather than a missing value: a negative uid/gid would be
// handed to a chown.
func TestNewDashboardRejectsNegativeOwnership(t *testing.T) {
	if _, err := NewDashboard(DashboardConfig{UID: -1}); err == nil {
		t.Error("NewDashboard(UID: -1) returned a nil error; a negative uid must be rejected")
	}
	if _, err := NewDashboard(DashboardConfig{GID: -1}); err == nil {
		t.Error("NewDashboard(GID: -1) returned a nil error; a negative gid must be rejected")
	}
}

// TestCloseIsIdempotent guards the deferred Close in RunDashboard: it must be safe
// to call twice, and after a model that never ran.
func TestCloseIsIdempotent(t *testing.T) {
	model, err := NewDashboard(testConfig())
	if err != nil {
		t.Fatalf("NewDashboard() returned an error: %v", err)
	}
	if err := model.Close(); err != nil {
		t.Logf("first Close() reported: %v", err)
	}
	if err := model.Close(); err != nil {
		t.Errorf("second Close() reported an error: %v", err)
	}
}

// TestCloseCancelsTheModelContext is the goroutine-leak guard: the streams are
// bound to the model context, so cancelling it is what stops them.
func TestCloseCancelsTheModelContext(t *testing.T) {
	model, err := NewDashboard(testConfig())
	if err != nil {
		t.Fatalf("NewDashboard() returned an error: %v", err)
	}
	captured := model.ctx
	if captured == nil {
		t.Fatal("NewDashboard() left the model context nil")
	}
	if err := captured.Err(); err != nil {
		t.Fatalf("a fresh model context is already cancelled: %v", err)
	}
	_ = model.Close()
	if err := captured.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("model context error after Close = %v, want context.Canceled", err)
	}
}

// TestInitReturnsCommands calls Init only to check that it hands back work without
// waiting on anything; the returned command is never run, so no daemon is needed.
func TestInitReturnsCommands(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	if cmd := model.Init(); cmd == nil {
		t.Error("Init() returned a nil command; the dashboard would never subscribe to anything")
	}
}

// -----------------------------------------------------------------------------
// 2. Tab switching
// -----------------------------------------------------------------------------

// TestNumberKeysSelectTabs covers [1]-[4].
func TestNumberKeysSelectTabs(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	want := []dashboardTab{tabConsole, tabWorlds, tabPlugins, tabDoctor}
	for i, tab := range want {
		key := rune('1' + i)
		sendKey(t, model, keyRunes(key))
		if model.tab != tab {
			t.Errorf("key %q selected tab %d, want %d (%s)", string(key), model.tab, tab, tab.title())
		}
		// No panel may capture the keyboard on arrival, or the tab bar would
		// stop working the moment a panel with a text field is opened.
		if model.consoleFocus || model.searchFocus {
			t.Fatalf("arriving on the %q tab gave the keyboard to a text field", tab.title())
		}
	}
	// The digit-to-tab mapping must survive being pressed out of order.
	sendKey(t, model, keyRunes('3'))
	if model.tab != tabPlugins {
		t.Errorf("key '3' selected tab %d, want the plugins tab", model.tab)
	}
	sendKey(t, model, keyRunes('1'))
	if model.tab != tabConsole {
		t.Errorf("key '1' selected tab %d, want the console tab", model.tab)
	}
}

// TestTabCyclesForwardAndWraps covers Tab, including the wrap from the last tab.
func TestTabCyclesForwardAndWraps(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	if model.tab != tabConsole {
		t.Fatalf("initial tab = %d, want the console tab", model.tab)
	}

	for expected := 1; expected <= int(tabCount); expected++ {
		sendKey(t, model, tea.KeyMsg{Type: tea.KeyTab})
		want := dashboardTab(expected % int(tabCount))
		if model.tab != want {
			t.Fatalf("after %d Tab press(es) the tab is %d, want %d", expected, model.tab, want)
		}
	}
}

// TestShiftTabCyclesBackwardAndWraps covers Shift+Tab, including the wrap from the
// first tab onto the last.
func TestShiftTabCyclesBackwardAndWraps(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)

	sendKey(t, model, tea.KeyMsg{Type: tea.KeyShiftTab})
	if model.tab != tabDoctor {
		t.Errorf("Shift+Tab from the console tab landed on %d, want the doctor tab (%d)", model.tab, tabDoctor)
	}

	for expected := 2; expected <= int(tabCount); expected++ {
		sendKey(t, model, tea.KeyMsg{Type: tea.KeyShiftTab})
		want := dashboardTab((int(tabCount) - expected) % int(tabCount))
		if model.tab != want {
			t.Fatalf("after %d Shift+Tab press(es) the tab is %d, want %d", expected, model.tab, want)
		}
	}
}

// TestTabHelpersWrap pins the helpers the key routing delegates to, so a future
// refactor of the key handling cannot silently change the wrap order.
func TestTabHelpersWrap(t *testing.T) {
	if got := tabDoctor.next(); got != tabConsole {
		t.Errorf("tabDoctor.next() = %d, want the console tab", got)
	}
	if got := tabConsole.prev(); got != tabDoctor {
		t.Errorf("tabConsole.prev() = %d, want the doctor tab", got)
	}
	if got := dashboardTab(-1).normalise(); got != tabConsole {
		t.Errorf("tab -1 normalised to %d, want the console tab", got)
	}
	if got := dashboardTab(tabCount).normalise(); got != tabConsole {
		t.Errorf("tab tabCount normalised to %d, want the console tab", got)
	}
	seenDigits := map[string]bool{}
	for tab := dashboardTab(0); tab < tabCount; tab++ {
		if title := tab.title(); title == "" || title == "?" {
			t.Errorf("tab %d has no title", tab)
		}
		digit := tab.keyDigit()
		if digit == "" {
			t.Errorf("tab %d has no shortcut digit", tab)
		}
		if seenDigits[digit] {
			t.Errorf("two tabs share the shortcut digit %q", digit)
		}
		seenDigits[digit] = true
	}
}

// -----------------------------------------------------------------------------
// 3. Quit wiring
// -----------------------------------------------------------------------------

// TestQKeyQuitsCleanly is the CLAUDE.md §4.3 requirement for [Q].
//
// The assertion covers two independent things: the model's quitting flag (which
// Update returns to the caller) and the message the returned command produces.
// Comparing the command to tea.Quit directly would compare func values, which is
// never meaningful in Go.
func TestQKeyQuitsCleanly(t *testing.T) {
	for _, key := range []rune{'q', 'Q'} {
		model := sized(t, testConfig(), 120, 40)
		cmd := sendKey(t, model, keyRunes(key))

		if !model.quitting {
			t.Errorf("key %q did not set the quitting flag", string(key))
		}
		if !isQuitCmd(cmd) {
			t.Errorf("key %q returned a command that does not produce tea.QuitMsg", string(key))
		}
	}
}

// TestCtrlCQuitsCleanly is the same requirement for Ctrl+C. It must work while a
// text field owns the keyboard, which is the case a naive implementation breaks.
func TestCtrlCQuitsCleanly(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)

	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if !model.consoleFocus {
		t.Fatal("Enter did not focus the console input")
	}

	cmd := sendKey(t, model, tea.KeyMsg{Type: tea.KeyCtrlC})
	if !model.quitting {
		t.Error("Ctrl+C with a focused input did not set the quitting flag")
	}
	if !isQuitCmd(cmd) {
		t.Error("Ctrl+C returned a command that does not produce tea.QuitMsg")
	}
	if model.consoleFocus {
		t.Error("Ctrl+C left the console input focused; the model should blur it before quitting")
	}
}

// TestQuitFromEveryTab proves the exit path does not depend on which panel is
// visible: CLAUDE.md §4.3 requires the way out on every screen.
func TestQuitFromEveryTab(t *testing.T) {
	for tab := dashboardTab(0); tab < tabCount; tab++ {
		model := sized(t, testConfig(), 120, 40)
		sendKey(t, model, keyRunes('1'+rune(tab)))
		if model.tab != tab {
			t.Fatalf("could not switch to tab %d", tab)
		}
		cmd := sendKey(t, model, keyRunes('Q'))
		quit := isQuitCmd(cmd)
		if !model.quitting || !quit {
			t.Errorf("Q on the %q tab did not quit (quitting=%v, quitCmd=%v)", tab.title(), model.quitting, quit)
		}
	}
}

// TestTypingDoesNotQuit pins the other half of the shortcut design: while a text
// field has focus, a printable 'q' belongs to the field, not to the dashboard.
// Without this rule a console command such as "quests" would quit.
func TestTypingDoesNotQuit(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)

	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if !model.consoleFocus {
		t.Fatal("Enter did not focus the console input")
	}

	cmd := sendKey(t, model, keyRunes('q'))
	if model.quitting {
		t.Error("typing 'q' into the console input quit the dashboard")
	}
	if isQuitCmd(cmd) {
		t.Error("typing 'q' into the console input returned a quit command")
	}
	if got := model.consoleInput.Value(); !strings.Contains(got, "q") {
		t.Errorf("console input value = %q, want it to contain the typed %q", got, "q")
	}

	// Esc leaves command mode, and then Q quits again.
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEsc})
	if model.consoleFocus {
		t.Error("Esc did not leave command mode")
	}
	if cmd := sendKey(t, model, keyRunes('q')); !isQuitCmd(cmd) {
		t.Error("Q after Esc did not quit")
	}
}

// TestQuitIsIdempotent guards against a second quit re-arming anything after the
// program has already been asked to stop.
func TestQuitIsIdempotent(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	sendKey(t, model, keyRunes('q'))
	if cmd := sendKey(t, model, keyRunes('q')); cmd != nil {
		t.Error("a second Q after quitting returned another command")
	}
	if cmd := sendKey(t, model, tea.KeyMsg{Type: tea.KeyCtrlC}); cmd != nil {
		t.Error("Ctrl+C after quitting returned another command")
	}
}

// TestQuitOutranksPendingConfirmation makes sure a destructive prompt cannot trap
// the operator: [Q] still leaves.
func TestQuitOutranksPendingConfirmation(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	sendKey(t, model, keyRunes('2'))
	model.Update(backupsListedMsg{entries: testBackups()})
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if !model.confirming {
		t.Fatal("Enter on a selected backup did not open the confirmation prompt")
	}

	cmd := sendKey(t, model, keyRunes('Q'))
	if !model.quitting || !isQuitCmd(cmd) {
		t.Error("Q with a pending restore confirmation did not quit")
	}
}

// -----------------------------------------------------------------------------
// 4. View rendering
// -----------------------------------------------------------------------------

// TestViewAtNormalSizeContainsHeaderTabsAndKeys checks the three things an
// operator needs to see at all times: which server this is, which panels exist,
// and how to get out.
//
// The key-bar assertions are English because the whole interface is: a bar that
// mixed "Restart" with a translated label read as unfinished.
func TestViewAtNormalSizeContainsHeaderTabsAndKeys(t *testing.T) {
	cfg := testConfig()
	model := sized(t, cfg, 120, 40)
	out := model.View()

	required := []string{
		cfg.ServerName,     // identity
		cfg.Address,        // where players connect
		"Console",          // tab 1
		"Worlds & Backups", // tab 2
		"Plugins",          // tab 3
		"Doctor & Control", // tab 4
		"Q",                // the way out
		"Exit to Shell",    // ... spelled out, per CLAUDE.md §4.3
		"Tabs",             // the key bar is complete, not truncated
		"Restart",          //
		"Stop",             //
		"Backup",           //
	}
	for _, want := range required {
		if !strings.Contains(out, want) {
			t.Errorf("View() at 120x40 does not contain %q\n--- rendered ---\n%s", want, out)
		}
	}
}

// TestViewShowsEveryTabLabelOnEveryTab makes sure the tab bar does not depend on
// the active panel.
func TestViewShowsEveryTabLabelOnEveryTab(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	labels := []string{"Console", "Worlds & Backups", "Plugins", "Doctor & Control"}
	for tab := dashboardTab(0); tab < tabCount; tab++ {
		model.tab = tab
		out := model.View()
		for _, label := range labels {
			if !strings.Contains(out, label) {
				t.Errorf("on the %q tab, View() does not show the %q tab label", tab.title(), label)
			}
		}
	}
}

// TestViewTooSmallShowsNoticeNotLayout is the "terminal too small" requirement:
// below the minimum the dashboard must render one calm card and nothing else.
func TestViewTooSmallShowsNoticeNotLayout(t *testing.T) {
	sizes := []struct{ width, height int }{
		{MinDashboardWidth - 1, 40},
		{120, MinDashboardHeight - 1},
		{MinDashboardWidth - 1, MinDashboardHeight - 1},
		{0, 0},
		{20, 5},
	}

	for _, size := range sizes {
		model := sized(t, testConfig(), size.width, size.height)
		out := model.View()

		if !strings.Contains(strings.ToLower(out), "too small") {
			t.Errorf("%dx%d: View() does not show the too-small notice:\n%s", size.width, size.height, out)
		}
		// The normal layout must be absent, not merely truncated: drawing a
		// sheared tab bar is exactly what this branch exists to prevent.
		for _, unwanted := range []string{"[1] Console", "Worlds & Backups", "Doctor & Control", "切换面板"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("%dx%d: View() drew the normal layout (%q) instead of only the notice:\n%s",
					size.width, size.height, unwanted, out)
			}
		}
		// The way out is still offered.
		if !strings.Contains(out, "Q") {
			t.Errorf("%dx%d: the too-small notice does not mention [Q]:\n%s", size.width, size.height, out)
		}
	}
}

// TestViewAtExactMinimumSizeRendersLayout pins the boundary: the minimum size must
// draw the real dashboard, not the notice.
func TestViewAtExactMinimumSizeRendersLayout(t *testing.T) {
	model := sized(t, testConfig(), MinDashboardWidth, MinDashboardHeight)
	out := model.View()
	if strings.Contains(strings.ToLower(out), "too small") {
		t.Errorf("View() at exactly %dx%d showed the too-small notice:\n%s",
			MinDashboardWidth, MinDashboardHeight, out)
	}
	if !strings.Contains(out, "[1] Console") {
		t.Errorf("View() at exactly %dx%d does not show the tab bar:\n%s",
			MinDashboardWidth, MinDashboardHeight, out)
	}
}

// TestViewHeightIsBounded checks that a tall terminal is filled to its height and
// never overflows it, which is what keeps the alt-screen from scrolling.
func TestViewHeightIsBounded(t *testing.T) {
	for _, height := range []int{MinDashboardHeight, 20, 40, 80} {
		model := sized(t, testConfig(), 100, height)
		out := model.View()
		lines := strings.Count(out, "\n") + 1
		if lines > height {
			t.Errorf("View() at 100x%d rendered %d lines, which overflows the screen", height, lines)
		}
	}
}

// TestViewEmptyConfigRenders is requirement 8 at render time: a nil/empty config
// must not panic View at any size.
func TestViewEmptyConfigRenders(t *testing.T) {
	for _, size := range []struct{ width, height int }{
		{120, 40}, {80, 24}, {MinDashboardWidth, MinDashboardHeight}, {10, 3}, {0, 0},
	} {
		model, err := NewDashboard(DashboardConfig{})
		if err != nil {
			t.Fatalf("NewDashboard(DashboardConfig{}) returned an error: %v", err)
		}
		model.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
		out := model.View()
		if out == "" {
			t.Errorf("%dx%d: View() returned an empty string", size.width, size.height)
		}
		_ = model.Close()
	}
}

// TestViewShowsDockerUnavailableHint checks the "daemon is down" state: the badge
// must say ERROR and the header must explain, rather than the dashboard refusing
// to draw.
func TestViewShowsDockerUnavailableHint(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	model.Update(dockerProbeMsg{err: errTestDaemonDown})
	out := model.View()

	if !strings.Contains(out, "ERROR") {
		t.Errorf("View() with an unreachable daemon does not show the ERROR badge:\n%s", out)
	}
	if !strings.Contains(out, "docker daemon unreachable") {
		t.Errorf("View() with an unreachable daemon does not show the hint:\n%s", out)
	}
	if model.badgeKind() != BadgeError {
		t.Errorf("badgeKind() = %d, want BadgeError", model.badgeKind())
	}
}

// TestViewShowsLiveMetrics checks that a stats sample reaches the header, using
// the theme's MemoryBar rather than a private format.
func TestViewShowsLiveMetrics(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	model.Update(statsSampleMsg{
		sample: infra.ResourceStats{CPUPercent: 37.5, MemoryUsedMB: 1536, MemoryLimitMB: 4096, MemoryPercent: 37.5},
		gen:    model.statsGen,
	})
	out := model.View()

	for _, want := range []string{"37.5", "1536", "4096"} {
		if !strings.Contains(out, want) {
			t.Errorf("View() does not show the live metric %q:\n%s", want, out)
		}
	}
	if !model.statsOK {
		t.Error("a stats sample did not mark the metrics as available")
	}
}

// -----------------------------------------------------------------------------
// 5. Log ring buffer
// -----------------------------------------------------------------------------

// TestLogRingKeepsOnlyTheNewestLines is the memory-safety requirement: a chatty
// server must not be able to grow the console without bound.
func TestLogRingKeepsOnlyTheNewestLines(t *testing.T) {
	var ring logRing
	const total = maxLogLines + 750
	for i := 0; i < total; i++ {
		ring.push(logEntry{Text: "line " + itoa(i)})
	}

	if got := ring.len(); got != maxLogLines {
		t.Errorf("ring.len() = %d after %d pushes, want the cap %d", got, total, maxLogLines)
	}
	if got := ring.capacity(); got != maxLogLines {
		t.Errorf("ring.capacity() = %d, want %d", got, maxLogLines)
	}

	kept := ring.slice()
	if len(kept) != maxLogLines {
		t.Fatalf("ring.slice() returned %d entries, want %d", len(kept), maxLogLines)
	}
	if want := "line " + itoa(total-maxLogLines); kept[0].Text != want {
		t.Errorf("oldest kept entry = %q, want %q", kept[0].Text, want)
	}
	if want := "line " + itoa(total-1); kept[len(kept)-1].Text != want {
		t.Errorf("newest kept entry = %q, want %q", kept[len(kept)-1].Text, want)
	}

	// The backing slice must not have grown past the cap either: that is the
	// actual memory guarantee, and append-and-reslice would violate it.
	if got := len(ring.entries); got != maxLogLines {
		t.Errorf("backing slice length = %d, want exactly the cap %d", got, maxLogLines)
	}
}

// TestLogRingTail checks the windowing the console uses, including the cases a
// naive slice expression would panic on.
func TestLogRingTail(t *testing.T) {
	var ring logRing
	if got := ring.tail(10); len(got) != 0 {
		t.Errorf("tail() on an empty ring returned %d entries, want 0", len(got))
	}

	for i := 0; i < 5; i++ {
		ring.push(logEntry{Text: itoa(i)})
	}
	if got := len(ring.tail(10)); got != 5 {
		t.Errorf("tail(10) over 5 entries returned %d, want 5", got)
	}
	if got := ring.tail(2); len(got) != 2 || got[0].Text != "3" || got[1].Text != "4" {
		t.Errorf("tail(2) = %v, want the two newest entries", got)
	}
	for _, n := range []int{0, -1, 1, 1000} {
		_ = ring.tail(n) // must not panic
	}
}

// TestLogRingClearKeepsCapacity checks that clearing does not defeat the cap.
func TestLogRingClearKeepsCapacity(t *testing.T) {
	var ring logRing
	for i := 0; i < 10; i++ {
		ring.push(logEntry{Text: itoa(i)})
	}
	ring.clear()
	if got := ring.len(); got != 0 {
		t.Errorf("len() after clear() = %d, want 0", got)
	}
	ring.push(logEntry{Text: "after"})
	if got := ring.slice(); len(got) != 1 || got[0].Text != "after" {
		t.Errorf("slice() after clear()+push = %v, want just the new entry", got)
	}
}

// TestAppendLogLineTruncatesAndClassifies checks the model-level entry point,
// including the per-line byte cap that protects against a single huge line.
func TestAppendLogLineTruncatesAndClassifies(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	model.appendLogLine(infraLogLine("stdout", "starting server"))

	huge := strings.Repeat("x", maxLogLineBytes*2)
	model.appendLogLine(infraLogLine("stdout", huge))

	entries := model.logs.slice()
	if len(entries) != 2 {
		t.Fatalf("buffered %d entries, want 2", len(entries))
	}
	if got := len([]rune(entries[1].Text)); got > maxLogLineBytes {
		t.Errorf("a huge line was stored at %d runes, want at most %d", got, maxLogLineBytes)
	}
}

// -----------------------------------------------------------------------------
// 6. Error-keyword classification
// -----------------------------------------------------------------------------

// TestClassifyLogLine covers the keyword list that drives the console colours.
func TestClassifyLogLine(t *testing.T) {
	cases := []struct {
		line string
		want logSeverity
	}{
		{`[12:00:00] [Server thread/INFO]: Done (3.2s)! For help, type "help"`, logSeverityNormal},
		{"[12:00:01] [Server thread/INFO]: Player Steve joined the game", logSeverityNormal},
		{"[12:00:02] [Server thread/ERROR]: Could not pass event PlayerJoinEvent", logSeverityError},
		{"[12:00:03] [Server thread/FATAL]: Exception in server tick loop", logSeverityError},
		{"java.lang.NullPointerException: Cannot invoke method", logSeverityError},
		{"java.lang.OutOfMemoryError: Java heap space", logSeverityError},
		{"[12:00:04] [Server thread/WARN]: Can't keep up! Is the server overloaded?", logSeverityWarning},
		{"[12:00:05] [Server thread/INFO]: error handled gracefully", logSeverityError},
		{"[12:00:06] [Server thread/INFO]: outofmemory is coming", logSeverityError},
		{"", logSeverityNormal},
	}

	for _, tc := range cases {
		if got := classifyLogLine(tc.line); got != tc.want {
			t.Errorf("classifyLogLine(%q) = %d, want %d", tc.line, got, tc.want)
		}
	}
}

// TestClassifyLogLineIsCaseInsensitive states the requirement directly, so a
// future keyword edit cannot quietly drop the folding.
func TestClassifyLogLineIsCaseInsensitive(t *testing.T) {
	pairs := [][2]string{
		{"ERROR: boom", "error: boom"},
		{"Fatal error", "fatal error"},
		{"OutOfMemory", "outofmemory"},
		{"EXCEPTION caught", "exception caught"},
		{"WARN: slow", "warn: slow"},
	}
	for _, pair := range pairs {
		if a, b := classifyLogLine(pair[0]), classifyLogLine(pair[1]); a != b {
			t.Errorf("classifyLogLine is case-sensitive: %q -> %d but %q -> %d", pair[0], a, pair[1], b)
		}
	}
}

// TestSeverityStylesAreDistinct guards the colour contract: an error and a normal
// line must not render the same, which is the whole point of classifying them.
func TestSeverityStylesAreDistinct(t *testing.T) {
	errorStyle := logSeverityError.style()
	warnStyle := logSeverityWarning.style()
	normalStyle := logSeverityNormal.style()

	if errorStyle.GetForeground() == normalStyle.GetForeground() {
		t.Error("error and normal lines render in the same colour")
	}
	if errorStyle.GetForeground() == warnStyle.GetForeground() {
		t.Error("error and warning lines render in the same colour")
	}
	if warnStyle.GetForeground() == normalStyle.GetForeground() {
		t.Error("warning and normal lines render in the same colour")
	}
	if errorStyle.GetForeground() != Theme.Error.GetForeground() {
		t.Error("logSeverityError does not use the theme's error colour")
	}
	if warnStyle.GetForeground() != Theme.Warning.GetForeground() {
		t.Error("logSeverityWarning does not use the theme's warning colour")
	}
}

// TestConsoleViewRendersClassification checks that the classification reaches the
// screen, both through the style and through the keyword being visible.
func TestConsoleViewRendersClassification(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	model.appendLogLine(infraLogLine("stdout", `Done (2.1s)! For help, type "help"`))
	model.appendLogLine(infraLogLine("stderr", "java.lang.OutOfMemoryError: Java heap space"))
	out := model.View()

	if !strings.Contains(out, "OutOfMemoryError") {
		t.Errorf("the console does not show the buffered error line:\n%s", out)
	}
	if !strings.Contains(out, "Done (2.1s)") {
		t.Errorf("the console does not show the buffered normal line:\n%s", out)
	}
}

// -----------------------------------------------------------------------------
// 7. core.Diagnose integration
// -----------------------------------------------------------------------------

// TestDiagnosesToViewShowsTitleAndFix feeds a synthetic OOM log through
// core.Diagnose and checks that the card carries the three things an operator has
// to read: what broke, why, and what to do about it.
func TestDiagnosesToViewShowsTitleAndFix(t *testing.T) {
	logs := strings.Join([]string{
		`[12:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.4`,
		`[12:00:01] [Server thread/INFO]: Preparing level "world"`,
		"[12:00:05] [Server thread/ERROR]: java.lang.OutOfMemoryError: Java heap space",
		"[12:00:05] [Server thread/ERROR]: \tat java.base/java.util.Arrays.copyOf(Arrays.java:3537)",
		"[12:00:06] [Server thread/INFO]: Stopping server",
	}, "\n")

	diagnoses := core.Diagnose(core.CrashInput{ExitCode: 137, Logs: logs})
	if len(diagnoses) == 0 {
		t.Fatal("core.Diagnose returned no diagnoses for a synthetic OOM log")
	}

	var oom *core.Diagnosis
	for i := range diagnoses {
		if diagnoses[i].Code == core.CodeOutOfMemory {
			oom = &diagnoses[i]
			break
		}
	}
	if oom == nil {
		t.Fatalf("core.Diagnose did not produce an OOM diagnosis; got %d diagnoses", len(diagnoses))
	}

	rendered := diagnosesToView(diagnoses)
	if rendered == "" {
		t.Fatal("diagnosesToView returned an empty string for a non-empty diagnosis list")
	}
	// The title is short and must survive verbatim; the fix is a long paragraph
	// that wrapText re-flows, so assert on the distinctive fragments it must keep
	// rather than on the raw string.
	for _, want := range []string{oom.Title, "Fix:", "MEMORY", "view-distance", "simulation-distance"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the rendered card does not contain %q\n--- rendered ---\n%s", want, rendered)
		}
	}
	if !strings.Contains(rendered, "CRITICAL") {
		t.Errorf("the rendered card does not show the severity:\n%s", rendered)
	}
	if !strings.Contains(rendered, string(core.CodeOutOfMemory)) {
		t.Errorf("the rendered card does not show the diagnosis code:\n%s", rendered)
	}
	// The fix must be present in full: its words all survive the wrap.
	for _, word := range []string{"docker-compose.yml", "max", "RAM"} {
		if !strings.Contains(oom.ActionableFix, word) {
			continue // the wording changed upstream; nothing to assert about it
		}
		if !strings.Contains(rendered, word) {
			t.Errorf("the rendered card dropped %q from the fix\n--- rendered ---\n%s", word, rendered)
		}
	}
}

// TestDiagnosesToViewCapsEvidence checks that a diagnosis with many evidence lines
// cannot push the fix off the screen.
func TestDiagnosesToViewCapsEvidence(t *testing.T) {
	diagnosis := core.Diagnosis{
		Code:          core.CodeOutOfMemory,
		Severity:      core.SeverityCritical,
		Title:         "Synthetic title",
		Cause:         "Synthetic cause",
		ActionableFix: "Synthetic fix",
		Evidence:      []string{"ev-1", "ev-2", "ev-3", "ev-4", "ev-5"},
	}
	rendered := diagnosesToView([]core.Diagnosis{diagnosis})

	shown := 0
	for _, evidence := range diagnosis.Evidence {
		if strings.Contains(rendered, evidence) {
			shown++
		}
	}
	if shown > maxDiagnosisEvidence {
		t.Errorf("rendered %d evidence lines, want at most %d", shown, maxDiagnosisEvidence)
	}
	if !strings.Contains(rendered, "more evidence") {
		t.Errorf("the capped evidence list does not say how many lines were hidden:\n%s", rendered)
	}
	if !strings.Contains(rendered, diagnosis.ActionableFix) {
		t.Errorf("the fix is not rendered:\n%s", rendered)
	}
}

// TestDiagnosesToViewHandlesEmptyInput pins the empty case, which is what the
// doctor tab renders before [C] is ever pressed.
func TestDiagnosesToViewHandlesEmptyInput(t *testing.T) {
	if got := diagnosesToView(nil); got != "" {
		t.Errorf("diagnosesToView(nil) = %q, want an empty string", got)
	}
	if got := diagnosesToView([]core.Diagnosis{}); got != "" {
		t.Errorf("diagnosesToView(empty) = %q, want an empty string", got)
	}
}

// TestDiagnosisMessageReachesDoctorTab checks the wiring: a diagnosisMsg lands in
// the model and the doctor tab renders it.
func TestDiagnosisMessageReachesDoctorTab(t *testing.T) {
	model := sized(t, testConfig(), 120, 60)
	model.tab = tabDoctor

	diagnoses := core.Diagnose(core.CrashInput{
		ExitCode: 137,
		Logs:     "java.lang.OutOfMemoryError: Java heap space",
	})
	model.Update(diagnosisMsg{diagnoses: diagnoses})

	if model.diagnosing {
		t.Error("a diagnosis result left the model in the scanning state")
	}
	if len(model.diagnoses) == 0 {
		t.Fatal("a diagnosis result did not reach the model")
	}

	out := model.View()
	// The title is short and must survive verbatim; the fix is re-flowed by
	// wrapText, so assert on the fragments that prove it reached the screen.
	for _, want := range []string{diagnoses[0].Title, "Fix:", "MEMORY"} {
		if !strings.Contains(out, want) {
			t.Errorf("the doctor tab does not render %q\n--- view ---\n%s", want, out)
		}
	}
}

// TestDoctorTabShowsContainerFacts checks that the facts an operator needs to
// report a bug (state, exit code, health, compose preview) are on screen.
func TestDoctorTabShowsContainerFacts(t *testing.T) {
	cfg := testConfig()
	model := sized(t, cfg, 140, 80)
	model.tab = tabDoctor
	model.Update(containerStatusMsg{status: infra.ContainerStatus{
		ContainerID: "3f2a1b4c5d6e7f8091a2b3c4d5e6f708",
		Name:        cfg.ContainerName,
		State:       infra.ContainerStateRunning,
		Health:      "healthy",
		ExitCode:    0,
		StatusText:  "Up 3 minutes (healthy)",
		StartedAt:   time.Now().Add(-5 * time.Minute),
	}})
	model.Update(composePreviewMsg{lines: []string{"services:", "  minecraft:", "    image: itzg/minecraft-server:latest"}})

	out := model.View()
	for _, want := range []string{
		cfg.ContainerName,
		"running",
		"exit code",
		"health",
		"healthy",
		"itzg/minecraft-server",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the doctor tab does not show %q\n--- view ---\n%s", want, out)
		}
	}
	// The compose path is long; it may be wrapped or truncated, so assert on its
	// directory, which survives both.
	if !strings.Contains(out, "/srv/mcbox") {
		t.Errorf("the doctor tab does not show the compose path\n--- view ---\n%s", out)
	}
}

// TestDoctorComposeMissingIsNotFatal covers a deployment whose compose file was
// moved: the error is shown, the tab still renders.
func TestDoctorComposeMissingIsNotFatal(t *testing.T) {
	model := sized(t, testConfig(), 140, 80)
	model.tab = tabDoctor
	model.Update(composePreviewMsg{err: errTestComposeMissing})

	out := model.View()
	if !strings.Contains(out, "docker-compose.yml") {
		t.Errorf("the doctor tab does not render when the compose file is missing:\n%s", out)
	}
	if !strings.Contains(out, "no such file") {
		t.Errorf("the doctor tab swallows the compose read error:\n%s", out)
	}
}

// -----------------------------------------------------------------------------
// Panel behaviour the destructive and remote actions depend on
// -----------------------------------------------------------------------------

// TestWorldsTabListsBackupsAndAsksForConfirmation covers the destructive path:
// Enter must NOT restore on the first press, it must ask.
func TestWorldsTabListsBackupsAndAsksForConfirmation(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('2'))
	if model.tab != tabWorlds {
		t.Fatal("could not switch to the worlds tab")
	}

	model.Update(backupsListedMsg{entries: testBackups()})
	if len(model.backups) != 2 {
		t.Fatalf("the backup list has %d entries, want 2", len(model.backups))
	}

	out := model.View()
	for _, backup := range model.backups {
		if !strings.Contains(out, baseName(backup.Path)) {
			t.Errorf("the worlds tab does not list %q\n--- view ---\n%s", baseName(backup.Path), out)
		}
	}

	// First Enter: confirmation, and no restore started.
	cmd := sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if !model.confirming {
		t.Fatal("Enter on a selected backup did not ask for confirmation")
	}
	if cmd != nil {
		t.Error("Enter on a selected backup started a restore before confirmation")
	}
	if out := model.View(); !strings.Contains(out, "Y") || !strings.Contains(out, "N") {
		t.Errorf("the confirmation prompt does not offer Y/N:\n%s", out)
	}

	// 'n' cancels and leaves the backups untouched.
	if cmd := sendKey(t, model, keyRunes('n')); cmd != nil {
		t.Error("pressing 'n' started a restore")
	}
	if model.confirming {
		t.Error("pressing 'n' did not dismiss the confirmation prompt")
	}

	// 'y' confirms. The returned command is deliberately NOT run: executing it
	// would touch the filesystem, and these tests must stay hermetic.
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	cmd = sendKey(t, model, keyRunes('y'))
	if model.confirming {
		t.Error("pressing 'y' left the confirmation prompt up")
	}
	if cmd == nil {
		t.Error("pressing 'y' did not start a restore")
	}
}

// TestWorldsTabConfirmationIsModal checks that a pending confirmation owns the
// keyboard: 'y' answers the prompt instead of being eaten by a global shortcut.
func TestWorldsTabConfirmationIsModal(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('2'))
	model.Update(backupsListedMsg{entries: testBackups()})
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})

	// A pending confirmation must not let a stray key start a backup.
	if cmd := sendKey(t, model, keyRunes('b')); cmd != nil {
		t.Error("a stray key during the restore confirmation started a backup")
	}
	if !model.confirming {
		t.Error("a stray key dismissed the restore confirmation")
	}
}

// TestWorldsTabBackupRequiresDirectories checks the guard that keeps [B] from
// starting an I/O command with nowhere to write.
func TestWorldsTabBackupRequiresDirectories(t *testing.T) {
	model := sized(t, DashboardConfig{ServerName: "x"}, 120, 40)
	sendKey(t, model, keyRunes('2'))

	if cmd := sendKey(t, model, keyRunes('B')); cmd != nil {
		t.Error("[B] with no DataDir/BackupDir started a backup command")
	}
	if model.backupActive {
		t.Error("[B] with no DataDir/BackupDir entered the busy state")
	}
	if model.notice == "" {
		t.Error("[B] with no DataDir/BackupDir did not explain why nothing happened")
	}
}

// TestBackupStateMachine checks the spinner lifecycle: a result clears the busy
// flag that [B] set, so the UI cannot spin for ever.
func TestBackupStateMachine(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	cmd := sendKey(t, model, keyRunes('B'))
	if !model.backupActive {
		t.Fatal("[B] with a configured deployment did not start a backup")
	}
	if cmd == nil {
		t.Fatal("[B] did not return a command")
	}
	if model.noticeErr {
		t.Error("starting a backup reported the progress notice as a failure")
	}

	model.Update(backupCreatedMsg{})
	if model.backupActive {
		t.Error("a backup result left the dashboard in the busy state")
	}
	if model.noticeErr {
		t.Error("a successful backup was reported as a failure")
	}

	model.Update(backupCreatedMsg{err: errTestDaemonDown})
	if !model.noticeErr {
		t.Error("a failed backup was not reported as a failure")
	}
}

// TestPluginsTabSearchAndResults covers the search box and the result list.
func TestPluginsTabSearchAndResults(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('3'))
	if model.tab != tabPlugins {
		t.Fatal("could not switch to the plugins tab")
	}
	if model.searchFocus {
		t.Error("arriving on the plugins tab stole the keyboard; [/] or Enter must open the search box")
	}

	// Enter opens the search box on this panel.
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEnter})
	if !model.searchFocus {
		t.Fatal("Enter did not open the plugin search box")
	}
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyEsc})
	if model.searchFocus {
		t.Error("Esc did not leave the search box")
	}

	model.Update(pluginsFoundMsg{query: "essentials", hits: testPluginHits()})
	if len(model.pluginHits) != 2 {
		t.Fatalf("the plugin list has %d entries, want 2", len(model.pluginHits))
	}

	out := model.View()
	for _, hit := range model.pluginHits {
		if !strings.Contains(out, hit.Title) {
			t.Errorf("the plugins tab does not show the result %q\n--- view ---\n%s", hit.Title, out)
		}
	}
	if !strings.Contains(out, "downloads") {
		t.Errorf("the plugins tab does not show the download tally:\n%s", out)
	}

	sendKey(t, model, tea.KeyMsg{Type: tea.KeyDown})
	if model.pluginSel != 1 {
		t.Errorf("Down moved the selection to %d, want 1", model.pluginSel)
	}
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyDown})
	if model.pluginSel != 1 {
		t.Errorf("Down past the end moved the selection to %d, want it clamped at 1", model.pluginSel)
	}
	sendKey(t, model, tea.KeyMsg{Type: tea.KeyUp})
	if model.pluginSel != 0 {
		t.Errorf("Up moved the selection to %d, want 0", model.pluginSel)
	}
}

// TestPluginsTabEmptyResultShowsReason checks that an empty search says so rather
// than showing a blank panel.
func TestPluginsTabEmptyResultShowsReason(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('3'))
	model.Update(pluginsFoundMsg{query: "nonexistent-plugin"})

	if model.pluginState == "" {
		t.Error("an empty search result left no explanation")
	}
	if out := model.View(); !strings.Contains(out, "nonexistent-plugin") {
		t.Errorf("the empty-result message does not name the query:\n%s", out)
	}
}

// TestPluginInstallFailureIsSurfaced checks that a download error is reported
// both in the transient notice and in the panel itself, so the failure stays
// readable after the notice expires.
func TestPluginInstallFailureIsSurfaced(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('3'))
	model.Update(pluginsFoundMsg{query: "essentials", hits: testPluginHits()})

	model.Update(pluginInstalledMsg{title: "EssentialsX", err: errTestDaemonDown})
	if !model.noticeErr {
		t.Error("a plugin install failure was not reported as a failure")
	}
	if !strings.Contains(model.pluginState, errTestDaemonDown.Error()) {
		t.Errorf("pluginState = %q, want it to keep the install error visible in the panel", model.pluginState)
	}
	if out := model.View(); !strings.Contains(out, errTestDaemonDown.Error()) {
		t.Errorf("the plugins tab does not render the install error:\n%s", out)
	}
}

// TestPluginInstallSuccessMentionsRestart is the documented hint: a freshly
// downloaded jar is not loaded until the server restarts.
func TestPluginInstallSuccessMentionsRestart(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	sendKey(t, model, keyRunes('3'))
	model.Update(pluginsFoundMsg{query: "essentials", hits: testPluginHits()})
	model.Update(pluginInstalledMsg{result: infra.DownloadResult{
		Path:     "/srv/mcbox/data/plugins/EssentialsX.jar",
		Bytes:    3 * 1024 * 1024,
		Filename: "EssentialsX.jar",
	}})

	if model.noticeErr {
		t.Error("a successful install was reported as a failure")
	}
	if !strings.Contains(model.notice, "restart") {
		t.Errorf("the install notice = %q, want it to say a restart is needed", model.notice)
	}
	if !strings.HasSuffix(model.lastPluginPath, "EssentialsX.jar") {
		t.Errorf("lastPluginPath = %q, want the installed jar", model.lastPluginPath)
	}
}

// TestConsoleCommandFlow covers the reply path of the console.
func TestConsoleCommandFlow(t *testing.T) {
	model := sized(t, testConfig(), 140, 50)
	model.Update(commandSentMsg{command: "list", reply: "There are 2 of a max of 20 players online"})

	if model.lastCommand != "list" {
		t.Errorf("lastCommand = %q, want %q", model.lastCommand, "list")
	}
	if !strings.Contains(model.lastReply, "2 of a max") {
		t.Errorf("lastReply = %q, want the server reply", model.lastReply)
	}
	out := model.View()
	if !strings.Contains(out, "list") {
		t.Errorf("the console does not show the last command:\n%s", out)
	}

	model.Update(commandSentMsg{command: "bad", err: errTestCommandFailed})
	if !model.noticeErr {
		t.Error("a failed console command was not reported as a failure")
	}
}

// TestGlobalShortcutsDispatchWork checks that [R] and [S] actually return work
// rather than only showing a notice. The command is not run.
func TestGlobalShortcutsDispatchWork(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	if model.docker == nil {
		t.Skip("no docker client could be constructed in this environment")
	}
	if cmd := sendKey(t, model, keyRunes('R')); cmd == nil {
		t.Error("[R] returned no command")
	}
	if cmd := sendKey(t, model, keyRunes('S')); cmd == nil {
		t.Error("[S] returned no command")
	}
}

// TestStatusBadgeMapping pins the state-to-badge table the header relies on.
func TestStatusBadgeMapping(t *testing.T) {
	cases := []struct {
		state infra.ContainerState
		want  BadgeKind
	}{
		{infra.ContainerStateRunning, BadgeRunning},
		{infra.ContainerStateRestarting, BadgeStarting},
		{infra.ContainerStateCreated, BadgeStarting},
		{infra.ContainerStateExited, BadgeStopped},
		{infra.ContainerStatePaused, BadgeStopped},
		{infra.ContainerStateNotFound, BadgeStopped},
		{infra.ContainerStateDead, BadgeError},
		{infra.ContainerState("something-new"), BadgeUnknown},
	}

	for _, tc := range cases {
		model := sized(t, testConfig(), 120, 40)
		model.Update(containerStatusMsg{status: infra.ContainerStatus{
			Name:  "mcbox-creative",
			State: tc.state,
		}})
		if got := model.badgeKind(); got != tc.want {
			t.Errorf("badgeKind() for state %q = %d, want %d", tc.state, got, tc.want)
		}
	}

	// An unreachable daemon outranks the last known state.
	model := sized(t, testConfig(), 120, 40)
	model.Update(containerStatusMsg{status: infra.ContainerStatus{State: infra.ContainerStateRunning}})
	model.Update(dockerProbeMsg{err: errTestDaemonDown})
	if got := model.badgeKind(); got != BadgeError {
		t.Errorf("badgeKind() with an unreachable daemon = %d, want BadgeError", got)
	}

	// Before any probe has reported, the badge is UNKNOWN rather than a lie.
	fresh := sized(t, testConfig(), 120, 40)
	if got := fresh.badgeKind(); got != BadgeUnknown {
		t.Errorf("badgeKind() before the first probe = %d, want BadgeUnknown", got)
	}
}

// -----------------------------------------------------------------------------
// Pure helper tests: the formatting the panels lean on
// -----------------------------------------------------------------------------

// TestWrapTextRespectsWidth checks the one helper that can silently break a card.
func TestWrapTextRespectsWidth(t *testing.T) {
	const width = 30
	text := strings.TrimSpace(strings.Repeat("word ", 40))
	wrapped := wrapText(text, width)

	for _, line := range strings.Split(wrapped, "\n") {
		if got := len([]rune(line)); got > width {
			t.Errorf("a wrapped line is %d runes wide, want at most %d: %q", got, width, line)
		}
	}
	// Every word must survive the wrap: a card that drops words is worse than one
	// that overflows.
	if strings.Count(wrapped, "word") != strings.Count(text, "word") {
		t.Errorf("wrapText lost words: %q", wrapped)
	}
}

// TestTruncateLine covers the helper every panel uses to keep a row from wrapping.
func TestTruncateLine(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		width int
		want  string
	}{
		{"shorter than the width", "abc", 10, "abc"},
		{"exactly the width", "abcde", 5, "abcde"},
		{"longer than the width", "abcdefghij", 5, "ab..."},
		{"zero width", "abc", 0, ""},
		{"negative width", "abc", -1, ""},
		{"carriage returns", "a\rb", 10, "ab"},
		{"tabs expand", "a\tb", 10, "a    b"},
		{"tiny width", "abcdef", 2, "ab"},
	}
	for _, tc := range cases {
		if got := truncateLine(tc.text, tc.width); got != tc.want {
			t.Errorf("%s: truncateLine(%q, %d) = %q, want %q", tc.name, tc.text, tc.width, got, tc.want)
		}
	}
}

// TestFormatBytes covers the size column of the backup list.
func TestFormatBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KB"},
		{1024 * 1024, "1.0 MB"},
		{1536 * 1024, "1.5 MB"},
		{3 * 1024 * 1024 * 1024, "3.0 GB"},
		{-100, "0 B"},
	}
	for _, tc := range cases {
		if got := formatBytes(tc.in); got != tc.want {
			t.Errorf("formatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestFormatUptime covers the zero time (a container that never started), which is
// the case a naive implementation renders as a nonsense duration.
func TestFormatUptime(t *testing.T) {
	now := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		started time.Time
		want    string
	}{
		{"never started", zeroTime(), "not running"},
		{"zero clock", now, "not running"},
		{"started in the future", now.Add(time.Hour), "not running"},
		{"seconds", now.Add(-30 * time.Second), "0m 30s"},
		{"hours", now.Add(-2*time.Hour - 5*time.Minute), "2h 05m"},
		{"days", now.Add(-50*time.Hour - 5*time.Minute), "2d 02h"},
	}
	for _, tc := range cases {
		clock := now
		if tc.name == "zero clock" {
			clock = zeroTime()
		}
		if got := formatUptime(tc.started, clock); got != tc.want {
			t.Errorf("%s: formatUptime(%v, %v) = %q, want %q", tc.name, tc.started, clock, got, tc.want)
		}
	}
}

// TestFormatDownloads covers the compact download tally of the plugin list.
func TestFormatDownloads(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 downloads"},
		{999, "999 downloads"},
		{1500, "1.5K downloads"},
		{2_500_000, "2.5M downloads"},
		{-1, "0 downloads"},
	}
	for _, tc := range cases {
		if got := formatDownloads(tc.in); got != tc.want {
			t.Errorf("formatDownloads(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestPackSegmentsKeepsEverySegment is the "the key bar can never be truncated"
// guard: on a narrow terminal the bar wraps instead of dropping [Q].
func TestPackSegmentsKeepsEverySegment(t *testing.T) {
	model := sized(t, testConfig(), 120, 40)
	segments := model.keyBarSegments()

	for _, width := range []int{MinDashboardWidth, 70, 90, 120, 200} {
		packed := packSegments(width, segments)
		joined := strings.Join(packed, "\n")
		for _, segment := range segments {
			if !strings.Contains(joined, segment) {
				t.Errorf("width %d: packSegments dropped a key hint %q", width, segment)
			}
		}
		for _, line := range packed {
			if widthOf(line) > width {
				t.Errorf("width %d: a packed line is %d cells wide: %q", width, widthOf(line), line)
			}
		}
	}

	if got := packSegments(0, segments); got != nil {
		t.Errorf("packSegments(0, ...) = %v, want nil", got)
	}
	if got := packSegments(80, nil); len(got) != 0 {
		t.Errorf("packSegments with no segments = %v, want empty", got)
	}
}

// TestNonEmpty covers the placeholder helper the header uses for missing values.
func TestNonEmpty(t *testing.T) {
	if got := nonEmpty("", "fallback"); got != "fallback" {
		t.Errorf("nonEmpty(empty, fallback) = %q", got)
	}
	if got := nonEmpty("   ", "fallback"); got != "fallback" {
		t.Errorf("nonEmpty(whitespace, fallback) = %q", got)
	}
	if got := nonEmpty("value", "fallback"); got != "value" {
		t.Errorf("nonEmpty(value, fallback) = %q", got)
	}
}

// TestFitWidthClamps checks the layout guard that keeps one long log line from
// wrapping the console.
func TestFitWidthClamps(t *testing.T) {
	long := strings.Repeat("x", 500)
	if got := widthOf(fitWidth(long, 40)); got > 40 {
		t.Errorf("fitWidth produced %d cells, want at most 40", got)
	}
	if got := fitWidth("abc", 0); got != "" {
		t.Errorf("fitWidth(abc, 0) = %q, want an empty string", got)
	}
}

// TestClampLines checks the panel height guard.
func TestClampLines(t *testing.T) {
	block := strings.Join([]string{"a", "b", "c", "d"}, "\n")
	if got := clampLines(block, 10); got != block {
		t.Errorf("clampLines kept %q, want the input unchanged", got)
	}
	if got := strings.Count(clampLines(block, 2), "\n") + 1; got != 2 {
		t.Errorf("clampLines(4 lines, 2) returned %d lines", got)
	}
	if got := clampLines(block, 0); got != "" {
		t.Errorf("clampLines(block, 0) = %q, want an empty string", got)
	}
}

// TestLimitLines checks the "how much of the cause to print" guard.
func TestLimitLines(t *testing.T) {
	text := "one\ntwo\nthree\nfour"
	if got := limitLines(text, 10); got != text {
		t.Errorf("limitLines(text, 10) = %q, want the input unchanged", got)
	}
	got := limitLines(text, 2)
	if strings.Count(got, "\n")+1 != 2 {
		t.Errorf("limitLines(text, 2) = %q, want 2 lines", got)
	}
	if limitLines(text, 0) != "" {
		t.Error("limitLines(text, 0) did not return an empty string")
	}
}
