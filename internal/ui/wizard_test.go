package ui

// Tests for the setup wizard.
//
// Nothing here drives a huh form, touches a Docker daemon, opens a network
// connection or needs a TTY: that is the point of the seams wizard.go exposes.
// Every decision that could be wrong — does this host qualify? does the feature
// mapping match the compose generator? did the container start? — is asserted
// directly against a pure function, and the "fail fast" guarantee is asserted by
// counting how often the Docker probe is called.
//
// The tests deliberately do NOT assert on ANSI colour codes. lipgloss degrades to
// plain text when the renderer detects no colour support (which is the case under
// `go test`), so asserting on escape sequences would make the suite pass locally
// and fail in CI. Colour *selection* is covered by the theme tests; here the
// assertions are about content and about the two cards differing.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// healthyReport returns a preflight report for a host that can definitely run a
// server: enough RAM, free ports, a reachable daemon.
func healthyReport() PreflightReport {
	const totalMB = 4096
	plan, err := core.PlanMemory(totalMB)
	if err != nil {
		panic("core.PlanMemory(4096) must succeed: " + err.Error())
	}
	return PreflightReport{
		Host:     infra.HostInfo{TotalMemoryMB: totalMB, AvailableMemoryMB: 3072, CPUCores: 4},
		Measured: true,
		Memory:   plan,
		PortCheck: infra.PortCheckResult{
			Requested:   core.DefaultPort,
			Recommended: core.DefaultPort,
		},
		BedrockPort: core.DefaultBedrockPort,
		BedrockProbe: infra.PortCheckResult{
			Requested:   core.DefaultBedrockPort,
			Recommended: core.DefaultBedrockPort,
		},
		BaseDir: "/opt/mcbox",
	}
}

// withProbes swaps the two impure probe seams for the duration of one test.
func withProbes(t *testing.T, host infra.HostInfo, hostErr error, dockerErr error) *int {
	t.Helper()

	originalHost, originalDocker := readHostInfo, probeDocker
	t.Cleanup(func() { readHostInfo, probeDocker = originalHost, originalDocker })

	calls := 0
	readHostInfo = func() (infra.HostInfo, error) { return host, hostErr }
	probeDocker = func(context.Context) error {
		calls++
		return dockerErr
	}
	return &calls
}

// stubForms makes every interactive form abort immediately, so a RunWizard test
// can never block waiting for keystrokes that will not arrive. It returns a
// counter of how many forms were reached: a refused preflight must leave it at 0.
func stubForms(t *testing.T) *int {
	t.Helper()

	original := runFormFn
	t.Cleanup(func() { runFormFn = original })

	reached := 0
	runFormFn = func(context.Context, io.Reader, io.Writer, *huh.Form) error {
		reached++
		return huh.ErrUserAborted
	}
	return &reached
}

// tempZip writes a small file with the given name into dir and returns its path.
func tempZip(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("PK\x05\x06"), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// ---------------------------------------------------------------------------
// 1. PreflightReport.Blocking
// ---------------------------------------------------------------------------

func TestPreflightBlocking(t *testing.T) {
	t.Run("healthy host is not blocked", func(t *testing.T) {
		if err := healthyReport().Blocking(); err != nil {
			t.Fatalf("Blocking() = %v, want nil for a healthy host", err)
		}
	})

	t.Run("RAM below the 1536 MB floor is blocked", func(t *testing.T) {
		report := healthyReport()
		plan, planErr := core.PlanMemory(core.MinHostMemoryMB - 512)
		report.Memory, report.PlanErr = plan, planErr
		report.Host.TotalMemoryMB = core.MinHostMemoryMB - 512

		err := report.Blocking()
		if err == nil {
			t.Fatal("Blocking() = nil, want ErrPreflightFailed for a 1024 MB host")
		}
		if !errors.Is(err, ErrPreflightFailed) {
			t.Fatalf("Blocking() = %v, want it to wrap ErrPreflightFailed", err)
		}
		// The planner's own explanation must be quoted, not paraphrased: it
		// contains the actual numbers the operator needs.
		if !strings.Contains(err.Error(), fmt.Sprintf("%d MB", core.MinHostMemoryMB-512)) {
			t.Errorf("Blocking() = %q, want the planner's own message quoting the host RAM", err)
		}
		if planErr == nil {
			t.Fatal("core.PlanMemory accepted a host below the floor; the test fixture is wrong")
		}
	})

	t.Run("unreachable docker daemon is blocked with an actionable fix", func(t *testing.T) {
		report := healthyReport()
		report.DockerErr = errors.New("probing the docker daemon: connection refused")

		err := report.Blocking()
		if !errors.Is(err, ErrPreflightFailed) {
			t.Fatalf("Blocking() = %v, want ErrPreflightFailed", err)
		}
		for _, want := range []string{"systemctl start docker", "usermod -aG docker"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Blocking() = %q, want it to name the remedy %q", err, want)
			}
		}
	})

	t.Run("a failed memory detection is a warning, not a blocker", func(t *testing.T) {
		report := healthyReport()
		report.Measured = false
		report.HostErr = errors.New("memory values are estimates, not measurements")

		if err := report.Blocking(); err != nil {
			t.Fatalf("Blocking() = %v, want nil: an unreadable memory source must not stop setup", err)
		}
		diagnostics := strings.Join(report.Diagnostics(), "\n")
		if !strings.Contains(diagnostics, "estimates") {
			t.Errorf("Diagnostics() = %q, want the estimate reported as a warning", diagnostics)
		}
	})

	t.Run("a failed port probe is a warning, not a blocker", func(t *testing.T) {
		report := healthyReport()
		report.ProbeErr = errors.New("no local address could be bound")

		if err := report.Blocking(); err != nil {
			t.Fatalf("Blocking() = %v, want nil: an unprobeable port is assumed free", err)
		}
	})
}

