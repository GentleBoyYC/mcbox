package ui

// Huh-based setup wizard: five steps that take a bare Linux host to a running,
// crash-proof Minecraft container.
//
// Architectural rule (CLAUDE.md 3): this file is a presentation layer. Every
// rule about memory, ports, archives and containers lives in internal/core and
// internal/infra; the wizard only asks the operator questions, calls those
// packages, and renders what they say. That is also why the file is shaped the
// way it is: RunWizard is deliberately thin, and every decision worth testing
// (does this host qualify? which features map onto which config fields? did the
// container start?) is a pure function that a test can call without a terminal,
// a Docker daemon, or a network.
//
// The rendered output is English on purpose. The questions carry the domain term
// in parentheses where operators need it, but diagnostics and errors are plain
// English so that they match the core/infra errors they quote verbatim.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/huh"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// -----------------------------------------------------------------------------
// Errors
// -----------------------------------------------------------------------------

var (
	// ErrPreflightFailed reports that the host cannot run a Minecraft server at
	// all and that the wizard therefore stopped before showing a single
	// question. It is a sentinel so that a CLI can map it to its own exit code
	// (the deployment is impossible, not merely unsuccessful); every error
	// returned on that path keeps it in the chain, so errors.Is works through
	// the wrapping.
	ErrPreflightFailed = errors.New("host is not ready to run a Minecraft server")

	// ErrWizardAborted reports that the operator quit a question with Ctrl-C or
	// Esc. It is not a failure: nothing was written to disk, and a caller
	// should treat it as a clean exit. The chain still contains
	// huh.ErrUserAborted, so either sentinel can be tested.
	ErrWizardAborted = errors.New("setup wizard cancelled by the operator")

	// errMissingStdout guards the output injection point. The wizard needs a
	// terminal to draw on; failing loudly beats a nil-pointer panic in the
	// middle of setup.
	errMissingStdout = errors.New("wizard: no output writer was provided (WizardOptions.Stdout is nil and os.Stdout is unavailable)")
)

// -----------------------------------------------------------------------------
// Test seams
// -----------------------------------------------------------------------------

// The host probe and the daemon probe are the two calls that make preflight
// impure. They are package variables so that a test can simulate a 1 GiB host or
// an unreachable daemon without patching the OS, and so that the "fail fast"
// guarantee can be asserted by counting how often probeDocker was called.
// Production code never assigns to them.
var (
	readHostInfo = infra.ReadHostInfo
	probeDocker  = infra.DockerAvailable
)

// runFormFn executes one interactive form. It is a variable for the same reason
// readHostInfo is: a test can replace it to stop the wizard deterministically at
// a known step (returning huh.ErrUserAborted) instead of trying to drive a
// Bubble Tea program without a terminal, which would block for ever. Production
// code never assigns to it.
var runFormFn = func(ctx context.Context, in io.Reader, out io.Writer, form *huh.Form) error {
	return form.WithInput(in).WithOutput(out).RunWithContext(ctx)
}

// -----------------------------------------------------------------------------
// Public surface
// -----------------------------------------------------------------------------

// WizardOptions carries the paths and the I/O the wizard works with.
type WizardOptions struct {
	// BaseDir is where docker-compose.yml and data/ live, for example
	// /opt/mcbox. Empty means /opt/mcbox on unix and %ProgramData%\mcbox on
	// Windows. The directory is created if it does not exist yet.
	BaseDir string
	// DataDir is the host directory bind-mounted to the container's /data.
	// Empty means <BaseDir>/data.
	DataDir string
	// BackupDir is where world backups belong. The wizard only passes it back
	// in the result for the dashboard; it does not create backups during setup.
	BackupDir string
	// MirrorURL overrides the Modrinth API base URL (mirror acceleration).
	// Empty means core.DefaultMirrorURL.
	MirrorURL string
	// CNMirror, when Enabled, switches on the mainland-China network adaptations:
	// a Docker Hub registry prefix for the base image and mirror API bases.
	//
	// It is a value rather than a bool so the wizard can also accept a custom
	// registry prefix and a custom Modrinth host, and so tests can drive the
	// decision without a network. The wizard offers it as an optional step; the
	// CLI can force it with --cn.
	CNMirror core.CNMirror
	// SkipCNPrompt suppresses the CN question, which the CLI does when --cn or
	// --no-cn was given explicitly: asking a question whose answer is already
	// decided is how a wizard feels broken.
	SkipCNPrompt bool
	// Stdin/Stdout allow tests and alternate front-ends to inject their own
	// streams; nil means os.Stdin/os.Stdout.
	Stdin  io.Reader
	Stdout io.Writer
}

// WizardResult is what a completed wizard hands back to the caller.
type WizardResult struct {
	// Config is the final, validated, memory-planned configuration that was
	// written into the compose file.
	Config core.ServerConfig
	// ComposePath is the absolute path of the generated docker-compose.yml.
	ComposePath string
	// DataDir is the absolute host directory bind-mounted to /data.
	DataDir string
	// ImportedWorld reports whether a world archive was imported during setup.
	ImportedWorld bool
	// Port is the Java Edition port that was actually published. It differs
	// from core.DefaultPort when preflight found 25565 already in use, and it
	// always equals Config.Port.
	Port int
}

// RunWizard runs the interactive setup and deploys. Returns the result on success.
// Returns ErrPreflightFailed (wrapped) when the host cannot host a server at all,
// and ErrWizardAborted (wrapped) when the operator quit.
//
// The order of the steps is the contract: the host is inspected before the first
// question is asked, so an unqualified host fails in under a second instead of
// after the operator has answered four questions. It also means a failing
// preflight never writes a file, never opens a network connection, and never
// probes Docker after the memory plan has already disqualified the host.
func RunWizard(ctx context.Context, opts WizardOptions) (*WizardResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	steps, err := newWizardSteps(opts)
	if err != nil {
		return nil, err
	}

	// Step 1: show the host card, then decide. Nothing below this block may run
	// when the host is unqualified.
	steps.report = collectPreflight(ctx, steps.baseDir)
	fmt.Fprintln(steps.out, renderPreflight(steps.report))
	if err := steps.report.Blocking(); err != nil {
		fmt.Fprintln(steps.out, renderRefusal(steps.report))
		return nil, err
	}

	if err := steps.askCore(ctx); err != nil {
		return nil, err
	}
	if err := steps.askFeatures(ctx); err != nil {
		return nil, err
	}
	if err := steps.askNetwork(ctx); err != nil {
		return nil, err
	}
	if err := steps.askWorld(ctx); err != nil {
		return nil, err
	}
	return steps.deploy(ctx)
}

// -----------------------------------------------------------------------------
// Step 3b: mainland-China network acceleration
// -----------------------------------------------------------------------------

// cnOption is one choice on the network step.
type cnOption struct {
	// Key is the stable identifier used by the option list and the tests.
	Key string
	// Label is what the operator reads.
	Label string
}

// cnOptionEnabled / cnOptionDisabled are the two stable keys.
const (
	cnOptionEnabled  = "cn"
	cnOptionDisabled = "international"
)

// cnOptions returns the choices for the network step.
//
// Only two: this is a yes/no question about which side of the Great Firewall the
// Docker registry and the plugin APIs are on, and a third "maybe" option would
// just move the decision back to the operator without any more information.
//
// The labels are short on purpose (see forms.go): a long label wrapped inside
// huh's inline renderer and made every arrow-key press leave the previous frame
// on screen. The detail that used to live here — which prefix, which APIs — moved
// into the field Description, where wrapping is handled.
func cnOptions() []cnOption {
	return []cnOption{
		{
			Key:   cnOptionEnabled,
			Label: "China Mainland (Mirror Accelerated)",
		},
		{
			Key:   cnOptionDisabled,
			Label: "International (Official Docker Hub)",
		},
	}
}

// defaultCNOption picks the pre-selected answer from the environment.
//
// It only ever *suggests*: the operator still confirms, because an operator in
// Shanghai against an international registry should be able to say no, and one in
// Frankfurt behind a corporate mirror should be able to say yes.
func defaultCNOption(tz string, envCN string) string {
	switch strings.TrimSpace(strings.ToLower(envCN)) {
	case "1", "true", "yes", "on":
		return cnOptionEnabled
	case "0", "false", "no", "off":
		return cnOptionDisabled
	}
	if core.DetectCNByTimezone(tz) {
		return cnOptionEnabled
	}
	return cnOptionDisabled
}