// TestPreflightBlockingReportsEveryBlocker keeps the operator from fixing one
// problem, re-running, and discovering the next one.
func TestPreflightBlockingReportsEveryBlocker(t *testing.T) {
	report := healthyReport()
	report.Memory, report.PlanErr = core.PlanMemory(512)
	report.DockerErr = errors.New("daemon unreachable")

	err := report.Blocking()
	if err == nil {
		t.Fatal("Blocking() = nil, want both blockers")
	}
	if !strings.Contains(err.Error(), "memory:") || !strings.Contains(err.Error(), "docker:") {
		t.Errorf("Blocking() = %q, want both the memory and the docker blocker in one message", err)
	}
}

// ---------------------------------------------------------------------------
// 2. renderPreflight
// ---------------------------------------------------------------------------

func TestRenderPreflightShowsTheFacts(t *testing.T) {
	report := healthyReport()
	rendered := renderPreflight(report)

	plan, err := core.PlanMemory(report.Host.TotalMemoryMB)
	if err != nil {
		t.Fatalf("core.PlanMemory(%d): %v", report.Host.TotalMemoryMB, err)
	}

	wants := map[string]string{
		"CPU core count":        fmt.Sprintf("%d vtCPU", report.Host.CPUCores),
		"total RAM":             fmt.Sprintf("%d MB", report.Host.TotalMemoryMB),
		"planned heap":          fmt.Sprintf("%d MB", plan.HeapMB),
		"container limit":       fmt.Sprintf("%d MB", plan.ContainerLimitMB),
		"recommended java port": fmt.Sprintf("%d", report.EffectivePort()),
		"bedrock port":          fmt.Sprintf("%d", report.BedrockPort),
		"deployment directory":  report.BaseDir,
		"the card title":        "Host preflight",
	}
	for label, want := range wants {
		if !strings.Contains(rendered, want) {
			t.Errorf("renderPreflight is missing %s (%q):\n%s", label, want, rendered)
		}
	}
}

// TestRenderPreflightLowMemoryIsCrimsonAndDistinct is the "does it look like an
// error?" assertion.
//
// It checks the rendered content rather than the escape codes, because lipgloss
// strips colour when the renderer has no colour profile (as under `go test`). The
// two assertions that matter are: the failure glyph is present, and the two cards
// are not identical — a red card that reads like a healthy one is worse than no
// card at all.
func TestRenderPreflightLowMemoryIsCrimsonAndDistinct(t *testing.T) {
	healthy := healthyReport()

	low := healthyReport()
	low.Host.TotalMemoryMB = 1024
	low.Host.AvailableMemoryMB = 512
	low.Memory, low.PlanErr = core.PlanMemory(1024)

	healthyCard := renderPreflight(healthy)
	lowCard := renderPreflight(low)

	if healthyCard == lowCard {
		t.Fatalf("the low-memory card is identical to the healthy one:\n%s", lowCard)
	}
	if !strings.Contains(lowCard, GlyphCross) {
		t.Errorf("the low-memory card is missing the failure glyph %q:\n%s", GlyphCross, lowCard)
	}
	if !strings.Contains(lowCard, "no memory plan") {
		t.Errorf("the low-memory card does not say the memory plan failed:\n%s", lowCard)
	}
	if !strings.Contains(lowCard, "1024 MB") {
		t.Errorf("the low-memory card does not quote the host figure:\n%s", lowCard)
	}

	// The refusal is a separate card and must carry the remedy.
	refusal := renderRefusal(low)
	if !strings.Contains(refusal, GlyphCross) || !strings.Contains(refusal, "Preflight failed") {
		t.Errorf("renderRefusal = %q, want a crimson refusal card", refusal)
	}
	if !strings.Contains(refusal, "Upgrade the VPS") {
		t.Errorf("renderRefusal = %q, want an actionable fix for the memory blocker", refusal)
	}
}

// TestRenderRefusalDockerNamesBothCommands covers the second hard blocker's remedy.
func TestRenderRefusalDockerNamesBothCommands(t *testing.T) {
	report := healthyReport()
	report.DockerErr = errors.New("connection refused")

	refusal := renderRefusal(report)
	for _, want := range []string{"systemctl start docker", "usermod -aG docker", "log out and back in"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("renderRefusal is missing %q:\n%s", want, refusal)
		}
	}
}

// TestRenderPreflightPortConflictIsReported makes sure a busy 25565 is visible on
// the card before the operator ever reaches step 5.
func TestRenderPreflightPortConflictIsReported(t *testing.T) {
	report := healthyReport()
	report.PortCheck = infra.PortCheckResult{
		Requested:      core.DefaultPort,
		RequestedInUse: true,
		Recommended:    core.DefaultPort + 1,
	}

	if got := report.EffectivePort(); got != core.DefaultPort+1 {
		t.Fatalf("EffectivePort() = %d, want the recommendation %d", got, core.DefaultPort+1)
	}
	if !report.PortIsShared() {
		t.Error("PortIsShared() = false, want true when the requested port is taken")
	}
	rendered := renderPreflight(report)
	if !strings.Contains(rendered, "already in use") {
		t.Errorf("renderPreflight does not mention the port conflict:\n%s", rendered)
	}
	if !strings.Contains(rendered, fmt.Sprintf("%d", core.DefaultPort+1)) {
		t.Errorf("renderPreflight does not show the recommended port:\n%s", rendered)
	}
}