// cnMirrorFor turns the selected option into the CNMirror value the rest of the
// program consumes.
func cnMirrorFor(option string) core.CNMirror {
	if strings.TrimSpace(option) == cnOptionEnabled {
		return core.CNMirror{Enabled: true}
	}
	return core.CNMirror{Enabled: false}
}

// askNetwork asks whether to enable mainland-China acceleration.
//
// It is skipped entirely when the caller already decided (the CLI's --cn/--no-cn),
// because asking a question whose answer is fixed is what makes a wizard feel
// broken.
func (s *wizardSteps) askNetwork(ctx context.Context) error {
	if s.opts.SkipCNPrompt {
		s.answers.Config = s.answers.Config.ApplyCNMirror(s.opts.CNMirror)
		s.sayCNChoice(s.opts.CNMirror.Enabled)
		return nil
	}

	suggestion := cnOptionDisabled
	if s.opts.CNMirror.Enabled {
		suggestion = cnOptionEnabled
	} else {
		suggestion = defaultCNOption(os.Getenv("TZ"), os.Getenv("MCBOX_CN"))
	}

	choice := suggestion
	form := s.newForm(huh.NewGroup(
		huh.NewNote().
			Title("Network").
			Description(describeOptions(
				"Where the server image and the plugin list come from.",
				"",
				"  China Mainland   image: "+core.DefaultCNImagePrefix+"/…   plugins: CN mirrors",
				"  International    image: Docker Hub            plugins: official APIs",
				"",
				"Pick China Mainland on an Alibaba/Tencent Cloud node in mainland China;",
				"the mirror avoids multi-minute Docker Hub stalls and pull timeouts.",
			)),
		huh.NewSelect[string]().
			Title("Download source").
			Options(cnHuhOptions()...).
			Value(&choice),
	))

	if err := s.runForm(ctx, form); err != nil {
		return err
	}

	mirror := cnMirrorFor(choice)
	s.opts.CNMirror = mirror
	s.answers.Config = s.answers.Config.ApplyCNMirror(mirror)
	s.sayCNChoice(mirror.Enabled)
	return nil
}

// sayCNChoice reports the resolved network mode, which the deploy log then makes
// verifiable against the compose file.
func (s *wizardSteps) sayCNChoice(enabled bool) {
	if enabled {
		prefix := s.answers.Config.EffectiveImagePrefix()
		fmt.Fprintln(s.out, Theme.Subtitle.Render(GlyphDot+" network: China acceleration on "+
			GlyphDot+" image from "+prefix))
		return
	}
	fmt.Fprintln(s.out, Theme.Subtitle.Render(GlyphDot+" network: international "+
		GlyphDot+" image from Docker Hub"))
}

// cnHuhOptions converts cnOptions into huh options.
func cnHuhOptions() []huh.Option[string] {
	opts := cnOptions()
	out := make([]huh.Option[string], 0, len(opts))
	for _, o := range opts {
		out = append(out, huh.NewOption(o.Label, o.Key))
	}
	return out
}

// -----------------------------------------------------------------------------
// Step 1: preflight (pure decision + pure rendering)
// -----------------------------------------------------------------------------

// PreflightReport is everything the wizard learned about the host before it asked
// its first question.
//
// It is a plain value type whose methods touch nothing, which is what makes the
// two decisions that matter (may we deploy here? does the card say so clearly?)
// unit-testable on any machine, including a Windows laptop with no Docker.
type PreflightReport struct {
	// Host is the host resource snapshot. When Measured is false these are
	// conservative estimates rather than measurements.
	Host infra.HostInfo
	// Measured reports whether Host actually was measured. False means
	// infra.ReadHostInfo fell back to its built-in estimate; the wizard shows
	// that as a warning and continues, because refusing to start a server just
	// because the platform is unknown would defeat a zero-config tool.
	Measured bool
	// HostErr is the error the host probe returned. It is non-nil exactly when
	// Measured is false, and is reported as a warning, never as a blocker.
	HostErr error

	// Memory is the planned budget. It is zero when planning failed; PlanErr
	// then explains why.
	Memory  core.MemoryPlan
	PlanErr error

	// PortCheck is the Java Edition port probe result. ProbeErr is non-nil when
	// the probe itself failed, in which case the decision is "assume the port is
	// free" (a failed probe is not a port conflict).
	PortCheck infra.PortCheckResult
	ProbeErr  error

	// BedrockPort is the UDP port Geyser will need, probed exactly like
	// PortCheck so the card can warn before the operator ticks the box.
	BedrockPort     int
	BedrockProbe    infra.PortCheckResult
	BedrockProbeErr error

	// DockerErr is nil when the Docker daemon answered. It is the second hard
	// blocker, because step 5 cannot deploy without a daemon.
	DockerErr error

	// BaseDir is the directory docker-compose.yml will be written to. It is
	// reported here so that a "permission denied" is discovered before the
	// operator has filled in a single form.
	BaseDir string
}

// EffectivePort returns the Java port the wizard will publish: the requested port
// when it is free, otherwise the recommendation preflight came up with.
// Requested is returned as a last resort so the value is never zero.
func (r PreflightReport) EffectivePort() int {
	if r.PortCheck.Recommended > 0 && !r.PortCheck.ScanExhausted {
		return r.PortCheck.Recommended
	}
	if r.PortCheck.Requested > 0 {
		return r.PortCheck.Requested
	}
	return core.DefaultPort
}

// PortIsShared reports whether the requested Java port is already taken by
// something else on this host and a different port will be published.
func (r PreflightReport) PortIsShared() bool {
	return r.PortCheck.RequestedInUse && !r.PortCheck.ScanExhausted && r.PortCheck.Recommended > 0
}

// Blocking returns nil when the host can host a server, otherwise a wrapped
// ErrPreflightFailed naming every hard blocker at once.
//
// RAM below core.MinHostMemoryMB is a hard blocker because core.PlanMemory then
// cannot plan a heap at all, and the planner's own error (which explains the
// arithmetic) is quoted verbatim rather than paraphrased. An unreachable Docker
// daemon is a hard blocker because there is nothing to deploy onto, and it is
// reported with the two commands that fix the two usual causes.
//
// A failed memory detection is not a blocker: infra.ReadHostInfo documents that
// its values stay usable when it errors, and the wizard surfaces that error as a
// warning. A failed port probe is not a blocker either.
func (r PreflightReport) Blocking() error {
	var blockers []string

	if r.PlanErr != nil {
		blockers = append(blockers, "memory: "+r.PlanErr.Error())
	}
	if r.DockerErr != nil {
		blockers = append(blockers, "docker: "+r.DockerErr.Error()+
			" (start it with `sudo systemctl start docker`; to use docker as a normal user, "+
			"run `sudo usermod -aG docker $USER` and log in again)")
	}
	if len(blockers) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrPreflightFailed, strings.Join(blockers, "; "))
}