// TestRenderPreflightNoEmoji applies the CLAUDE.md §4.3 rule to this screen too.
//
// Only the emoji / pictograph plane is rejected here: the geometric glyphs the
// renderer uses (GlyphCross and friends) are declared by theme.go and are guarded
// by the theme tests, which is the one place that decision belongs.
func TestRenderPreflightNoEmoji(t *testing.T) {
	report := healthyReport()
	report.Measured = false
	report.HostErr = errors.New("estimate only")
	report.PortCheck.RequestedInUse = true
	report.PortCheck.Recommended = core.DefaultPort + 1

	rendered := renderPreflight(report) + renderRefusal(report)
	for _, r := range rendered {
		if r >= 0x1F000 {
			t.Fatalf("rendered preflight contains an emoji (U+%04X); CLAUDE.md forbids emoji", r)
		}
	}
}

// ---------------------------------------------------------------------------
// 3. Feature -> config mapping
// ---------------------------------------------------------------------------

func TestApplyFeatures(t *testing.T) {
	base := core.DefaultServerConfig()

	t.Run("all three toggles map onto the config", func(t *testing.T) {
		cfg, err := applyFeatures(base, []string{FeatureOnlineMode, FeatureWhitelist, FeatureGeyser})
		if err != nil {
			t.Fatalf("applyFeatures: %v", err)
		}
		if !cfg.OnlineMode {
			t.Error("OnlineMode = false, want true")
		}
		if !cfg.Whitelist {
			t.Error("Whitelist = false, want true")
		}
		if !cfg.EnableGeyser {
			t.Error("EnableGeyser = false, want true")
		}
		if cfg.BedrockPort != core.DefaultBedrockPort {
			t.Errorf("BedrockPort = %d, want %d", cfg.BedrockPort, core.DefaultBedrockPort)
		}
	})

	t.Run("an empty selection yields the safe defaults", func(t *testing.T) {
		// Start from a config with everything switched on, so the test proves
		// the mapping assigns rather than merely leaves fields alone.
		dirty := base
		dirty.OnlineMode = true
		dirty.Whitelist = true
		dirty.EnableGeyser = false

		cfg, err := applyFeatures(dirty, nil)
		if err != nil {
			t.Fatalf("applyFeatures(nil): %v", err)
		}
		if cfg.OnlineMode {
			t.Error("OnlineMode = true with an empty selection, want false (the selection is authoritative)")
		}
		if cfg.Whitelist {
			t.Error("Whitelist = true with an empty selection, want false")
		}
		if cfg.EnableGeyser {
			t.Error("EnableGeyser = true with an empty selection, want false")
		}
	})

	t.Run("whitelist alone does not touch the other fields", func(t *testing.T) {
		cfg, err := applyFeatures(base, []string{FeatureWhitelist})
		if err != nil {
			t.Fatalf("applyFeatures: %v", err)
		}
		if !cfg.Whitelist {
			t.Error("Whitelist = false, want true")
		}
		if cfg.OnlineMode {
			t.Error("OnlineMode = true, want false: only the whitelist was selected")
		}
		if cfg.EnableGeyser {
			t.Error("EnableGeyser = true, want false: only the whitelist was selected")
		}
	})

	t.Run("aikar is accepted and changes nothing", func(t *testing.T) {
		// Aikar's flags are emitted unconditionally by the compose generator, so
		// selecting the option must be a no-op rather than a conflict.
		withoutAikar, err := applyFeatures(base, []string{FeatureOnlineMode})
		if err != nil {
			t.Fatalf("applyFeatures: %v", err)
		}
		withAikar, err := applyFeatures(base, []string{FeatureOnlineMode, FeatureAikar})
		if err != nil {
			t.Fatalf("applyFeatures with aikar: %v", err)
		}
		if withAikar != withoutAikar {
			t.Errorf("selecting aikar changed the config:\n without: %+v\n with:    %+v", withoutAikar, withAikar)
		}
	})

	t.Run("vanilla rejects geyser", func(t *testing.T) {
		vanilla := base
		vanilla.CoreType = core.CoreVanilla

		_, err := applyFeatures(vanilla, []string{FeatureOnlineMode, FeatureGeyser})
		if err == nil {
			t.Fatal("applyFeatures accepted Vanilla + geyser, want a rejection: Vanilla has no plugin loader")
		}
		if !strings.Contains(err.Error(), "plugin") {
			t.Errorf("error = %q, want it to explain that Vanilla cannot load plugins", err)
		}
	})

	t.Run("paper accepts geyser", func(t *testing.T) {
		paper := base
		paper.CoreType = core.CorePaper
		// Geyser always travels with online-mode, which the wizard enforces.
		if _, err := applyFeatures(paper, []string{FeatureOnlineMode, FeatureGeyser}); err != nil {
			t.Fatalf("applyFeatures(paper, online-mode+geyser) = %v, want success", err)
		}
	})

	t.Run("geyser without online mode is rejected", func(t *testing.T) {
		// Offline-mode Geyser lets an unauthenticated Bedrock client claim any
		// Java username, so the wizard refuses the pair rather than shipping it.
		_, err := applyFeatures(base, []string{FeatureGeyser})
		if err == nil {
			t.Fatal("applyFeatures accepted geyser without online-mode, want a rejection")
		}
		if !strings.Contains(err.Error(), "online-mode") {
			t.Errorf("error = %q, want it to name online-mode", err)
		}
	})
}