// Diagnostics returns the non-blocking problems preflight found, ordered so that
// the most consequential one comes first.
//
// Every entry is a complete sentence with the fix in it; the wizard renders them
// in amber under the card and then proceeds. Folding an estimate, a busy port or
// an unknown available-RAM figure into the decision would turn three genuinely
// different situations into the same refusal.
func (r PreflightReport) Diagnostics() []string {
	var diagnostics []string

	if r.HostErr != nil {
		diagnostics = append(diagnostics, "host detection: "+r.HostErr.Error()+
			" (the plan below uses estimates; re-run on the target host for exact figures)")
	}
	if r.PlanErr == nil && r.Memory.OffHeapMB() < core.MinContainerOverheadMB {
		diagnostics = append(diagnostics, fmt.Sprintf(
			"the plan leaves only %d MB of JVM off-heap headroom (the safe minimum is %d MB); "+
				"upgrade the host before adding plugins", r.Memory.OffHeapMB(), core.MinContainerOverheadMB))
	}
	if r.PortIsShared() {
		diagnostics = append(diagnostics, fmt.Sprintf(
			"port %d is already in use; the wizard will publish %d instead",
			r.PortCheck.Requested, r.PortCheck.Recommended))
	}
	if r.PortCheck.ScanExhausted {
		diagnostics = append(diagnostics, fmt.Sprintf(
			"port %d is in use and no free port was found above it; free a port before deploying",
			r.PortCheck.Requested))
	}
	if r.ProbeErr != nil {
		diagnostics = append(diagnostics, fmt.Sprintf(
			"port %d could not be probed, so it is assumed free: %v", core.DefaultPort, r.ProbeErr))
	}
	if r.BedrockProbe.RequestedInUse {
		if r.BedrockProbe.Recommended > 0 {
			diagnostics = append(diagnostics, fmt.Sprintf(
				"bedrock port %d is already in use; %d is free if you enable Bedrock support",
				r.BedrockProbe.Requested, r.BedrockProbe.Recommended))
		} else {
			diagnostics = append(diagnostics, fmt.Sprintf(
				"bedrock port %d is already in use and no alternative was found; Bedrock clients will not "+
					"reach the server", r.BedrockProbe.Requested))
		}
	}
	if r.BedrockProbeErr != nil {
		diagnostics = append(diagnostics, fmt.Sprintf(
			"bedrock port %d could not be probed, so it is assumed free: %v", r.BedrockPort, r.BedrockProbeErr))
	}
	return diagnostics
}

// collectPreflight performs the host probes of step 1.
//
// It is the only impure part of preflight, and it never returns an error: it
// records what failed into the report so the pure decision above can weigh every
// finding together instead of short-circuiting on the first one.
//
// The memory plan is computed first and, when it fails, the remaining probes are
// skipped. That ordering is a user-visible promise: a 1 GiB VPS is refused in
// milliseconds, without waiting for a Docker socket timeout or a port scan, and
// without any network traffic.
func collectPreflight(ctx context.Context, baseDir string) PreflightReport {
	report := PreflightReport{BaseDir: baseDir}

	host, err := readHostInfo()
	report.Host = host
	report.HostErr = err
	report.Measured = err == nil

	// Plan against the measured (or estimated) total. The error is kept, not
	// returned: Blocking turns it into the refusal message.
	report.Memory, report.PlanErr = core.PlanMemory(host.TotalMemoryMB)
	if report.PlanErr != nil {
		return report
	}

	report.PortCheck, report.ProbeErr = infra.CheckMinecraftPort(core.DefaultPort)

	report.BedrockPort = core.DefaultBedrockPort
	report.BedrockProbe, report.BedrockProbeErr = infra.CheckGeyserPort(core.DefaultBedrockPort)

	report.DockerErr = probeDocker(ctx)
	return report
}

// renderPreflight renders the step-1 card: hardware, the derived memory budget
// and the ports, each line labelled with the same vocabulary the dashboard uses.
//
// The card always renders, including on the refusal path, so a blocking report is
// visibly a red version of a healthy one rather than a different screen.
func renderPreflight(report PreflightReport) string {
	var body strings.Builder

	cores := report.Host.CPUCores
	if cores <= 0 {
		cores = 1
	}
	body.WriteString(kvLine("CPU", fmt.Sprintf("%d vtCPU", cores)))
	body.WriteString("\n")

	if report.Measured {
		body.WriteString(kvLine("RAM", fmt.Sprintf("%d MB total %s %d MB available to the kernel",
			report.Host.TotalMemoryMB, GlyphDot, report.Host.AvailableMemoryMB)))
	} else {
		body.WriteString(kvLine("RAM", fmt.Sprintf("~%d MB (estimated %s %d MB available)",
			report.Host.TotalMemoryMB, GlyphDot, report.Host.AvailableMemoryMB)))
	}

	if report.PlanErr != nil {
		body.WriteString("\n")
		body.WriteString(Theme.Error.Render(fmt.Sprintf("%s no memory plan: %v", GlyphCross, report.PlanErr)))
	} else {
		body.WriteString("\n")
		body.WriteString(kvLine("HEAP", fmt.Sprintf("%d MB  %s  %d MB container limit %s %d MB off-heap",
			report.Memory.HeapMB, GlyphDivider, report.Memory.ContainerLimitMB, GlyphDot, report.Memory.OffHeapMB())))
		body.WriteString("\n")
		body.WriteString(kvLine("PORT", fmt.Sprintf("%d (java, %s)  %s  %d (bedrock, %s)",
			report.EffectivePort(), portVerdict(report), GlyphDivider, report.BedrockPort, bedrockVerdict(report))))
	}

	diagnostics := report.Diagnostics()
	if len(diagnostics) > 0 {
		for _, diagnostic := range diagnostics {
			body.WriteString("\n")
			body.WriteString(Theme.Warning.Render(GlyphBullet + " " + diagnostic))
		}
	}

	if report.BaseDir != "" {
		body.WriteString("\n")
		body.WriteString(kvLine("DEPLOY", report.BaseDir))
	}

	return Card("Host preflight", body.String())
}

// renderRefusal renders the crimson diagnostic that explains why the wizard
// stopped, plus the concrete remedy for each blocker.
func renderRefusal(report PreflightReport) string {
	var body strings.Builder
	body.WriteString(Theme.Error.Render(GlyphCross + " This host cannot run the server yet. Nothing was changed."))

	if report.PlanErr != nil {
		body.WriteString("\n\n")
		body.WriteString(GlyphPointer + " memory: " + report.PlanErr.Error())
		body.WriteString("\n")
		body.WriteString(Theme.Hint.Render("  A Minecraft JVM needs about 1 GiB of heap plus ~400 MB of off-heap " +
			"memory, and the kernel needs room above that. Upgrade the VPS, or run the server elsewhere."))
	}
	if report.DockerErr != nil {
		body.WriteString("\n\n")
		body.WriteString(GlyphPointer + " docker: " + report.DockerErr.Error())
		body.WriteString("\n")
		body.WriteString(Theme.Hint.Render("  Start the daemon:   sudo systemctl start docker"))
		body.WriteString("\n")
		body.WriteString(Theme.Hint.Render("  Allow your user:    sudo usermod -aG docker $USER"))
		body.WriteString("\n")
		body.WriteString(Theme.Hint.Render("  Then log out and back in (a new SSH session) and re-run mcbox."))
	}

	return Card("Preflight failed", body.String())
}

// portVerdict phrases the Java port situation for the card.
func portVerdict(report PreflightReport) string {
	switch {
	case report.ProbeErr != nil:
		return "unprobed"
	case report.PortIsShared():
		return fmt.Sprintf("in use, publishing %d", report.PortCheck.Recommended)
	case report.PortCheck.ScanExhausted:
		return "in use, no alternative"
	default:
		return "free"
	}
}

// bedrockVerdict phrases the Bedrock port situation for the card.
func bedrockVerdict(report PreflightReport) string {
	switch {
	case report.BedrockProbeErr != nil:
		return "unprobed"
	case report.BedrockProbe.RequestedInUse && report.BedrockProbe.Recommended > 0:
		return fmt.Sprintf("in use, %d free", report.BedrockProbe.Recommended)
	case report.BedrockProbe.RequestedInUse:
		return "in use"
	default:
		return "free"
	}
}

// kvLine renders one "LABEL  value" row of a card with a fixed-width label so the
// values line up down the page.
func kvLine(label, value string) string {
	return Theme.Subtitle.Render(fmt.Sprintf("%-7s", label)) + Theme.Body.Render(value)
}

// -----------------------------------------------------------------------------
// Step 2: core and version (pure option builders, thin form runner)
// -----------------------------------------------------------------------------

// coreOptions returns the cores the wizard offers, Paper first because it is the
// default and the best-supported choice.
// coreOptions converts the supported cores into select options.
//
// Labels are short (forms.go) — the long "best performance, plugin support,
// updates itself" tail wrapped in narrow terminals and broke huh's inline redraw.
// That explanation moved into the field Description.
func coreOptions() []huh.Option[string] {
	return []huh.Option[string]{
		huh.NewOption("Paper (recommended)", string(core.CorePaper)),
		huh.NewOption("Purpur (Paper fork)", string(core.CorePurpur)),
		huh.NewOption("Vanilla (no plugins)", string(core.CoreVanilla)),
	}
}