// TestVanillaHidesGeyserOption is the other half of the Vanilla decision: the
// option is filtered out of the form, so the operator cannot tick a box that
// would be rejected five questions later.
func TestVanillaHidesGeyserOption(t *testing.T) {
	hasGeyser := func(coreType core.CoreType) bool {
		for _, option := range featureOptions(coreType) {
			if option.Value == FeatureGeyser {
				return true
			}
		}
		return false
	}

	if !hasGeyser(core.CorePaper) {
		t.Error("Paper must offer the geyser option")
	}
	if !hasGeyser(core.CorePurpur) {
		t.Error("Purpur must offer the geyser option (it is a Paper fork)")
	}
	if hasGeyser(core.CoreVanilla) {
		t.Error("Vanilla must not offer the geyser option: it cannot load GeyserMC/Floodgate")
	}

	// The other options must survive the filter.
	keys := map[string]bool{}
	for _, option := range featureOptions(core.CoreVanilla) {
		keys[option.Value] = true
	}
	for _, want := range []string{FeatureOnlineMode, FeatureWhitelist, FeatureAikar} {
		if !keys[want] {
			t.Errorf("Vanilla is missing the %q option", want)
		}
	}
}

// TestDefaultFeaturesMatchCoreDefault keeps the preselection and
// core.DefaultServerConfig from drifting apart.
func TestDefaultFeaturesMatchCoreDefault(t *testing.T) {
	cfg, err := applyFeatures(core.DefaultServerConfig(), defaultFeatures())
	if err != nil {
		t.Fatalf("applyFeatures(defaults): %v", err)
	}
	defaults := core.DefaultServerConfig()
	if cfg.OnlineMode != defaults.OnlineMode {
		t.Errorf("online-mode preselection = %v, want %v (core.DefaultServerConfig)", cfg.OnlineMode, defaults.OnlineMode)
	}
	if cfg.Whitelist != defaults.Whitelist {
		t.Errorf("whitelist preselection = %v, want %v", cfg.Whitelist, defaults.Whitelist)
	}
	if cfg.EnableGeyser != defaults.EnableGeyser {
		t.Errorf("geyser preselection = %v, want %v", cfg.EnableGeyser, defaults.EnableGeyser)
	}
}

// TestVersionOptionsHideUnstable guards the "only stable releases by default" rule.
func TestVersionOptionsHideUnstable(t *testing.T) {
	versions := []infra.PaperVersion{
		{Version: "1.21.5-pre1", Stable: false},
		{Version: "1.21.4", Stable: true},
		{Version: "1.21.3", Stable: true},
	}
	options := versionOptions(versions)

	values := make(map[string]bool, len(options))
	for _, option := range options {
		values[option.Value] = true
	}
	if values["1.21.5-pre1"] {
		t.Error("versionOptions offered a pre-release; the default list must be stable releases only")
	}
	if !values["1.21.4"] {
		t.Error("versionOptions dropped a stable release")
	}
	if !values[core.DefaultMCVersion] {
		t.Error("versionOptions must always offer LATEST, which the image resolves itself")
	}
	if got := preselectVersion(versions, ""); got != "1.21.4" {
		t.Errorf("preselectVersion(\"\") = %q, want the newest stable release 1.21.4", got)
	}
}

// TestVersionOptionsSurviveAnEmptyList is the offline path: ListVersions falls
// back, but even a totally empty slice must still produce a usable select.
func TestVersionOptionsSurviveAnEmptyList(t *testing.T) {
	options := versionOptions(nil)
	if len(options) == 0 {
		t.Fatal("versionOptions(nil) returned no options; the select would be unsubmittable")
	}
	if options[len(options)-1].Value != core.DefaultMCVersion {
		t.Errorf("last option = %q, want %q", options[len(options)-1].Value, core.DefaultMCVersion)
	}
}

// ---------------------------------------------------------------------------
// 4. detectStartup
// ---------------------------------------------------------------------------

func TestDetectStartup(t *testing.T) {
	tests := []struct {
		name        string
		tail        []string
		status      infra.ContainerStatus
		wantStarted bool
		wantCrashed bool
	}{
		{
			name: "a completed Done marker means started",
			tail: []string{
				"[10:00:00] [Server thread/INFO]: Preparing spawn area: 100%",
				"[10:00:12] [Server thread/INFO]: Done (12.3s)! For help, type \"help\"",
			},
			status:      infra.ContainerStatus{State: infra.ContainerStateRunning},
			wantStarted: true,
		},
		{
			name:        "an OOM plus exit 137 is a crash",
			tail:        []string{"java.lang.OutOfMemoryError: Java heap space", "[Server thread/ERROR]: Encountered an unexpected exception"},
			status:      infra.ContainerStatus{State: infra.ContainerStateExited, ExitCode: 137},
			wantCrashed: true,
		},
		{
			name:        "an empty tail with a running container has started",
			tail:        nil,
			status:      infra.ContainerStatus{State: infra.ContainerStateRunning},
			wantStarted: true,
		},
		{
			name:        "an empty tail with an exited container has crashed",
			tail:        nil,
			status:      infra.ContainerStatus{State: infra.ContainerStateExited, ExitCode: 1},
			wantCrashed: true,
		},
		{
			name:        "an empty tail with a clean exit is still a crash",
			tail:        nil,
			status:      infra.ContainerStatus{State: infra.ContainerStateExited},
			wantCrashed: true,
		},
		{
			name:        "a restart loop is a crash",
			tail:        []string{"[Server thread/INFO]: Starting minecraft server version 1.21.4"},
			status:      infra.ContainerStatus{State: infra.ContainerStateRestarting},
			wantCrashed: true,
		},
		{
			name:        "a vanished container is a crash",
			tail:        []string{"something"},
			status:      infra.ContainerStatus{State: infra.ContainerStateNotFound},
			wantCrashed: true,
		},
		{
			name:   "a not-yet-inspected container is still starting",
			tail:   []string{"[Server thread/INFO]: Preparing level \"world\""},
			status: infra.ContainerStatus{},
		},
		{
			// A running container that outlived the grace window has come up,
			// even when the startup marker has scrolled out of the tail: the
			// container surviving is the strongest available signal then.
			name:        "a running container without the marker has started",
			tail:        []string{"[Server thread/INFO]: Loading properties"},
			status:      infra.ContainerStatus{State: infra.ContainerStateRunning, StatusText: "Up 25 seconds"},
			wantStarted: true,
		},
		{
			name:   "a created container is still starting",
			tail:   nil,
			status: infra.ContainerStatus{State: infra.ContainerStateCreated},
		},
		{
			name:   "a paused container is not reported as started",
			tail:   nil,
			status: infra.ContainerStatus{State: infra.ContainerStatePaused},
		},
		{
			name:        "a failure marker wins over an earlier success",
			tail:        []string{"Done (9.1s)! For help, type \"help\"", "java.lang.OutOfMemoryError: Metaspace"},
			status:      infra.ContainerStatus{State: infra.ContainerStateRunning},
			wantCrashed: true,
		},
		{
			name:        "the fatal main-thread exception is a crash",
			tail:        []string{`Exception in thread "main" java.lang.IllegalStateException: Failed to load`},
			status:      infra.ContainerStatus{State: infra.ContainerStateExited, ExitCode: 1},
			wantCrashed: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			started, crashed := detectStartup(tc.tail, tc.status)
			if started != tc.wantStarted || crashed != tc.wantCrashed {
				t.Fatalf("detectStartup() = (started=%v, crashed=%v), want (started=%v, crashed=%v)",
					started, crashed, tc.wantStarted, tc.wantCrashed)
			}
			// The two outcomes are mutually exclusive; a caller that renders a
			// success and an error in the same breath is worse than either.
			if started && crashed {
				t.Fatal("detectStartup reported both started and crashed")
			}
		})
	}
}

// TestAppendTailKeepsTheEnd guards the memory bound of the log tail: the whole
// point is to keep the LAST lines, because the reason a server died is at the end.
func TestAppendTailKeepsTheEnd(t *testing.T) {
	const capacity = 3
	var tail []string
	for _, line := range []string{"one", "two", "three", "four", "five"} {
		tail = appendTail(tail, line, capacity)
	}
	if len(tail) != capacity {
		t.Fatalf("tail has %d entries, want %d", len(tail), capacity)
	}
	want := []string{"three", "four", "five"}
	for index, value := range want {
		if tail[index] != value {
			t.Fatalf("tail = %v, want %v (the newest lines must survive)", tail, want)
		}
	}
	// A hostile capacity must not panic.
	_ = appendTail(nil, "x", 0)
}

// ---------------------------------------------------------------------------
// 5. World archive path validation
// ---------------------------------------------------------------------------

func TestValidateWorldZipPath(t *testing.T) {
	dir := t.TempDir()
	good := tempZip(t, dir, "world.zip")

	if err := validateWorldZipPath(good); err != nil {
		t.Errorf("validateWorldZipPath(%q) = %v, want nil for an existing .zip", good, err)
	}

	// Upper-case extension: the image and the archive tools do not care.
	upper := tempZip(t, dir, "WORLD.ZIP")
	if err := validateWorldZipPath(upper); err != nil {
		t.Errorf("validateWorldZipPath(%q) = %v, want nil: the extension check must be case-insensitive", upper, err)
	}

	// A directory that ends in .zip must be rejected as a directory, not as a
	// wrong format: the fix ("archive the folder") is different.
	directory := filepath.Join(dir, "not-an-archive.zip")
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		path string
		want string // a fragment the error must contain
	}{
		{"empty", "", "empty"},
		{"whitespace only", "   ", "empty"},
		{"tar.gz", filepath.Join(dir, "world.tar.gz"), ".zip"},
		{"no extension", filepath.Join(dir, "world"), ".zip"},
		{"missing .zip", filepath.Join(dir, "nope.zip"), "no such file"},
		{"a directory", directory, "directory"},
		{"the temp dir itself", dir, ".zip"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWorldZipPath(tc.path)
			if err == nil {
				t.Fatalf("validateWorldZipPath(%q) = nil, want an error", tc.path)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("validateWorldZipPath(%q) = %q, want it to mention %q", tc.path, err, tc.want)
			}
			// The wizard shows this at the input field, so it must name the
			// value the operator typed.
			var pathErr *WorldPathError
			if !errors.As(err, &pathErr) {
				t.Errorf("validateWorldZipPath(%q) = %T, want *WorldPathError", tc.path, err)
			}
		})
	}
}