// versionOptions converts API versions into select options, newest first.
//
// Only stable releases are offered: showing a snapshot in the setup wizard's
// default list is how a first-time operator ends up hosting a broken world.
func versionOptions(versions []infra.PaperVersion) []huh.Option[string] {
	options := make([]huh.Option[string], 0, len(versions)+1)
	for _, version := range versions {
		name := strings.TrimSpace(version.Version)
		if !version.Stable || name == "" {
			continue
		}
		options = append(options, huh.NewOption(name, name))
	}
	// The itzg image resolves "LATEST" itself, which keeps working after a new
	// Minecraft release even when mcbox's list is stale.
	options = append(options, huh.NewOption("LATEST   always the newest release", core.DefaultMCVersion))
	return options
}

// preselectVersion picks the version the select starts on: the caller's current
// choice when it is a concrete release, otherwise the newest stable one.
func preselectVersion(versions []infra.PaperVersion, current string) string {
	trimmed := strings.TrimSpace(current)
	if trimmed != "" && trimmed != core.DefaultMCVersion {
		return trimmed
	}
	for _, version := range versions {
		if name := strings.TrimSpace(version.Version); version.Stable && name != "" {
			return name
		}
	}
	return core.DefaultMCVersion
}

// loadVersions queries the PaperMC API and degrades to the built-in list.
//
// The error is reported as a warning by the caller and never aborts the wizard:
// an unreachable API must not stop somebody from creating a server.
func loadVersions(ctx context.Context) ([]infra.PaperVersion, error) {
	return infra.NewPaperVersionClient().ListVersions(ctx)
}

// -----------------------------------------------------------------------------
// Step 3: features (pure key <-> config mapping)
// -----------------------------------------------------------------------------

// Stable keys of the feature MultiSelect. They are part of the contract: tests
// and any future non-interactive path address features by these strings, never by
// their (translatable) labels.
const (
	FeatureOnlineMode = "online-mode"
	FeatureWhitelist  = "whitelist"
	FeatureGeyser     = "geyser"
	FeatureAikar      = "aikar"
)

// featureOption describes one selectable feature.
type featureOption struct {
	// Key is the stable identifier (see the Feature* constants).
	Key string
	// Label is what the operator reads.
	Label string
	// NeedsPluginCore marks features that require a plugin-capable core:
	// GeyserMC and Floodgate are plugins, so Vanilla cannot load them.
	NeedsPluginCore bool
	// Informational marks a feature that is already on unconditionally. It is
	// offered so the operator can see and confirm it, but selecting it changes
	// nothing (see applyFeatures).
	Informational bool
}

// allFeatures lists every feature in presentation order.
//
// Aikar's flags are generated unconditionally by core.BuildComposeDocument
// (USE_AIKAR_FLAGS is always emitted), so that entry is informational: turning it
// off would require editing the generator, and pretending in the UI that it is
// switchable would be a lie.
//
// Labels stay under maxOptionLabelLen (forms.go) so a MultiSelect never wraps: a
// wrapped label is what made huh's inline redraw leave stale rows behind. The
// explanation of what each one does lives in the field Description.
var allFeatures = []featureOption{
	{Key: FeatureOnlineMode, Label: "Require Mojang auth (online-mode)"},
	{Key: FeatureWhitelist, Label: "Whitelist (approved players only)"},
	{Key: FeatureGeyser, Label: "Bedrock support (Geyser + Floodgate)", NeedsPluginCore: true},
	{Key: FeatureAikar, Label: "Aikar flags (always applied)", Informational: true},
}

// defaultFeatures returns the features a fresh server starts with: Mojang
// authentication on (matching core.DefaultServerConfig) and nothing else.
func defaultFeatures() []string {
	return []string{FeatureOnlineMode}
}

// featureSet turns a selection into a lookup set. Unknown keys are kept so
// callers can report them instead of dropping them silently.
func featureSet(selected []string) map[string]bool {
	set := make(map[string]bool, len(selected))
	for _, key := range selected {
		set[strings.ToLower(strings.TrimSpace(key))] = true
	}
	return set
}

// unsupportedFeatures returns the selected features the given core cannot run, in
// presentation order. Vanilla has no plugin loader, so GeyserMC and Floodgate
// cannot be installed on it at all.
//
// The option is filtered out of the form *and* rejected here: filtering keeps the
// trap off the screen, and rejecting keeps a programmatic caller from smuggling
// it past core.Validate five questions later.
func unsupportedFeatures(coreType core.CoreType, selected []string) []featureOption {
	set := featureSet(selected)
	unsupported := make([]featureOption, 0, len(allFeatures))
	for _, feature := range allFeatures {
		if !feature.NeedsPluginCore || !set[feature.Key] {
			continue
		}
		if !coreType.PluginCapable() {
			unsupported = append(unsupported, feature)
		}
	}
	return unsupported
}

// availableFeatures returns the feature options the given core may offer. The ones
// it cannot support are removed from the list instead of being left in as traps.
func availableFeatures(coreType core.CoreType) []featureOption {
	available := make([]featureOption, 0, len(allFeatures))
	for _, feature := range allFeatures {
		if feature.NeedsPluginCore && !coreType.PluginCapable() {
			continue
		}
		available = append(available, feature)
	}
	return available
}

// featureOptions converts the available features into MultiSelect options.
func featureOptions(coreType core.CoreType) []huh.Option[string] {
	features := availableFeatures(coreType)
	options := make([]huh.Option[string], 0, len(features))
	for _, feature := range features {
		options = append(options, huh.NewOption(feature.Label, feature.Key))
	}
	return options
}

// applyFeatures maps the operator's selection onto a ServerConfig.
//
// The mapping is total: every field the wizard owns is assigned, so an empty
// selection yields the documented safe defaults instead of inheriting whatever
// happened to be in the struct. It is also strict: a feature this core cannot run
// is an error rather than something to drop quietly, because silently ignoring a
// ticked box is how people end up with a server that does not do what the screen
// promised.
//
// Aikar's flags are accepted in the selection and apply nothing: the compose
// generator always emits USE_AIKAR_FLAGS=true, so that option exists to confirm
// the fact, and selecting it cannot conflict with the generated file.
func applyFeatures(cfg core.ServerConfig, selected []string) (core.ServerConfig, error) {
	if unsupported := unsupportedFeatures(cfg.CoreType, selected); len(unsupported) > 0 {
		keys := make([]string, 0, len(unsupported))
		for _, feature := range unsupported {
			keys = append(keys, feature.Key)
		}
		return cfg, fmt.Errorf("feature %q cannot run on the %q core: Bedrock support needs GeyserMC/Floodgate, "+
			"which are plugins, and %q has no plugin loader; switch the core to paper or purpur, or drop the feature",
			strings.Join(keys, ", "), cfg.CoreType, cfg.CoreType)
	}

	set := featureSet(selected)
	mapped := cfg
	mapped.OnlineMode = set[FeatureOnlineMode]
	mapped.Whitelist = set[FeatureWhitelist]
	mapped.EnableGeyser = set[FeatureGeyser]

	if mapped.EnableGeyser {
		if mapped.BedrockPort == 0 {
			mapped.BedrockPort = core.DefaultBedrockPort
		}
		// Offline mode plus Geyser would let an unauthenticated Bedrock client
		// claim any Java username, so the wizard never ships that pair.
		if !mapped.OnlineMode {
			return cfg, fmt.Errorf("bedrock support requires online-mode: GeyserMC in offline mode lets an " +
				"unauthenticated client join under any username; keep online-mode enabled or disable Bedrock support")
		}
	}
	return mapped, nil
}

// -----------------------------------------------------------------------------
// Step 4: world source (pure path validation)
// -----------------------------------------------------------------------------

// The two values of the world-source select.
const (
	WorldSourceFresh  = "fresh"
	WorldSourceImport = "import"
)

// maxImportCandidates caps how many zips the picker offers. A /root directory full
// of archives must not produce a 400-line menu.
const maxImportCandidates = 8

// importSearchDirs returns the directories scanned for world archives, de-duped
// and in a stable order.
//
// The documented locations are the current working directory (where an operator
// running mcbox by hand usually keeps the archive) and /root (where an upload
// lands on a VPS). On Windows /root does not exist, which is fine:
// scanImportCandidates tolerates unreadable directories and simply offers fewer
// candidates, and the manual path input is always available.
func importSearchDirs(extraDirs ...string) []string {
	dirs := make([]string, 0, len(extraDirs)+2)
	if workingDir, err := os.Getwd(); err == nil {
		dirs = append(dirs, workingDir)
	}
	dirs = append(dirs, "/root")
	dirs = append(dirs, extraDirs...)

	seen := make(map[string]bool, len(dirs))
	unique := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		unique = append(unique, trimmed)
	}
	return unique
}