// TestChooseWorldSource covers the mapping from the select's value to the config.
func TestChooseWorldSource(t *testing.T) {
	dir := t.TempDir()
	good := tempZip(t, dir, "world.zip")

	zipPath, imported, err := chooseWorldSource(WorldSourceFresh, "")
	if err != nil || imported || zipPath != "" {
		t.Fatalf("fresh = (%q, %v, %v), want (\"\", false, nil)", zipPath, imported, err)
	}

	zipPath, imported, err = chooseWorldSource(WorldSourceImport, good)
	if err != nil {
		t.Fatalf("import = %v, want nil", err)
	}
	if !imported {
		t.Error("import = false, want true for an existing .zip")
	}
	if !filepath.IsAbs(zipPath) {
		t.Errorf("import path %q is not absolute; the import runs from another working directory", zipPath)
	}

	if _, _, err := chooseWorldSource(WorldSourceImport, ""); err == nil {
		t.Error("importing an empty path must fail")
	}
	if _, _, err := chooseWorldSource("bogus", ""); err == nil {
		t.Error("an unknown world source must fail rather than silently meaning fresh")
	}
}

// TestScanImportCandidatesToleratesMissingDirs is the Windows/empty-host case:
// /root does not exist, and that must yield fewer candidates, not an error.
func TestScanImportCandidatesToleratesMissingDirs(t *testing.T) {
	dir := t.TempDir()
	tempZip(t, dir, "a.zip")
	tempZip(t, dir, "b.zip")
	// A non-zip must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	candidates := scanImportCandidates([]string{
		filepath.Join(dir, "does-not-exist"),
		"/root/definitely-not-here",
		dir,
		dir, // a duplicate directory must not duplicate the candidates
	})
	if len(candidates) != 2 {
		t.Fatalf("scanImportCandidates found %d candidates, want 2: %+v", len(candidates), candidates)
	}
	for _, candidate := range candidates {
		if !strings.HasSuffix(candidate.Path, ".zip") {
			t.Errorf("candidate %q is not a zip", candidate.Path)
		}
	}

	if got := scanImportCandidates(nil); len(got) != 0 {
		t.Errorf("scanImportCandidates(nil) = %v, want none", got)
	}
}

// TestImportSearchDirsAlwaysIncludesRootAndCwd checks the documented locations.
func TestImportSearchDirsAlwaysIncludesRootAndCwd(t *testing.T) {
	dirs := importSearchDirs("/opt/mcbox")
	joined := strings.Join(dirs, string(os.PathListSeparator))

	if !strings.Contains(joined, "/root") {
		t.Errorf("importSearchDirs = %v, want /root among the scanned directories", dirs)
	}
	workingDir, err := os.Getwd()
	if err == nil && !strings.Contains(joined, workingDir) {
		t.Errorf("importSearchDirs = %v, want the working directory %q", dirs, workingDir)
	}
	if !strings.Contains(joined, "/opt/mcbox") {
		t.Errorf("importSearchDirs = %v, want the deployment directory", dirs)
	}

	// De-duplication.
	seen := map[string]bool{}
	for _, dir := range dirs {
		if seen[dir] {
			t.Errorf("importSearchDirs returned %q twice: %v", dir, dirs)
		}
		seen[dir] = true
	}
}

// ---------------------------------------------------------------------------
// 6. The full pure config builder
// ---------------------------------------------------------------------------

func TestBuildServerConfigForAHealthyHost(t *testing.T) {
	dir := t.TempDir()
	zip := tempZip(t, dir, "world.zip")
	_ = zip

	answers := wizardAnswers{
		Config:       core.DefaultServerConfig(),
		Features:     []string{FeatureOnlineMode, FeatureWhitelist},
		WorldSource:  WorldSourceFresh,
		WorldZipPath: "",
	}
	answers.Config.DataDir = dir
	answers.Config.ServerName = "mcbox"
	answers.Config.MCVersion = "1.21.4"

	cfg, err := buildServerConfig(answers, 4096)
	if err != nil {
		t.Fatalf("buildServerConfig: %v", err)
	}

	// The memory plan must come from WithSafeMemory, never be hand-written.
	wantPlan, err := core.PlanMemory(4096)
	if err != nil {
		t.Fatalf("core.PlanMemory(4096): %v", err)
	}
	if cfg.AllocatedMemoryMB != wantPlan.HeapMB {
		t.Errorf("AllocatedMemoryMB = %d, want %d from core.PlanMemory", cfg.AllocatedMemoryMB, wantPlan.HeapMB)
	}
	if cfg.ContainerLimitMB != wantPlan.ContainerLimitMB {
		t.Errorf("ContainerLimitMB = %d, want %d from core.PlanMemory", cfg.ContainerLimitMB, wantPlan.ContainerLimitMB)
	}

	// And the whole thing must be deployable.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("the wizard's own config fails core.Validate: %v", err)
	}

	compose, err := core.GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("core.GenerateCompose: %v", err)
	}
	for _, want := range []string{
		`TYPE: "PAPER"`,
		`ONLINE_MODE: "TRUE"`,
		`ENABLE_WHITELIST: "TRUE"`,
		`MEMORY: "` + fmt.Sprintf("%d", wantPlan.HeapMB) + `M"`,
		`USE_AIKAR_FLAGS: "true"`,
		`EULA: "TRUE"`,
		"itzg/minecraft-server:latest",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("generated compose is missing %q:\n%s", want, compose)
		}
	}
	// The whitelist being on must not drag in plugin URLs, and Geyser being off
	// must not leave an empty PLUGINS key that would wipe the plugin directory.
	if strings.Contains(compose, "PLUGINS:") {
		t.Errorf("compose contains a PLUGINS key although geyser is off:\n%s", compose)
	}
}

func TestBuildServerConfigWithGeyser(t *testing.T) {
	answers := wizardAnswers{
		Config:      core.DefaultServerConfig(),
		Features:    []string{FeatureOnlineMode, FeatureGeyser},
		WorldSource: WorldSourceFresh,
	}
	answers.Config.DataDir = t.TempDir()
	answers.Config.MCVersion = "1.21.4"

	cfg, err := buildServerConfig(answers, 4096)
	if err != nil {
		t.Fatalf("buildServerConfig: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config with geyser fails core.Validate: %v", err)
	}

	compose, err := core.GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("core.GenerateCompose: %v", err)
	}
	if !strings.Contains(compose, "PLUGINS:") {
		t.Errorf("geyser is enabled but the compose has no PLUGINS key:\n%s", compose)
	}
	if !strings.Contains(compose, fmt.Sprintf("%d:%d/udp", core.DefaultBedrockPort, core.DefaultBedrockPort)) {
		t.Errorf("geyser is enabled but the bedrock UDP port is not published:\n%s", compose)
	}
}

// TestBuildServerConfigRejectsALowMemoryHost proves the builder is where the
// memory refusal lives, not only the preflight card.
func TestBuildServerConfigRejectsALowMemoryHost(t *testing.T) {
	answers := wizardAnswers{
		Config:      core.DefaultServerConfig(),
		Features:    defaultFeatures(),
		WorldSource: WorldSourceFresh,
	}
	answers.Config.DataDir = t.TempDir()

	_, err := buildServerConfig(answers, 512)
	if err == nil {
		t.Fatal("buildServerConfig accepted a 512 MB host")
	}
	if !errors.Is(err, ErrPreflightFailed) {
		t.Errorf("buildServerConfig = %v, want it to wrap ErrPreflightFailed", err)
	}
}

// TestBuildServerConfigRejectsVanillaGeyser proves the invalid combination cannot
// survive even when a caller builds the answers programmatically.
func TestBuildServerConfigRejectsVanillaGeyser(t *testing.T) {
	answers := wizardAnswers{
		Config:      core.DefaultServerConfig(),
		Features:    []string{FeatureOnlineMode, FeatureGeyser},
		WorldSource: WorldSourceFresh,
	}
	answers.Config.DataDir = t.TempDir()
	answers.Config.CoreType = core.CoreVanilla

	if _, err := buildServerConfig(answers, 4096); err == nil {
		t.Fatal("buildServerConfig accepted Vanilla + geyser; core.Validate would reject the compose")
	}
}

// ---------------------------------------------------------------------------
// 7. Fail fast: a low-memory host never reaches Docker or the network
// ---------------------------------------------------------------------------

// TestRunWizardFailsFastOnLowMemory is the ordering guarantee of RunWizard.
//
// It needs no mocking library: the host probe and the daemon probe are the only
// impure inputs of preflight and both are package-level seams, so the test can
// present a 1 GiB host and count the Docker probes. No form is ever shown, which
// is exactly what would happen on a real 1 GiB VPS.
func TestRunWizardFailsFastOnLowMemory(t *testing.T) {
	dockerProbes := withProbes(t,
		infra.HostInfo{TotalMemoryMB: 1024, AvailableMemoryMB: 512, CPUCores: 1},
		nil,
		nil,
	)
	formsReached := stubForms(t)

	var out bytes.Buffer
	result, err := RunWizard(context.Background(), WizardOptions{
		BaseDir: t.TempDir(),
		Stdout:  &out,
		Stdin:   strings.NewReader(""),
	})

	if err == nil {
		t.Fatal("RunWizard(...) = nil, want ErrPreflightFailed on a 1 GiB host")
	}
	if !errors.Is(err, ErrPreflightFailed) {
		t.Fatalf("RunWizard error = %v, want it to wrap ErrPreflightFailed", err)
	}
	if result != nil {
		t.Errorf("RunWizard returned a result (%+v) alongside the failure", result)
	}

	// The point of the test: no Docker probe, no network, no form.
	if *dockerProbes != 0 {
		t.Errorf("the Docker daemon was probed %d time(s) on a host that cannot run a server; "+
			"preflight must reject it first", *dockerProbes)
	}
	if *formsReached != 0 {
		t.Errorf("%d form(s) were shown to the operator before the host was rejected; "+
			"preflight must come first", *formsReached)
	}

	rendered := out.String()
	if !strings.Contains(rendered, "Preflight failed") {
		t.Errorf("the refusal was not printed:\n%s", rendered)
	}
	if !strings.Contains(rendered, fmt.Sprintf("%d MB", core.MinHostMemoryMB)) {
		t.Errorf("the refusal does not quote the minimum RAM:\n%s", rendered)
	}
}