// scanImportCandidates lists world archives in the given directories.
//
// A directory that cannot be read is skipped, not reported: the picker's job is to
// offer what exists, and on a Windows developer machine /root never does.
// Candidates are de-duplicated by path and capped at maxImportCandidates.
func scanImportCandidates(dirs []string) []infra.CandidateZip {
	candidates := make([]infra.CandidateZip, 0, maxImportCandidates)
	seen := make(map[string]bool)
	for _, dir := range dirs {
		found, err := infra.ScanCandidateZips(dir)
		if err != nil {
			continue // unreadable or missing: offer fewer candidates and move on
		}
		for _, candidate := range found {
			if seen[candidate.Path] {
				continue
			}
			seen[candidate.Path] = true
			candidates = append(candidates, candidate)
			if len(candidates) >= maxImportCandidates {
				return candidates
			}
		}
	}
	return candidates
}

// WorldPathError is a validation failure of a world archive path.
type WorldPathError struct {
	// Path is the value the operator supplied.
	Path string
	// Reason explains, in one clause, what is wrong with it.
	Reason string
}

// Error implements error.
func (e *WorldPathError) Error() string {
	return fmt.Sprintf("world archive %q is not usable: %s", e.Path, e.Reason)
}

// validateWorldZipPath checks that a chosen path is an existing regular file
// ending in .zip.
//
// It is deliberately strict about nothing else: whether the archive really
// contains a loadable world is decided by infra.ImportWorldZip, which validates
// level.dat after extracting. Opening the zip here would duplicate that rule and
// make a half-written upload fail at the wrong moment.
func validateWorldZipPath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return &WorldPathError{Path: trimmed, Reason: "the path is empty: enter the path of a .zip world archive"}
	}
	if !strings.EqualFold(filepath.Ext(trimmed), ".zip") {
		ext := filepath.Ext(trimmed)
		if ext == "" {
			ext = "no extension"
		}
		return &WorldPathError{Path: trimmed, Reason: fmt.Sprintf(
			"expected a .zip archive, got %s (a world exports as a zip; .tar.gz backups are restored from the dashboard)", ext)}
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &WorldPathError{Path: trimmed, Reason: "no such file (upload it first, and remember that paths on Linux are case-sensitive)"}
		}
		return &WorldPathError{Path: trimmed, Reason: fmt.Sprintf("cannot read it: %v", err)}
	}
	if info.IsDir() {
		return &WorldPathError{Path: trimmed, Reason: "it is a directory; archive the world folder as a .zip first"}
	}
	if !info.Mode().IsRegular() {
		return &WorldPathError{Path: trimmed, Reason: "it is not a regular file"}
	}
	return nil
}

// chooseWorldSource validates a selection: the fresh-world choice needs nothing,
// an import needs a usable archive path, which is returned absolute.
func chooseWorldSource(source, zipPath string) (resolvedZip string, imported bool, err error) {
	switch source {
	case WorldSourceImport:
		if err := validateWorldZipPath(zipPath); err != nil {
			return "", false, err
		}
		absolute, absErr := filepath.Abs(strings.TrimSpace(zipPath))
		if absErr != nil {
			return "", false, fmt.Errorf("resolving world archive %q: %w", zipPath, absErr)
		}
		return absolute, true, nil
	case WorldSourceFresh, "":
		return "", false, nil
	default:
		return "", false, fmt.Errorf("unknown world source %q (want %q or %q)", source, WorldSourceFresh, WorldSourceImport)
	}
}

// -----------------------------------------------------------------------------
// Step 5a: the final configuration (pure builder)
// -----------------------------------------------------------------------------

// wizardAnswers is the raw collection of the operator's answers, before they are
// turned into a validated core.ServerConfig.
//
// Keeping the answers separate from the config is what makes step 5 testable: a
// test can build answers directly and assert on buildServerConfig, and the form
// callbacks stay one-liners.
type wizardAnswers struct {
	Config       core.ServerConfig
	Features     []string
	WorldSource  string
	WorldZipPath string
}

// buildServerConfig assembles and validates the configuration the wizard deploys.
//
// This is the single place where answers become a core.ServerConfig, and it is
// pure: the host's total RAM is passed in, not read. It guarantees the two
// invariants the rest of the program relies on: the heap comes from
// WithSafeMemory (never hand-written), and the result passes Validate before
// anything is written to disk or handed to Docker.
func buildServerConfig(answers wizardAnswers, hostTotalMB int) (core.ServerConfig, error) {
	cfg, err := applyFeatures(answers.Config, answers.Features)
	if err != nil {
		return core.ServerConfig{}, err
	}

	cfg, err = cfg.WithSafeMemory(hostTotalMB)
	if err != nil {
		return core.ServerConfig{}, fmt.Errorf("%w: %w", ErrPreflightFailed, err)
	}

	zipPath, imported, err := chooseWorldSource(answers.WorldSource, answers.WorldZipPath)
	if err != nil {
		return core.ServerConfig{}, err
	}
	cfg.WorldZipPath = zipPath
	if imported && strings.TrimSpace(cfg.DataDir) == "" {
		// The import needs somewhere to land even when the caller left DataDir
		// alone; Normalize would fill it in during Validate, which is too late.
		cfg.DataDir = core.DefaultDataDir
	}

	if err := cfg.Validate(); err != nil {
		return core.ServerConfig{}, fmt.Errorf("the answers do not form a deployable configuration: %w", err)
	}
	return cfg, nil
}

// -----------------------------------------------------------------------------
// Step 5b: deployment health (pure decision)
// -----------------------------------------------------------------------------

// jvmStartupMarks are the log fragments the itzg image prints once the world is
// loaded and players may connect. The image itself waits for "Done (" before it
// reports healthy, so mcbox uses the same marker.
var jvmStartupMarks = []string{"Done (", "Done!"}

// jvmFailureMarks are log fragments that mean the JVM died or refused to start,
// whatever the container state says at the moment of sampling.
var jvmFailureMarks = []string{
	"OutOfMemoryError",
	"out of memory",
	"Killed",
	`Exception in thread "main"`,
	"Failed to start the minecraft server",
}

// detectStartup is the "did it start?" decision, kept pure so the health window
// can be exercised without Docker.
//
// Contract (the caller's error handling depends on it):
//   - a JVM failure marker in the tail wins over everything: a server that
//     crashed is not "started" merely because an earlier start once succeeded;
//   - a completed startup marker means started;
//   - a running container that has not printed the marker yet is still starting,
//     which is neither started nor crashed, so the window keeps waiting;
//   - exited, dead, restarting and vanished containers are crashes, because a
//     healthy Minecraft server never exits, dies or restarts on its own;
//   - a zero ContainerStatus (RunState "", i.e. "nobody looked yet") is never a
//     crash: it means the caller has no state to judge from.
func detectStartup(tail []string, status infra.ContainerStatus) (started bool, crashed bool) {
	if tailHasAny(tail, jvmFailureMarks) {
		return false, true
	}
	if tailHasAny(tail, jvmStartupMarks) {
		return true, false
	}

	switch status.State {
	case "":
		// Nobody has inspected the container yet, so the log is the only
		// evidence there is, and "no marker yet" is not a failure.
		return false, false
	case infra.ContainerStateRunning:
		// Running past the grace window: the container survived, which is the
		// strongest signal available once the startup marker has scrolled away.
		return true, false
	case infra.ContainerStatePaused, infra.ContainerStateCreated:
		// Paused by an operator, or created but never started. Neither is a
		// crash, and neither proves the server is up.
		return false, false
	default:
		// exited, dead, restarting, not_found, and anything a future daemon
		// invents.
		return false, true
	}
}

// tailHasAny reports whether any line of tail contains one of the fragments.
// Matching is case-sensitive on purpose: the fragments are the image's and the
// JVM's own strings, and a case-insensitive "killed" would match unrelated prose.
func tailHasAny(tail []string, fragments []string) bool {
	for _, line := range tail {
		for _, fragment := range fragments {
			if strings.Contains(line, fragment) {
				return true
			}
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// Wizard state
// -----------------------------------------------------------------------------

// wizardSteps holds everything one wizard run accumulates. It is not reusable
// across runs: a half-answered wizard must never leak into the next one.
type wizardSteps struct {
	opts WizardOptions
	out  io.Writer
	in   io.Reader

	baseDir     string
	dataDir     string
	composePath string

	answers wizardAnswers
	report  PreflightReport
	hud     *wizardHud
}

// newWizardSteps resolves the paths and prepares the I/O.
func newWizardSteps(opts WizardOptions) (*wizardSteps, error) {
	baseDir, err := resolveBaseDir(opts.BaseDir)
	if err != nil {
		return nil, err
	}
	dataDir, err := resolveDataDir(baseDir, opts.DataDir)
	if err != nil {
		return nil, err
	}

	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	if out == nil {
		return nil, errMissingStdout
	}
	in := opts.Stdin
	if in == nil {
		in = os.Stdin
	}

	cfg := core.DefaultServerConfig()
	if mirror := strings.TrimSpace(opts.MirrorURL); mirror != "" {
		cfg.MirrorURL = mirror
	}
	cfg.DataDir = dataDir

	return &wizardSteps{
		opts:        opts,
		out:         out,
		in:          in,
		baseDir:     baseDir,
		dataDir:     dataDir,
		composePath: filepath.Join(baseDir, core.ComposeFileName),
		answers: wizardAnswers{
			Config:      cfg,
			Features:    defaultFeatures(),
			WorldSource: WorldSourceFresh,
		},
		hud: &wizardHud{out: out},
	}, nil
}

// resolveBaseDir turns the caller's BaseDir into an absolute directory, creating
// it when necessary.
//
// The default is /opt/mcbox because that is where a VPS operator expects an
// appliance to live; %ProgramData%\mcbox keeps the same layout on a Windows
// developer machine. Creating the directory here means a permission problem is
// discovered before the operator answers four questions.
func resolveBaseDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		if location := defaultBaseDir(); location != "" {
			dir = location
		} else {
			dir = "mcbox"
		}
	}

	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving the deployment directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(absolute, deploymentDirPerm); err != nil {
		return "", fmt.Errorf("creating the deployment directory %s: %w (check that your user may write there, "+
			"or pass a different BaseDir)", absolute, err)
	}
	return absolute, nil
}

// defaultBaseDir returns the platform's default deployment directory, or "" when
// neither convention applies.
func defaultBaseDir() string {
	if os.PathSeparator == '\\' {
		if programData := strings.TrimSpace(os.Getenv("ProgramData")); programData != "" {
			return filepath.Join(programData, "mcbox")
		}
		return ""
	}
	return "/opt/mcbox"
}

// resolveDataDir resolves the data directory, defaulting to <BaseDir>/data.
//
// It is created eagerly for the same reason as BaseDir: the compose file bind
// mounts it, and Docker would otherwise create it as root, which then breaks the
// UID/GID alignment this project exists to guarantee.
func resolveDataDir(baseDir, raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		dir = filepath.Join(baseDir, "data")
	}

	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving the data directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(absolute, deploymentDirPerm); err != nil {
		return "", fmt.Errorf("creating the data directory %s: %w (check that your user may write there, "+
			"or pass a different DataDir)", absolute, err)
	}
	return absolute, nil
}

// runForm runs one form against the configured streams and normalises the quit
// case into ErrWizardAborted.
func (s *wizardSteps) runForm(ctx context.Context, form *huh.Form) error {
	if err := runFormFn(ctx, s.in, s.out, form); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return fmt.Errorf("%w: nothing was written and the host is unchanged", ErrWizardAborted)
		}
		return fmt.Errorf("running the setup form: %w", err)
	}
	return nil
}

// -----------------------------------------------------------------------------
// Step 2: ask the core and the version
// -----------------------------------------------------------------------------

// askCore is step 2: choose the core, then the Minecraft version.
func (s *wizardSteps) askCore(ctx context.Context) error {
	chosen := string(s.answers.Config.CoreType)
	coreForm := s.newForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Server core").
			Description(describeOptions(
				"The implementation that runs your world.",
				"",
				"  Paper     best performance, plugin support, self-updating (safe default)",
				"  Purpur    Paper fork with extra gameplay settings",
				"  Vanilla   unmodified Mojang server, no plugins",
			)).
			Options(coreOptions()...).
			Value(&chosen),
	))
	if err := s.runForm(ctx, coreForm); err != nil {
		return err
	}

	coreType, err := core.ParseCoreType(chosen)
	if err != nil {
		return fmt.Errorf("interpreting the chosen core %q: %w", chosen, err)
	}
	s.answers.Config.CoreType = coreType

	// The version list is loaded only now: an unqualified host must never wait
	// for a network timeout, and preflight has already passed by this point.
	versions, versionErr := loadVersions(ctx)
	if versionErr != nil {
		fmt.Fprintln(s.out, Theme.Warning.Render(GlyphBullet+" offline: using built-in list ("+
			strings.Join(strings.Fields(versionErr.Error()), " ")+")"))
	}

	options := versionOptions(versions)
	versionChoice := preselectVersion(versions, s.answers.Config.MCVersion)

	versionForm := s.newForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Minecraft version").
			Description(fmt.Sprintf("%d stable releases listed; pre-releases can be pinned later from the dashboard.",
				countStable(versions))).
			Options(options...).
			Value(&versionChoice).
			Validate(func(value string) error {
				if strings.TrimSpace(value) == "" {
					return errors.New("pick a Minecraft version")
				}
				return nil
			}),
	))
	if err := s.runForm(ctx, versionForm); err != nil {
		return err
	}

	s.answers.Config.MCVersion = versionChoice
	return nil
}

// -----------------------------------------------------------------------------
// Step 3: ask the features
// -----------------------------------------------------------------------------

// askFeatures is step 3. The offered list depends on the core chosen in step 2,
// which is what keeps Vanilla from ever being able to select Geyser.
func (s *wizardSteps) askFeatures(ctx context.Context) error {
	coreType := s.answers.Config.CoreType

	// A core changed since the defaults were seeded (or a caller pre-filled an
	// incompatible selection): drop what this core cannot run so the form cannot
	// present a selection that is impossible to submit.
	selected := make([]string, 0, len(s.answers.Features))
	for _, key := range s.answers.Features {
		if len(unsupportedFeatures(coreType, []string{key})) > 0 {
			continue
		}
		selected = append(selected, key)
	}

	form := s.newForm(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title("Features").
			Description(describeOptions(
				"Space toggles, enter confirms.",
				"",
				"  online-mode   players must own Minecraft (blocks cracked clients)",
				"  whitelist     only approved players may join",
				"  geyser        phone/console clients join via Geyser + Floodgate",
				"  aikar         anti-lag JVM flags — always applied, shown for confirmation",
			)).
			Options(featureOptions(coreType)...).
			Value(&selected),
	))
	if err := s.runForm(ctx, form); err != nil {
		return err
	}

	cfg, err := applyFeatures(s.answers.Config, selected)
	if err != nil {
		return err
	}
	s.answers.Features = selected
	s.answers.Config = cfg
	return nil
}

// -----------------------------------------------------------------------------
// Step 4: ask the world source
// -----------------------------------------------------------------------------

// askWorld is step 4: generate a fresh world or import an archive.
//
// The archive path is validated by the input field's own Validate callback, so a
// typo is caught while the operator is still looking at the field instead of after
// the compose file has been written.
func (s *wizardSteps) askWorld(ctx context.Context) error {
	source := s.answers.WorldSource
	if source == "" {
		source = WorldSourceFresh
	}
	if err := s.askWorldSource(ctx, &source); err != nil {
		return err
	}
	return s.resolveWorldChoice(ctx, source)
}