// TestRunWizardFailFastDoesNotWriteAnything guards the promise that a refused
// host is left untouched: an operator who re-runs after upgrading must not find
// a half-published deployment.
func TestRunWizardFailFastDoesNotWriteAnything(t *testing.T) {
	withProbes(t, infra.HostInfo{TotalMemoryMB: 1024, CPUCores: 1}, nil, nil)
	stubForms(t)

	baseDir := t.TempDir()
	var out bytes.Buffer
	if _, err := RunWizard(context.Background(), WizardOptions{
		BaseDir: baseDir,
		Stdout:  &out,
		Stdin:   strings.NewReader(""),
	}); err == nil {
		t.Fatal("RunWizard succeeded on a 1 GiB host")
	}

	if _, statErr := os.Stat(filepath.Join(baseDir, core.ComposeFileName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("%s exists after a refused preflight; the host must be left untouched", core.ComposeFileName)
	}
}

// TestRunWizardFailsFastWhenDockerIsDown covers the second hard blocker: RAM is
// fine, so preflight does probe Docker, and the refusal must come from that.
func TestRunWizardFailsFastWhenDockerIsDown(t *testing.T) {
	dockerProbes := withProbes(t,
		infra.HostInfo{TotalMemoryMB: 4096, AvailableMemoryMB: 3072, CPUCores: 4},
		nil,
		errors.New("cannot connect to the docker daemon"),
	)

	var out bytes.Buffer
	_, err := RunWizard(context.Background(), WizardOptions{
		BaseDir: t.TempDir(),
		Stdout:  &out,
		Stdin:   strings.NewReader(""),
	})

	if !errors.Is(err, ErrPreflightFailed) {
		t.Fatalf("RunWizard error = %v, want ErrPreflightFailed", err)
	}
	if !strings.Contains(err.Error(), "systemctl start docker") {
		t.Errorf("error = %q, want the docker remedy", err)
	}
	if *dockerProbes != 1 {
		t.Errorf("Docker was probed %d time(s), want exactly 1", *dockerProbes)
	}
}

// TestRunWizardSurvivesAMemoryDetectionError is the documented contract of
// infra.ReadHostInfo: an error means "estimate, not measured", and setup must
// continue with a warning rather than refuse. The wizard then proceeds to the
// first form, which cannot be answered without a TTY, so the test asserts on the
// warning rather than on the outcome.
func TestRunWizardSurvivesAMemoryDetectionError(t *testing.T) {
	withProbes(t,
		infra.HostInfo{TotalMemoryMB: 4096, AvailableMemoryMB: 2048, CPUCores: 2},
		errors.New("memory values are estimates, not measurements"),
		nil,
	)
	// The first form aborts immediately: there is no TTY here, and the point of
	// the test is that the wizard reached a form at all.
	formsReached := stubForms(t)

	var out bytes.Buffer
	_, err := RunWizard(context.Background(), WizardOptions{
		BaseDir: t.TempDir(),
		Stdout:  &out,
		Stdin:   strings.NewReader(""),
	})

	rendered := out.String()
	if !strings.Contains(rendered, "estimates") {
		t.Errorf("the estimate was not surfaced as a warning before the first question:\n%s", rendered)
	}
	// Whatever happened next, it must not be a preflight refusal.
	if errors.Is(err, ErrPreflightFailed) {
		t.Errorf("RunWizard refused a host whose memory could only be estimated: %v", err)
	}
	// And it must have got past preflight into step 2.
	if *formsReached == 0 {
		t.Error("no form was reached; an estimated host must still be allowed to continue")
	}
	if !errors.Is(err, ErrWizardAborted) {
		t.Errorf("RunWizard error = %v, want the aborted form to map to ErrWizardAborted", err)
	}
}

// ---------------------------------------------------------------------------
// Sentinels and small helpers
// ---------------------------------------------------------------------------

// TestAbortIsNotAPreflightFailure keeps the two exit-code mappings distinct.
func TestAbortIsNotAPreflightFailure(t *testing.T) {
	if errors.Is(ErrWizardAborted, ErrPreflightFailed) {
		t.Fatal("ErrWizardAborted must not be confused with ErrPreflightFailed")
	}
	if ErrWizardAborted.Error() == "" || ErrPreflightFailed.Error() == "" {
		t.Fatal("both sentinels need a message: they are printed to operators")
	}
}

// TestKVLineAlignsLabels keeps the preflight card's values in one column.
func TestKVLineAlignsLabels(t *testing.T) {
	short, long := kvLine("CPU", "x"), kvLine("DEPLOY", "x")
	if len(short) != len(long) {
		t.Errorf("kvLine renders at different widths for labels of different lengths (%d vs %d); "+
			"the card would shear", len(short), len(long))
	}
}

// TestFeatureKeysAreDistinct protects the contract the tests above rely on: two
// features sharing a key would silently make one of them impossible to select.
func TestFeatureKeysAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	for _, feature := range allFeatures {
		if feature.Key == "" {
			t.Error("a feature has an empty key")
			continue
		}
		if seen[feature.Key] {
			t.Errorf("feature key %q is used twice", feature.Key)
		}
		seen[feature.Key] = true
		if feature.Label == "" {
			t.Errorf("feature %q has an empty label", feature.Key)
		}
	}
	for _, want := range []string{FeatureOnlineMode, FeatureWhitelist, FeatureGeyser, FeatureAikar} {
		if !seen[want] {
			t.Errorf("allFeatures is missing the documented key %q", want)
		}
	}
}