// askWorldSource asks the fresh-versus-import question.
func (s *wizardSteps) askWorldSource(ctx context.Context, source *string) error {
	description := "A fresh world is safest for a first server; importing replaces whatever is in data/."
	if candidates := scanImportCandidates(importSearchDirs(s.baseDir)); len(candidates) > 0 {
		description = fmt.Sprintf("%d archive(s) already on this host %s pick one on the next screen.",
			len(candidates), GlyphDot)
	}

	return s.runForm(ctx, s.newForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("World").
			Description(description).
			Options(
				huh.NewOption("Generate a fresh world", WorldSourceFresh),
				huh.NewOption("Import a local .zip archive", WorldSourceImport),
			).
			Value(source),
	)))
}

// resolveWorldChoice turns a source selection into answers, collecting and
// validating the archive path when the operator chose to import.
//
// Aborting the path input is not aborting setup: it sends the operator back to the
// source question, where "fresh" is one keypress away. Anything else is final.
func (s *wizardSteps) resolveWorldChoice(ctx context.Context, source string) error {
	for {
		if source != WorldSourceImport {
			s.answers.WorldSource = WorldSourceFresh
			s.answers.WorldZipPath = ""
			return nil
		}

		zipPath := s.answers.WorldZipPath
		pathForm := s.newForm(huh.NewGroup(
			huh.NewInput().
				Title("World archive path").
				Description(s.importDescription()).
				Placeholder(filepath.Join(s.baseDir, "world.zip")).
				Value(&zipPath).
				Validate(validateWorldZipPath),
		))

		err := s.runForm(ctx, pathForm)
		switch {
		case err == nil:
		case errors.Is(err, ErrWizardAborted):
			source = WorldSourceFresh
			if redoErr := s.askWorldSource(ctx, &source); redoErr != nil {
				return redoErr
			}
			continue
		default:
			return err
		}

		absolute, imported, choiceErr := chooseWorldSource(WorldSourceImport, zipPath)
		if choiceErr != nil {
			// Unreachable while Validate mirrors chooseWorldSource, but a future
			// divergence must surface instead of deploying the wrong world.
			return choiceErr
		}
		if !imported {
			s.answers.WorldSource = WorldSourceFresh
			s.answers.WorldZipPath = ""
			return nil
		}
		s.answers.WorldSource = WorldSourceImport
		s.answers.WorldZipPath = absolute
		return nil
	}
}

// importDescription lists the archives that were found so the operator does not
// have to remember a path.
func (s *wizardSteps) importDescription() string {
	searchDirs := importSearchDirs(s.baseDir)
	candidates := scanImportCandidates(searchDirs)
	if len(candidates) == 0 {
		return "No .zip was found under " + strings.Join(searchDirs, " or ") +
			". Type the full path of the archive to import."
	}
	paths := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		paths = append(paths, candidate.Path)
	}
	return "Found: " + strings.Join(paths, ", ")
}

// -----------------------------------------------------------------------------
// Step 5: deploy
// -----------------------------------------------------------------------------

// deploy is step 5: validate, write the compose file, import the world, pull and
// start the container, then watch it until it is healthy or dead.
func (s *wizardSteps) deploy(ctx context.Context) (*WizardResult, error) {
	cfg, err := buildServerConfig(s.answers, s.report.Host.TotalMemoryMB)
	if err != nil {
		return nil, err
	}

	compose, err := core.GenerateCompose(cfg)
	if err != nil {
		return nil, fmt.Errorf("generating %s: %w", core.ComposeFileName, err)
	}
	if err := os.WriteFile(s.composePath, []byte(compose), composeFilePerm); err != nil {
		return nil, fmt.Errorf("writing %s: %w (check that your user may write to %s)",
			s.composePath, err, s.baseDir)
	}
	fmt.Fprintln(s.out, Theme.Success.Render(GlyphCheck+" wrote "+s.composePath))

	importedWorld := false
	if cfg.WorldZipPath != "" {
		result, importErr := infra.ImportWorldZip(cfg.WorldZipPath, cfg.DataDir, cfg.RunAsUID, cfg.RunAsGID)
		if importErr != nil {
			return nil, fmt.Errorf("importing the world archive before starting the server: %w", importErr)
		}
		importedWorld = true
		fmt.Fprintln(s.out, Theme.Success.Render(fmt.Sprintf("%s imported %d files (%d bytes) from %s",
			GlyphCheck, result.FilesExtracted, result.BytesExtracted, cfg.WorldZipPath)))
	}

	docker, err := infra.NewDockerClient()
	if err != nil {
		_ = docker.Close()
		return nil, err
	}
	defer func() {
		_ = docker.Close()
	}()

	if err := s.pullImage(ctx, docker, cfg); err != nil {
		return nil, err
	}
	fmt.Fprintln(s.out, Theme.Subtitle.Render(GlyphDot+" starting the container"))

	if err := docker.Up(ctx, s.composePath); err != nil {
		return nil, fmt.Errorf("starting the container with docker compose: %w", err)
	}

	containerName := cfg.ContainerName()
	if err := s.watchStartup(ctx, docker, containerName); err != nil {
		return nil, err
	}

	return &WizardResult{
		Config:        cfg,
		ComposePath:   s.composePath,
		DataDir:       cfg.DataDir,
		ImportedWorld: importedWorld,
		Port:          cfg.Port,
	}, nil
}

// pullImage pulls the server image, reporting progress on a single rewritten line
// so the wizard does not scroll the terminal away.
// ErrImagePullFailed reports that the server image could not be pulled.
//
// It is a sentinel so the command layer maps it to a clean exit, and so the
// wizard can keep the Docker daemon's raw text out of the final message when the
// bilingual card above has already explained the cause and the fix. Repeating
// `Get "https://registry-1.docker.io/v2/": dial tcp …: i/o timeout` after that
// card adds noise, not information.
var ErrImagePullFailed = errors.New("could not pull the server image")

// pullImage pulls the image the generated compose file references.
//
// The reference is taken from the config, not from core.MinecraftImage: with CN
// acceleration on, the compose file asks for `docker.1ms.run/itzg/…`, and pulling
// the canonical Docker Hub reference instead would defeat the whole feature (and
// then fail at `docker compose up` with an image that was never fetched).
func (s *wizardSteps) pullImage(ctx context.Context, docker *infra.DockerClient, cfg core.ServerConfig) error {
	image, err := cfg.ImageReference()
	if err != nil {
		return err
	}

	fmt.Fprintln(s.out, Theme.Subtitle.Render(GlyphDot+" pulling "+image))
	pullErr := docker.PullImage(ctx, image, func(progress infra.PullProgress) {
		if progress.Percent < 0 {
			s.hud.render(fmt.Sprintf("%s %s", GlyphDot, progress.Status))
			return
		}
		s.hud.render(fmt.Sprintf("%s %s %s", GlyphDot, progress.Status,
			ProgressBar(progress.Percent, ProgressBarWidth)))
	})
	s.hud.finish()
	if pullErr != nil {
		return s.explainPullFailure(pullErr, image, cfg.EnableCNMirror)
	}
	return nil
}

// explainPullFailure prints the diagnosis for a failed pull and returns the error
// the command layer will see.
//
// A network failure is the case that matters: the daemon reports a bare
// `i/o timeout`, which is accurate and completely unactionable, and the operator
// is very often on a Chinese cloud host where Docker Hub is simply unreachable.
// core.DiagnosePullFailure attaches a bilingual mirror-acceleration guide in that
// case, and it is rendered as a card here so the raw daemon text is never the only
// thing on screen.
func (s *wizardSteps) explainPullFailure(pullErr error, image string, cnMode bool) error {
	diagnoses, guide := core.DiagnosePullFailure(pullErr, core.PullFailureOptions{
		Image:    image,
		CNMirror: cnMode,
	})

	var b strings.Builder
	b.WriteString(Card("Image pull failed",
		fmt.Sprintf("%s could not pull %s", GlyphCross, image)))
	for _, diagnosis := range diagnoses {
		b.WriteString("\n")
		b.WriteString(wizardDiagnosisCard(diagnosis))
	}
	fmt.Fprintln(s.out, b.String())

	if guide != "" {
		// The card already carries the guide as ActionableFix; the sentinel keeps
		// the daemon's raw wording out of the one line main() prints at the end.
		return fmt.Errorf("%w: the registry is unreachable from this host "+
			"(mirror guidance above)", ErrImagePullFailed)
	}
	// Not a network problem (a bad tag, a private image): the daemon's message is
	// the actionable part, so keep it in the chain.
	return fmt.Errorf("pulling %s: %w", image, pullErr)
}

// watchStartup follows the container's log for up to wizardHealthWindow and
// decides whether it came up.
//
// The window is a variable so tests can shorten it; production uses 30 s, which is
// long enough for a 2 GiB Paper server to generate a world on a small VPS and
// short enough that a broken deployment fails while the operator is still watching.
func (s *wizardSteps) watchStartup(ctx context.Context, docker *infra.DockerClient, containerName string) error {
	watchCtx, cancel := context.WithTimeout(ctx, wizardHealthWindow)
	defer cancel()

	lines, errs := docker.Logs(watchCtx, containerName, wizardLogTailLines, true)
	tail := make([]string, 0, wizardLogTailCapacity)
	deadline := time.NewTimer(wizardHealthWindow)
	defer deadline.Stop()

	// A Ctrl-C during the health window must not leave the terminal wedged.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)

	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return s.judgeStartup(ctx, docker, containerName, tail)
			}
			tail = appendTail(tail, line.Text, wizardLogTailCapacity)
			s.hud.render(Theme.Hint.Render(line.Text))
			if started, crashed := detectStartup(tail, infra.ContainerStatus{}); started || crashed {
				return s.judgeStartup(ctx, docker, containerName, tail)
			}

		case logErr, ok := <-errs:
			if ok && logErr != nil {
				s.hud.finish()
				return fmt.Errorf("streaming the container log while waiting for the server to start: %w", logErr)
			}

		case <-deadline.C:
			return s.judgeStartup(ctx, docker, containerName, tail)

		case <-signals:
			s.hud.finish()
			return fmt.Errorf("%w: interrupted while waiting for the server to start; "+
				"check progress with `docker logs -f %s`", ErrWizardAborted, containerName)

		case <-watchCtx.Done():
			s.hud.finish()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("%w: %w", ErrWizardAborted, ctxErr)
			}
			return s.judgeStartup(ctx, docker, containerName, tail)
		}
	}
}

// judgeStartup applies detectStartup to the final observation and turns a failure
// into diagnosis cards.
func (s *wizardSteps) judgeStartup(ctx context.Context, docker *infra.DockerClient, containerName string, tail []string) error {
	s.hud.finish()

	status, inspectErr := docker.Inspect(ctx, containerName)
	if inspectErr != nil {
		return fmt.Errorf("reading the state of container %q after the health window: %w", containerName, inspectErr)
	}

	started, crashed := detectStartup(tail, status)
	if started {
		fmt.Fprintln(s.out, Theme.Success.Render(GlyphCheck+" server is up "+GlyphDot+" "+status.StatusText))
		return nil
	}

	if !crashed {
		// Running, but no "Done (" yet: the world is still loading. That is not a
		// failure (reporting it as one is how people redeploy a server that was
		// about to work), but it is not a success either.
		return fmt.Errorf("the server is still starting after %s without printing a startup marker (%s); "+
			"watch it with `docker logs -f %s`", wizardHealthWindow, strings.TrimSpace(status.StatusText), containerName)
	}

	exitCode := status.ExitCode
	if exitCode == 0 {
		// A restart loop reports no final exit code, and an exit with code 0 from
		// a Minecraft server still means it is not running; report 1 so the
		// diagnosis rules never read it as a clean shutdown.
		exitCode = 1
	}
	diagnoses := core.Diagnose(core.CrashInput{ExitCode: exitCode, Logs: strings.Join(tail, "\n")})
	fmt.Fprintln(s.out, renderCrashDiagnoses(containerName, exitCode, diagnoses))
	return fmt.Errorf("the container %q did not stay up (exit code %d): %s",
		containerName, exitCode, wizardDiagnosisSummary(diagnoses))
}

// -----------------------------------------------------------------------------
// Rendering helpers for step 5
// -----------------------------------------------------------------------------

// renderCrashDiagnoses renders the crash diagnosis cards: title, cause, fix and the
// evidence that proves the parser is not guessing.
//
// It is deliberately separate from the dashboard's renderer of the same data: the
// wizard prints once, to a plain writer, and never redraws, so it does not need the
// dashboard's width clamping or evidence trimming.
func renderCrashDiagnoses(containerName string, exitCode int, diagnoses []core.Diagnosis) string {
	var b strings.Builder
	b.WriteString(Card("Container did not start", fmt.Sprintf("%s %s exited with code %d",
		GlyphCross, containerName, exitCode)))

	if len(diagnoses) == 0 {
		b.WriteString("\n")
		b.WriteString(Theme.Warning.Render(GlyphBullet + " no diagnosis rule matched this failure; see the log above"))
		return b.String()
	}

	for _, diagnosis := range diagnoses {
		b.WriteString("\n")
		b.WriteString(wizardDiagnosisCard(diagnosis))
	}
	return b.String()
}

// wizardDiagnosisCard renders one core.Diagnosis as a bordered card.
func wizardDiagnosisCard(diagnosis core.Diagnosis) string {
	style := Theme.Warning
	switch diagnosis.Severity {
	case core.SeverityCritical:
		style = Theme.Error
	case core.SeverityInfo:
		style = Theme.Subtitle
	}

	var body strings.Builder
	body.WriteString(style.Render(diagnosis.Title))
	if diagnosis.Cause != "" {
		body.WriteString("\n")
		body.WriteString(Theme.Body.Render(diagnosis.Cause))
	}
	if diagnosis.ActionableFix != "" {
		body.WriteString("\n")
		body.WriteString(Theme.Accent.Render(GlyphPointer+" ") + Theme.Body.Render(diagnosis.ActionableFix))
	}
	if len(diagnosis.MissingPlugins) > 0 {
		body.WriteString("\n")
		body.WriteString(Theme.Subtitle.Render("missing: " + strings.Join(diagnosis.MissingPlugins, ", ")))
	}
	for _, evidence := range diagnosis.Evidence {
		body.WriteString("\n")
		body.WriteString(Theme.Hint.Render("  " + GlyphDot + " " + evidence))
	}
	return Card(string(diagnosis.Code), body.String())
}

// wizardDiagnosisSummary is the one-line reason carried inside the returned error.
func wizardDiagnosisSummary(diagnoses []core.Diagnosis) string {
	if len(diagnoses) == 0 {
		return "no diagnosis rule matched the captured log"
	}
	return diagnoses[0].Title
}

// -----------------------------------------------------------------------------
// Small helpers
// -----------------------------------------------------------------------------

const (
	// deploymentDirPerm is the mode of the directories the wizard creates.
	deploymentDirPerm os.FileMode = 0o755
	// composeFilePerm is the documented mode of the generated compose file.
	composeFilePerm os.FileMode = 0o644

	// wizardLogTailLines is how much history docker.Logs replays when the wizard
	// subscribes: a container that already crashed must show why.
	wizardLogTailLines = 200
	// wizardLogTailCapacity bounds the diagnosis tail kept in memory.
	wizardLogTailCapacity = 400
)

// wizardHealthWindow is how long step 5 waits for the server to come up. It is a
// variable, not a constant, so tests can shorten it instead of sleeping for 30
// seconds. Production code never assigns to it.
var wizardHealthWindow = 30 * time.Second

// appendTail appends line to tail, keeping at most capacity entries.
func appendTail(tail []string, line string, capacity int) []string {
	if capacity < 1 {
		capacity = 1
	}
	if len(tail) >= capacity {
		tail = tail[len(tail)-capacity+1:]
	}
	return append(tail, line)
}

// countStable counts the stable releases in versions, for the form description.
func countStable(versions []infra.PaperVersion) int {
	count := 0
	for _, version := range versions {
		if version.Stable {
			count++
		}
	}
	return count
}

// wizardHud renders a single self-overwriting status line, so a pull or a log tail
// does not scroll the terminal away.
type wizardHud struct {
	out io.Writer
}

// render writes line after a carriage return and an erase-to-end-of-line, which
// repaints the line in place.
func (h *wizardHud) render(line string) {
	if h == nil || h.out == nil {
		return
	}
	fmt.Fprint(h.out, "\r"+line+"\x1b[K")
}

// finish ends the live line so the next output starts on a fresh row.
func (h *wizardHud) finish() {
	if h == nil || h.out == nil {
		return
	}
	fmt.Fprint(h.out, "\n")
}
