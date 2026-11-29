package main

// The command layer. Everything expensive or interactive lives in internal/ui;
// everything *decided* lives here and is pure so that it can be tested without a
// terminal, a Docker daemon, or a real /opt directory.
//
// Layout of this file:
//
//  1. exit-code contract and sentinels
//  2. route decision (what the bare `mcbox` command does)
//  3. deployment-directory resolution
//  4. deployment detection (filesystem + Docker probes)
//  5. error -> exit code mapping
//  6. `mcbox doctor`: the pure report builder, then the impure collector
//  7. the cobra command tree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
	"github.com/GentleBoyYC/mcbox/internal/ui"
)

// -----------------------------------------------------------------------------
// 1. Exit-code contract
// -----------------------------------------------------------------------------

// Process exit codes. They are part of the interface scripts/install.sh and
// every operator's monitoring rely on, so they are spelled out once here.
const (
	// ExitOK means the tool did its job, including a deliberate quit from a TUI:
	// pressing Q or Ctrl+C is a *successful* interaction, not a failure.
	ExitOK = 0
	// ExitFailure means something genuinely went wrong (Docker is down, a
	// write failed, the dashboard crashed).
	ExitFailure = 1
	// ExitPreflight means the environment cannot satisfy the request at all
	// (host too small, directory not writable, nothing deployed yet, bad flag).
	// It is separate from ExitFailure so that a provisioning script can retry a
	// flaky failure but not a hopeless one.
	ExitPreflight = 2
)

// ErrUserQuit is the sentinel a TUI returns when the operator deliberately
// leaves (Q in the dashboard, Esc in the wizard, Ctrl+C anywhere). It maps to
// ExitOK and is never printed: the whole point is that the SSH session drops
// back to a normal bash prompt with no error text and no stack trace.
var ErrUserQuit = errors.New("user quit")

// ErrPreflight is the sentinel for a request the host cannot satisfy. It maps to
// ExitPreflight. The UI package has its own ErrPreflightFailed; classifyRunError
// translates it, so every caller can test the same sentinel.
var ErrPreflight = errors.New("preflight check failed")

// ErrUsage is the sentinel for a malformed command line (unknown subcommand or
// flag, wrong argument count). It maps to ExitPreflight and is the only error
// that still prints the usage text.
var ErrUsage = errors.New("invalid usage")

// -----------------------------------------------------------------------------
// 2. Route decision
// -----------------------------------------------------------------------------

// RouteMode is what the bare `mcbox` command should do.
type RouteMode int

const (
	// RouteWizard runs the first-run setup wizard.
	RouteWizard RouteMode = iota
	// RouteDashboard opens the management dashboard for an existing deployment.
	RouteDashboard
)

// String renders the route for logs and tests.
func (m RouteMode) String() string {
	switch m {
	case RouteDashboard:
		return "dashboard"
	case RouteWizard:
		return "wizard"
	default:
		return "unknown"
	}
}

// DeploymentState is what the bare `mcbox` command observed before deciding. It
// is a plain value so DecideRoute can be tested against every combination,
// including the ones a real host cannot easily be put into.
type DeploymentState struct {
	// BaseDir is the deployment directory that was probed.
	BaseDir string
	// ComposePath is the docker-compose.yml that was looked for.
	ComposePath string
	// ComposeExists reports a valid (non-empty, service-bearing) compose file.
	ComposeExists bool
	// ContainerName is the container the compose file names, when known.
	ContainerName string
	// ContainerRunning reports a container that is up right now.
	ContainerRunning bool
	// ContainerExists reports a container that exists but may be stopped, in
	// CrashLoopBackOff, or dead.
	ContainerExists bool
	// Err reports that the probe itself failed, so the state above cannot be
	// trusted. It is *not* set for "nothing deployed yet", which is a normal
	// first login, nor for "the Docker daemon is down", which does not change
	// where the deployment lives.
	Err error
}

// DecideRoute inspects the deployment state and returns what to run.
//
// Rules, in order:
//
//  1. A broken probe (state.Err != nil) routes to the wizard. A probe that could
//     not read the deployment directory cannot prove a server exists, and
//     silently opening a dashboard for a server that is not there produces a
//     confusing empty screen; the wizard re-checks and surfaces the error. The
//     caller is responsible for printing state.Err, so the operator is told why.
//  2. A valid docker-compose.yml routes to the dashboard. The compose file is
//     the deployment: it survives a dead container, a stopped daemon and a
//     reboot, so its presence is the strongest possible "this box is managed".
//  3. A running container routes to the dashboard even without a compose file,
//     because there is a live server to manage.
//  4. A container that exists but is not running routes to the wizard. A stopped
//     container is not a deployment to inspect, it is a deployment to redo: the
//     wizard re-checks the host and rewrites the compose file, which is exactly
//     the fresh-deploy path. (When a compose file *does* exist this rule is
//     unreachable, because rule 2 already won.)
//  5. Nothing at all routes to the wizard: the first login.
//
// DecideRoute never panics, including on the zero value.
func DecideRoute(state DeploymentState) RouteMode {
	if state.Err != nil {
		return RouteWizard
	}
	if state.ComposeExists || state.ContainerRunning {
		return RouteDashboard
	}
	return RouteWizard
}

// -----------------------------------------------------------------------------
// 3. Deployment-directory resolution
// -----------------------------------------------------------------------------

const (
	// DefaultOptBaseDir is where a dedicated appliance keeps its deployment. It
	// is preferred when it already exists and is writable, which is the case on
	// a box the installer has prepared.
	DefaultOptBaseDir = "/opt/mcbox"
	// fallbackBaseDirName is the per-user alternative, used when /opt is absent
	// or read-only (a normal user on a shared host, or a dev machine).
	fallbackBaseDirName = ".mcbox"
)

// ResolveBaseDir picks the deployment directory from candidates, which are
// ordered most-preferred first.
//
// The first candidate for which exists reports true wins. When none does, the
// *last* candidate is returned: that is the fallback the caller may create, and
// it is why the last candidate must always be a writable location in the user's
// own home. The function never touches the filesystem itself, so the whole
// preference order is unit-testable.
//
// An empty candidate list yields "". A nil exists function means "nothing
// exists", which degrades to the fallback instead of panicking.
func ResolveBaseDir(candidates []string, exists func(string) bool) string {
	fallback := ""
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		fallback = candidate
		if exists != nil && exists(candidate) {
			return candidate
		}
	}
	return fallback
}

// defaultBaseDirCandidates returns the ordered candidates for this process:
// /opt/mcbox when it already exists, else ~/.mcbox.
//
// The directory is deliberately *not* created here. Creating /opt/mcbox
// requires root, and a routing decision that mutates the filesystem would let a
// failed probe leave a half-built deployment behind; the wizard creates the
// directory once it knows it is going to write something.
func defaultBaseDirCandidates(homeDir string) []string {
	candidates := []string{DefaultOptBaseDir}
	if strings.TrimSpace(homeDir) == "" {
		// No HOME (an unprivileged container, a broken sudo): the relative
		// fallback still works and stays inside the current directory.
		return append(candidates, "."+string(os.PathSeparator)+fallbackBaseDirName)
	}
	return append(candidates, filepath.Join(homeDir, fallbackBaseDirName))
}

// writableDirProbe reports whether path is an existing directory this process can
// write to. It is the stat-heavy half of the resolution above, kept separate so
// the preference order stays pure.
//
// Writability is proven by creating and removing a temporary file rather than by
// inspecting mode bits: mode bits lie about ACLs, container bind mounts and
// root-squashed NFS, which is exactly where a Minecraft deployment lives.
func writableDirProbe(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	probe, err := os.CreateTemp(path, ".mcbox-write-probe-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	closeErr := probe.Close()
	removeErr := os.Remove(name)
	return closeErr == nil && removeErr == nil
}

// resolveBaseDirForProcess resolves the deployment directory for this run: an
// explicit --dir always wins, otherwise /opt/mcbox when usable, else ~/.mcbox.
func resolveBaseDirForProcess(flagDir string) string {
	if trimmed := strings.TrimSpace(flagDir); trimmed != "" {
		return filepath.Clean(trimmed)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = ""
	}
	return ResolveBaseDir(defaultBaseDirCandidates(homeDir), writableDirProbe)
}

// -----------------------------------------------------------------------------
// 4. Deployment detection
// -----------------------------------------------------------------------------

// containerProbeTimeout bounds every Docker probe made from this package. An SSH
// login hook must never stall a terminal because a socket is unreachable.
const containerProbeTimeout = 5 * time.Second

// DetectDeploymentState probes the filesystem, and then Docker, for an existing
// deployment. It is the impure half of DecideRoute and is deliberately not
// exercised by unit tests: everything it decides is decided in DecideRoute.
//
// It never creates BaseDir and never returns a nil-able error value, so the bare
// `mcbox` command can call it unconditionally.
func DetectDeploymentState(ctx context.Context, baseDir string) DeploymentState {
	if ctx == nil {
		ctx = context.Background()
	}
	state := DeploymentState{BaseDir: baseDir}
	if strings.TrimSpace(baseDir) == "" {
		state.Err = errors.New("deployment directory is empty: pass --dir <path> (HOME may be unset in this session)")
		return state
	}

	state.ComposePath = filepath.Join(baseDir, core.ComposeFileName)
	content, readErr := os.ReadFile(state.ComposePath)
	switch {
	case readErr == nil:
		if composeLooksValid(content) {
			state.ComposeExists = true
			deployment := ParseDeploymentCompose(string(content))
			state.ContainerName = deployment.ContainerName
		}
	case errors.Is(readErr, fs.ErrNotExist):
		// Nothing deployed yet: the normal first login, not an error.
	default:
		state.Err = fmt.Errorf("reading %s: %w (check that --dir points at the deployment and that the current user may read it)",
			state.ComposePath, readErr)
		return state
	}

	// A daemon that is down is not a probe error: it changes nothing about where
	// the deployment lives, and reporting it here would send the operator into
	// the wizard on top of a perfectly good compose file. The dashboard and
	// `mcbox doctor` report the dead daemon with an actionable hint instead.
	if dockerErr := infra.DockerAvailable(ctx); dockerErr != nil {
		return state
	}

	if state.ContainerName != "" {
		state.ContainerRunning, state.ContainerExists = inspectContainerState(ctx, state.ContainerName)
		return state
	}
	if state.ComposeExists {
		return state
	}

	// No compose file and no container name: ask the CLI whether any mcbox-managed
	// container is alive. Every container mcbox creates is named "mcbox-*"
	// (core.SanitizeContainerName), so the filter is exact and needs no state file.
	name, exists, running, _ := probeMCBoxContainersViaCLI(ctx)
	state.ContainerName = name
	state.ContainerExists, state.ContainerRunning = exists, running
	return state
}

// inspectContainerState reports whether name is running and whether it exists at
// all. Probe failures degrade to "unknown" (false, false) on purpose: the caller
// has already established Docker is reachable, and one unreadable container must
// not turn into a routing error.
func inspectContainerState(ctx context.Context, name string) (running, exists bool) {
	client, err := infra.NewDockerClient()
	if err != nil {
		return false, false
	}
	defer func() { _ = client.Close() }()

	status, err := client.Inspect(ctx, name)
	if err != nil || status.State == infra.ContainerStateNotFound {
		return false, false
	}
	return status.State == infra.ContainerStateRunning, true
}

// probeMCBoxContainersViaCLI lists mcbox containers through the docker CLI. It is
// the fallback used only when no compose file exists, i.e. when the container
// name is otherwise unknowable; it shells out for the same reason
// infra/docker.go shells out to compose, so that the container runtime's own
// view of the world stays the source of truth.
func probeMCBoxContainersViaCLI(ctx context.Context) (name string, exists, running bool, err error) {
	probeCtx, cancel := context.WithTimeout(ctx, containerProbeTimeout)
	defer cancel()

	// #nosec G204 -- constant program and constant arguments, no user input.
	command := exec.CommandContext(probeCtx, "docker", "ps", "-a",
		"--filter", "name=mcbox-", "--format", "{{.Names}}\t{{.State}}")
	out, err := command.Output()
	if err != nil {
		return "", false, false, fmt.Errorf("listing mcbox containers with the docker CLI: %w", err)
	}

	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 2)
		containerName := strings.TrimSpace(fields[0])
		if containerName == "" {
			continue
		}
		exists = true
		if name == "" {
			name = containerName
		}
		state := ""
		if len(fields) == 2 {
			state = strings.ToLower(strings.TrimSpace(fields[1]))
		}
		if state == string(infra.ContainerStateRunning) {
			return containerName, true, true, nil
		}
	}
	return name, exists, false, nil
}

// composeLooksValid reports whether content is a compose file mcbox can manage.
//
// "Valid" is deliberately weak: non-blank and carrying a top-level services key.
// The point is to reject a zero-byte file left behind by a failed write or a
// directory whose docker-compose.yml is a placeholder, not to re-implement a YAML
// parser. Anything stricter would refuse to manage hand-edited deployments.
func composeLooksValid(content []byte) bool {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return false
	}
	for _, line := range strings.Split(string(trimmed), "\n") {
		if strings.TrimSpace(line) == "services:" {
			return true
		}
	}
	return false
}

// DeploymentInfo is the subset of a generated docker-compose.yml that the
// command layer needs to hand the dashboard a full picture at SSH login.
type DeploymentInfo struct {
	ContainerName string
	// DataDir is the host directory bind-mounted to /data, as written in the
	// file (it may be relative to the directory holding the compose file).
	DataDir string
	// JavaPort is the first published TCP port: the Java Edition port.
	JavaPort int
	// BedrockPort is the published UDP port, zero when Geyser is disabled.
	BedrockPort int
	// CoreType is the raw TYPE value ("PAPER", "PURPUR", "VANILLA").
	CoreType string
	// MCVersion is the raw VERSION value ("LATEST" or a concrete release).
	MCVersion string
	// UID/GID are the values the image chowns /data to; zero when not pinned.
	UID int
	GID int
}

// BedrockEnabled reports whether the deployment publishes the Bedrock port.
func (d DeploymentInfo) BedrockEnabled() bool { return d.BedrockPort > 0 }

// ParseDeploymentCompose extracts the handful of facts the command layer needs
// from a docker-compose.yml.
//
// It is a line scanner, not a YAML parser. The file this tool manages is written
// by core.GenerateCompose with every scalar double-quoted, so keys and values are
// unambiguous; pulling a YAML dependency in for six fields would contradict the
// single-binary, zero-dependency stance of CLAUDE.md §2. Unrecognised lines are
// ignored, so a hand-edited file yields whatever it still contains rather than an
// error.
func ParseDeploymentCompose(content string) DeploymentInfo {
	var info DeploymentInfo
	section := ""

	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Section tracking, so that a list item can be attributed correctly.
		switch line {
		case "environment:":
			section = "environment"
			continue
		case "ports:":
			section = "ports"
			continue
		case "volumes:":
			section = "volumes"
			continue
		case "logging:":
			section = "logging"
			continue
		}

		if strings.HasPrefix(line, "- ") {
			item := strings.TrimPrefix(line, "- ")
			switch section {
			case "ports":
				if host, protocol, ok := parseComposePort(item); ok {
					switch {
					case protocol == infra.ProtocolUDP && info.BedrockPort == 0:
						info.BedrockPort = host
					case info.JavaPort == 0:
						info.JavaPort = host
					}
				}
			case "volumes":
				if hostPath, containerPath, ok := parseComposeVolume(item); ok && containerPath == "/data" {
					info.DataDir = hostPath
				}
			}
			continue
		}

		key := strings.SplitN(line, ":", 2)
		if len(key) != 2 {
			continue
		}
		value := unquoteYAMLScalar(strings.TrimSpace(key[1]))
		switch strings.TrimSpace(key[0]) {
		case "container_name":
			info.ContainerName = value
		case "TYPE":
			info.CoreType = value
		case "VERSION":
			info.MCVersion = value
		case "UID":
			info.UID = atoiOrZero(value)
		case "GID":
			info.GID = atoiOrZero(value)
		}
	}
	return info
}

// parseComposePort parses one short-syntax port mapping ("25565:25565",
// "19132:19132/udp") into its host port and protocol.
func parseComposePort(entry string) (host int, protocol string, ok bool) {
	entry = unquoteYAMLScalar(strings.TrimSpace(entry))
	protocol = infra.ProtocolTCP
	if slash := strings.IndexByte(entry, '/'); slash >= 0 {
		protocol = strings.ToLower(strings.TrimSpace(entry[slash+1:]))
		entry = entry[:slash]
	}
	// The host port is the second-to-last field: "[ip:]host:container".
	parts := strings.Split(entry, ":")
	if len(parts) < 2 {
		return 0, "", false
	}
	host, err := strconv.Atoi(strings.TrimSpace(parts[len(parts)-2]))
	if err != nil || host < 1 || host > 65535 {
		return 0, "", false
	}
	return host, protocol, true
}

// parseComposeVolume parses one short-syntax bind mount ("/opt/mcbox/data:/data",
// "./data:/data:ro") into its host and container paths.
func parseComposeVolume(entry string) (hostPath, containerPath string, ok bool) {
	entry = unquoteYAMLScalar(strings.TrimSpace(entry))
	// The container path always starts with "/", which makes the first ":/" the
	// separator worth trusting even when the host path is absolute.
	index := strings.Index(entry, ":/")
	if index <= 0 {
		return "", "", false
	}
	hostPath = entry[:index]
	containerPath = entry[index+1:]
	if colon := strings.IndexByte(containerPath, ':'); colon >= 0 {
		containerPath = containerPath[:colon] // drop the :ro / :rw mode
	}
	if !strings.HasPrefix(containerPath, "/") {
		return "", "", false
	}
	return hostPath, containerPath, true
}

// unquoteYAMLScalar strips the double quotes core's generator wraps around every
// scalar, and unescapes the three characters its quoter escapes.
func unquoteYAMLScalar(value string) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return value
	}
	inner := value[1 : len(value)-1]
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' || i+1 >= len(inner) {
			b.WriteByte(inner[i])
			continue
		}
		i++
		switch inner[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		default:
			b.WriteByte(inner[i])
		}
	}
	return b.String()
}

// atoiOrZero parses digits, treating anything else as "not set". A compose file
// with a template or an empty UID must degrade to the image default, not fail.
func atoiOrZero(value string) int {
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	return number
}

// readDeployment loads and parses the compose file of an existing deployment.
func readDeployment(baseDir string) (DeploymentInfo, error) {
	composePath := filepath.Join(baseDir, core.ComposeFileName)
	content, err := os.ReadFile(composePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DeploymentInfo{}, fmt.Errorf("%w: no deployment in %s: run `mcbox wizard` first (or pass --dir to point at an existing deployment)",
				ErrPreflight, baseDir)
		}
		return DeploymentInfo{}, fmt.Errorf("%w: reading %s: %v", ErrPreflight, composePath, err)
	}
	if !composeLooksValid(content) {
		return DeploymentInfo{}, fmt.Errorf("%w: %s exists but has no services section: it is not a usable compose file, run `mcbox wizard` to regenerate it",
			ErrPreflight, composePath)
	}
	info := ParseDeploymentCompose(string(content))
	if info.DataDir != "" && !filepath.IsAbs(info.DataDir) {
		info.DataDir = filepath.Join(baseDir, info.DataDir)
	}
	return info, nil
}

// localAddress renders the host:port a player would type into their client.
//
// A UDP "dial" sends no packets: it only asks the kernel's routing table which
// local address would be used to reach the outside world, which is the address a
// remote player needs. On an air-gapped host it fails immediately and loopback is
// the honest answer.
func localAddress(port int) string {
	if port <= 0 {
		return ""
	}
	ip := "127.0.0.1"
	if conn, err := net.Dial("udp", "8.8.8.8:80"); err == nil {
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil && !addr.IP.IsUnspecified() {
			ip = addr.IP.String()
		}
		_ = conn.Close()
	}
	return net.JoinHostPort(ip, strconv.Itoa(port))
}

// publicAddress resolves the address players should actually connect to.
//
// On a cloud VM the interface address is a private VPC address (172.19.0.12),
// which is real-looking and completely unreachable from the internet. Showing it
// in the header sends operators into a support conversation that starts with
// "I gave everyone the IP you showed me". This probes for the public address and
// falls back to the local one with a reason attached.
//
// The probe is bounded by infra.PublicIPProbeTimeout (1.5s) and runs concurrently
// across several endpoints, so the dashboard start is not delayed perceptibly even
// when every endpoint is unreachable.
func publicAddress(ctx context.Context, port int) string {
	if port <= 0 {
		return ""
	}
	local := localAddress(port)

	host, _, err := net.SplitHostPort(local)
	if err != nil {
		return local
	}

	prober := infra.NewPublicIPProber()
	result := infra.ResolvePublicAddress(ctx, prober, host)
	if strings.TrimSpace(result.IP) == "" {
		return local
	}
	return net.JoinHostPort(result.IP, strconv.Itoa(port))
}

// -----------------------------------------------------------------------------
// 5. Error -> exit code mapping
// -----------------------------------------------------------------------------

// classifyRunError normalises whatever a TUI handed back into this package's
// sentinels. Keeping the UI package's error values behind this one function is
// what lets ExitCodeFor stay a pure function of its argument.
//
// This deliberately imports nothing from the TUI stack: every quit signal is
// recognised through bubbletea's context contract, its sentinels or the UI
// package's own sentinels. Reaching into huh would make the command layer depend
// on a form library it never calls, and would drag huh's *test* dependencies
// (xpty, heredoc, udiff, x/exp) into `go mod tidy` for no benefit.
func classifyRunError(err error) error {
	if err == nil {
		return nil
	}
	// A deliberate quit, in every shape the UI layers can produce it. The wizard
	// translates its abort into ui.ErrWizardAborted (keeping huh's sentinel in the
	// chain), the dashboard returns nil for Q/Ctrl+C, and context.Canceled is what
	// a signal-driven shutdown looks like. None of these is a failure, and printing
	// "user aborted" at someone pressing Ctrl+C is the papercut this mapping exists
	// to prevent.
	if errors.Is(err, ErrUserQuit) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, ui.ErrWizardAborted) ||
		errors.Is(err, tea.ErrInterrupted) ||
		errors.Is(err, tea.ErrProgramKilled) {
		return ErrUserQuit
	}
	if errors.Is(err, ErrPreflight) {
		return err
	}
	// The wizard's preflight verdict is the same condition: the host cannot run a
	// Minecraft server as asked, so this is exit 2 rather than a runtime failure.
	if errors.Is(err, ui.ErrPreflightFailed) {
		return fmt.Errorf("%w: %w", ErrPreflight, err)
	}
	// "There is no terminal here" is an environment limitation, not a crash: the
	// TUI itself is fine, this invocation has nowhere to draw it (a pipe, cron, a
	// `mcbox` call from a script). Exit 2 says "cannot do that here", which is what
	// a wrapper script needs, and the sentinel carries the actionable hint.
	if errors.Is(err, ui.ErrNoTerminal) {
		return fmt.Errorf("%w: %w (run `mcbox doctor` for the non-interactive path)",
			ErrPreflight, err)
	}
	return err
}

// ExitCodeFor maps the error returned by a command (or by a UI run) to the
// process exit code.
//
//	0  no error, or a deliberate quit (Q / Ctrl+C)
//	2  preflight or usage: the host, the arguments or the requested action cannot
//	   work as asked
//	1  everything else
func ExitCodeFor(err error) int {
	if err == nil {
		return ExitOK
	}
	classified := classifyRunError(err)
	switch {
	case classified == nil, errors.Is(classified, ErrUserQuit):
		return ExitOK
	case errors.Is(classified, ErrPreflight), errors.Is(classified, ErrUsage):
		return ExitPreflight
	default:
		return ExitFailure
	}
}

// -----------------------------------------------------------------------------
// 6. mcbox doctor
// -----------------------------------------------------------------------------

// DoctorStatus is the verdict of one diagnostic line.
type DoctorStatus int

const (
	// DoctorOK means the check passed.
	DoctorOK DoctorStatus = iota
	// DoctorWarn means something is odd but the deployment can still work.
	DoctorWarn
	// DoctorBlocking means the deployment cannot work until this is fixed.
	DoctorBlocking
	// DoctorUnknown means the probe itself failed, so no claim is made.
	DoctorUnknown
)

// String renders the status as the short tag doctor prints.
func (s DoctorStatus) String() string {
	switch s {
	case DoctorOK:
		return "ok"
	case DoctorWarn:
		return "warn"
	case DoctorBlocking:
		return "FAIL"
	default:
		return "?"
	}
}

// DoctorCheck is one line of the `mcbox doctor` report.
type DoctorCheck struct {
	// Section groups related checks; a header is printed when it changes.
	Section string
	// Label names the thing being checked ("memory", "java port 25565").
	Label string
	// Value is the human-readable result.
	Value string
	// Status is the verdict.
	Status DoctorStatus
	// Hint explains how to fix a warn/FAIL, and is empty otherwise.
	Hint string
}

// DoctorState is the synthetic input to BuildDoctorReport: every probe is already
// resolved, so the report logic stays pure and testable on any machine.
type DoctorState struct {
	// BaseDir is the deployment directory that was inspected.
	BaseDir string
	// DeployDirErr reports that the deployment directory could not be read.
	DeployDirErr error
	// DeployEntries lists the deployment directory contents (names only).
	DeployEntries []string
	// ComposeExists reports a valid docker-compose.yml.
	ComposeExists bool
	// DataDirExists reports that the bind-mounted world directory is present.
	DataDirExists bool
	// DataDir is the host path bind-mounted to /data.
	DataDir string

	// HostTotalMB/HostAvailableMB/CPUCores are the host's physical resources.
	HostTotalMB     int
	HostAvailableMB int
	CPUCores        int
	// HostErr reports that a host figure is an estimate rather than a measurement.
	HostErr error

	// JavaPort and BedrockPort are the ports doctor checks.
	JavaPort    int
	BedrockPort int
	// BedrockEnabled reports that the deployment publishes the Bedrock port.
	BedrockEnabled bool
	// JavaPortInUse / BedrockPortInUse report an occupied port.
	JavaPortInUse    bool
	BedrockPortInUse bool
	// JavaPortErr / BedrockPortErr report a probe failure (nil when successful).
	JavaPortErr    error
	BedrockPortErr error

	// DockerErr is nil when the daemon answered.
	DockerErr error
	// ContainerName is the container the deployment names.
	ContainerName string
	// ContainerExists reports that the container is present.
	ContainerExists bool
	// ContainerState is the docker lifecycle state ("running", "exited", ...).
	ContainerState string
	// ContainerStatusText is docker's own one-line summary.
	ContainerStatusText string
	// ContainerHealth is "", "healthy", "unhealthy" or "starting".
	ContainerHealth string
}

// BuildDoctorReport turns a resolved DoctorState into the ordered report lines
// plus a blocking verdict.
//
// "Blocking" means the deployment cannot work as asked; that is what drives the
// exit code. Warnings are shown but do not fail the command, because an operator
// SSHing in to ask "why is my server broken" must not be told "healthy" when the
// host is too small — and must still get a 0 when the only oddity is cosmetic.
func BuildDoctorReport(state DoctorState) (checks []DoctorCheck, blocking bool) {
	add := func(check DoctorCheck) {
		checks = append(checks, check)
		if check.Status == DoctorBlocking {
			blocking = true
		}
	}

	// --- Host ---------------------------------------------------------------
	const hostSection = "Host"

	switch {
	case state.HostTotalMB <= 0:
		add(DoctorCheck{
			Section: hostSection, Label: "memory", Status: DoctorBlocking,
			Value: "could not be read",
			Hint:  "mcbox reads /proc/meminfo on Linux; on another OS the figure is an estimate. Run doctor on the target host.",
		})
	case state.HostTotalMB < core.MinHostMemoryMB:
		add(DoctorCheck{
			Section: hostSection, Label: "memory", Status: DoctorBlocking,
			Value: fmt.Sprintf("%d MB total (%d MB available), below the %d MB minimum",
				state.HostTotalMB, state.HostAvailableMB, core.MinHostMemoryMB),
			Hint: fmt.Sprintf("a JVM needs ~%d MB of heap plus ~%d MB of off-heap memory before the kernel gets its share; upgrade the VPS or run Minecraft elsewhere",
				core.MinMinecraftMemoryMB, core.ContainerOverheadMB),
		})
	default:
		add(DoctorCheck{
			Section: hostSection, Label: "memory", Status: DoctorOK,
			Value: fmt.Sprintf("%d MB total, %d MB available", state.HostTotalMB, state.HostAvailableMB),
		})
	}

	if plan, err := core.PlanMemory(state.HostTotalMB); err != nil {
		add(DoctorCheck{
			Section: hostSection, Label: "memory plan", Status: DoctorBlocking,
			Value: "no safe plan exists for this host",
			Hint:  err.Error(),
		})
	} else {
		add(DoctorCheck{
			Section: hostSection, Label: "memory plan", Status: DoctorOK,
			Value: fmt.Sprintf("heap %d MB, container limit %d MB (off-heap headroom %d MB)",
				plan.HeapMB, plan.ContainerLimitMB, plan.OffHeapMB()),
		})
	}

	cpuStatus := DoctorOK
	cpuValue := fmt.Sprintf("%d logical cores", state.CPUCores)
	cpuHint := ""
	if state.CPUCores <= 0 {
		cpuStatus, cpuValue = DoctorUnknown, "could not be read"
		cpuHint = "runtime.NumCPU() returned nothing, which should be impossible; report this as a bug"
	}
	add(DoctorCheck{Section: hostSection, Label: "cpu", Status: cpuStatus, Value: cpuValue, Hint: cpuHint})

	// --- Ports --------------------------------------------------------------
	const portSection = "Ports"

	switch {
	case state.JavaPortErr != nil:
		add(DoctorCheck{
			Section: portSection, Label: fmt.Sprintf("java port %d", state.JavaPort), Status: DoctorUnknown,
			Value: "could not be probed",
			Hint:  state.JavaPortErr.Error(),
		})
	case state.JavaPortInUse && state.ComposeExists:
		add(DoctorCheck{
			Section: portSection, Label: fmt.Sprintf("java port %d", state.JavaPort), Status: DoctorWarn,
			Value: "in use",
			Hint:  "expected while your own server is running; it is only a problem if something else owns the port",
		})
	case state.JavaPortInUse:
		add(DoctorCheck{
			Section: portSection, Label: fmt.Sprintf("java port %d", state.JavaPort), Status: DoctorBlocking,
			Value: "in use by another process",
			Hint:  "stop the process holding it (`ss -lunp | grep 25565`), or pick a different port in the wizard",
		})
	default:
		add(DoctorCheck{
			Section: portSection, Label: fmt.Sprintf("java port %d", state.JavaPort), Status: DoctorOK,
			Value: "free",
		})
	}

	bedrockLabel := fmt.Sprintf("bedrock port %d", state.BedrockPort)
	switch {
	case state.BedrockPortErr != nil:
		add(DoctorCheck{
			Section: portSection, Label: bedrockLabel, Status: DoctorUnknown,
			Value: "could not be probed",
			Hint:  state.BedrockPortErr.Error(),
		})
	case state.BedrockPortInUse && state.ComposeExists && state.BedrockEnabled:
		add(DoctorCheck{
			Section: portSection, Label: bedrockLabel, Status: DoctorWarn,
			Value: "in use (TCP and UDP)",
			Hint:  "expected while your own server is running",
		})
	case state.BedrockPortInUse && !state.BedrockEnabled:
		// Bedrock support is optional, so a busy port never blocks a deployment;
		// it only means Geyser must not be enabled with that number.
		add(DoctorCheck{
			Section: portSection, Label: bedrockLabel, Status: DoctorWarn,
			Value: "in use, and the deployment does not publish it",
			Hint:  "harmless unless you enable Bedrock (Geyser) support, which needs this UDP port free",
		})
	case !state.BedrockEnabled:
		add(DoctorCheck{
			Section: portSection, Label: bedrockLabel, Status: DoctorOK,
			Value: "free (not published: Bedrock support is off)",
		})
	default:
		add(DoctorCheck{
			Section: portSection, Label: bedrockLabel, Status: DoctorOK,
			Value: "free",
		})
	}

	// --- Docker -------------------------------------------------------------
	const dockerSection = "Docker"

	if state.DockerErr != nil {
		add(DoctorCheck{
			Section: dockerSection, Label: "daemon", Status: DoctorBlocking,
			Value: "not reachable",
			Hint:  state.DockerErr.Error() + " (try `systemctl enable --now docker`, and make sure this user is in the `docker` group)",
		})
	} else {
		add(DoctorCheck{Section: dockerSection, Label: "daemon", Status: DoctorOK, Value: "reachable"})
	}

	switch {
	case state.DockerErr != nil:
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: DoctorUnknown,
			Value: "unknown until the daemon answers",
		})
	case !state.ComposeExists:
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: DoctorOK,
			Value: "none expected: nothing is deployed yet",
		})
	case !state.ContainerExists:
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: DoctorWarn,
			Value: fmt.Sprintf("%s does not exist", displayOr(state.ContainerName, "the container")),
			Hint:  "the compose file is there but nothing was started from it yet; `mcbox` will offer to (re)deploy",
		})
	case state.ContainerState == string(infra.ContainerStateRunning):
		status, hint := DoctorOK, ""
		if state.ContainerHealth == "unhealthy" {
			status, hint = DoctorBlocking, "the image's healthcheck is failing: read the logs with `docker logs --tail 200 <container>`"
		}
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: status,
			Value: displayOr(state.ContainerStatusText, "running"),
			Hint:  hint,
		})
	case state.ContainerState == string(infra.ContainerStateRestarting):
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: DoctorBlocking,
			Value: "restarting (CrashLoopBackOff)",
			Hint:  "the server starts and dies: `docker logs --tail 200 <container>`. The usual causes are a heap larger than the container limit and a world directory the container cannot write",
		})
	default:
		add(DoctorCheck{
			Section: dockerSection, Label: "container", Status: DoctorBlocking,
			Value: fmt.Sprintf("%s: not running", displayOr(state.ContainerStatusText, displayOr(state.ContainerState, "stopped"))),
			Hint:  "start it with `docker compose -f <deploy dir>/docker-compose.yml up -d`, then re-run doctor; logs are in `docker logs --tail 200 <container>`",
		})
	}

	// --- Deployment ---------------------------------------------------------
	const deploySection = "Deployment"

	switch {
	case state.DeployDirErr != nil:
		add(DoctorCheck{
			Section: deploySection, Label: "directory", Status: DoctorBlocking,
			Value: state.BaseDir + " is not usable",
			Hint:  state.DeployDirErr.Error(),
		})
	default:
		entryStatus, entryValue := DoctorOK, "empty"
		if len(state.DeployEntries) > 0 {
			entryValue = strings.Join(state.DeployEntries, " ")
		} else {
			entryStatus = DoctorWarn
			entryValue = "empty: run `mcbox wizard` to deploy"
		}
		add(DoctorCheck{
			Section: deploySection, Label: "directory", Status: entryStatus,
			Value: state.BaseDir + ": " + entryValue,
		})
	}

	if state.ComposeExists {
		add(DoctorCheck{
			Section: deploySection, Label: "compose file", Status: DoctorOK,
			Value: core.ComposeFileName + " present",
		})
	} else {
		add(DoctorCheck{
			Section: deploySection, Label: "compose file", Status: DoctorWarn,
			Value: core.ComposeFileName + " missing",
			Hint:  "nothing is deployed in this directory; `mcbox` will start the setup wizard",
		})
	}

	if state.ComposeExists {
		if state.DataDirExists {
			add(DoctorCheck{
				Section: deploySection, Label: "world dir", Status: DoctorOK,
				Value: displayOr(state.DataDir, "data") + " present",
			})
		} else {
			add(DoctorCheck{
				Section: deploySection, Label: "world dir", Status: DoctorBlocking,
				Value: displayOr(state.DataDir, "data") + " is missing",
				Hint:  "the container would start on a brand-new world: restore a backup from the dashboard's Backups tab before starting it",
			})
		}
	}

	return checks, blocking
}

// displayOr returns value, or fallback when value is blank.
func displayOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// renderDoctorReport writes the report as plain, greppable text.
//
// No colour and no box drawing on purpose: doctor is the command an operator runs
// over a broken SSH session, piped into `tee`, or pasted into a support ticket.
func renderDoctorReport(out io.Writer, state DoctorState, checks []DoctorCheck) error {
	if out == nil {
		return nil
	}
	build := version
	if commit := resolveCommit(); commit != "" {
		build = version + " (" + commit + ")"
	}
	if _, err := fmt.Fprintf(out, "mcbox doctor  %s  go %s %s/%s\n", build, goRuntimeVersion(), goRuntimeGOOS(), goRuntimeGOARCH()); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "deployment directory: %s\n", displayOr(state.BaseDir, "(none)")); err != nil {
		return err
	}
	if state.HostErr != nil {
		if _, err := fmt.Fprintf(out, "note: %v\n", state.HostErr); err != nil {
			return err
		}
	}

	section := ""
	for _, check := range checks {
		if check.Section != section {
			section = check.Section
			if _, err := fmt.Fprintf(out, "\n%s\n", section); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(out, "  [%-4s] %-22s %s\n", check.Status.String(), check.Label, check.Value); err != nil {
			return err
		}
		if check.Hint != "" {
			if _, err := fmt.Fprintf(out, "            hint: %s\n", check.Hint); err != nil {
				return err
			}
		}
	}
	return nil
}

// collectDoctorState resolves every probe doctor needs. It is the impure half of
// the command and is never called by the unit tests; the verdict lives entirely in
// BuildDoctorReport.
//
// It must work without a TTY, as a normal user, with or without Docker, and
// without a deployment: every failure is captured as data, never as a panic.
func collectDoctorState(ctx context.Context, baseDir string) DoctorState {
	state := DoctorState{BaseDir: baseDir, JavaPort: core.DefaultPort, BedrockPort: core.DefaultBedrockPort}

	host, hostErr := infra.ReadHostInfo()
	state.HostTotalMB = host.TotalMemoryMB
	state.HostAvailableMB = host.AvailableMemoryMB
	state.CPUCores = host.CPUCores
	state.HostErr = hostErr

	if result, err := infra.CheckMinecraftPort(state.JavaPort); err != nil {
		state.JavaPortErr = err
	} else {
		state.JavaPortInUse = result.RequestedInUse
	}
	if result, err := infra.CheckGeyserPort(state.BedrockPort); err != nil {
		state.BedrockPortErr = err
	} else {
		state.BedrockPortInUse = result.RequestedInUse
	}

	state.DockerErr = infra.DockerAvailable(ctx)

	entries, err := os.ReadDir(baseDir)
	switch {
	case err == nil:
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() {
				name += "/"
			}
			state.DeployEntries = append(state.DeployEntries, name)
		}
	case errors.Is(err, fs.ErrNotExist):
		state.DeployEntries = nil
	default:
		state.DeployDirErr = fmt.Errorf("reading the deployment directory: %w (a deployment in /opt/mcbox owned by root needs `sudo mcbox doctor`)", err)
	}

	content, readErr := os.ReadFile(filepath.Join(baseDir, core.ComposeFileName))
	if readErr == nil && composeLooksValid(content) {
		state.ComposeExists = true
		deployment := ParseDeploymentCompose(string(content))
		state.ContainerName = deployment.ContainerName
		state.BedrockEnabled = deployment.BedrockEnabled()
		state.DataDir = deployment.DataDir
		if state.DataDir != "" && !filepath.IsAbs(state.DataDir) {
			state.DataDir = filepath.Join(baseDir, state.DataDir)
		}
		if state.DataDir != "" {
			if info, statErr := os.Stat(state.DataDir); statErr == nil && info.IsDir() {
				state.DataDirExists = true
			}
		}
	}

	if state.DockerErr == nil && state.ComposeExists && state.ContainerName != "" {
		client, err := infra.NewDockerClient()
		if err != nil {
			state.DockerErr = err
		} else {
			defer func() { _ = client.Close() }()
			status, inspectErr := client.Inspect(ctx, state.ContainerName)
			if inspectErr != nil {
				state.DockerErr = inspectErr
			} else if status.State != infra.ContainerStateNotFound {
				state.ContainerExists = true
				state.ContainerState = string(status.State)
				state.ContainerStatusText = status.StatusText
				state.ContainerHealth = status.Health
			}
		}
	}
	return state
}

// -----------------------------------------------------------------------------
// 7. Cobra command tree
// -----------------------------------------------------------------------------

// cliOptions holds the values of the persistent flags. It is created per command
// tree, so two trees never share flag state (which would make tests order
// dependent).
type cliOptions struct {
	// dir is the --dir override. Empty means "resolve the default".
	dir string
	// cn and noCN are the --cn / --no-cn overrides for mainland-China network
	// acceleration. Both false means "let the wizard ask, pre-seeded from TZ".
	cn   bool
	noCN bool
}

// cnMirror resolves the CN settings for this run.
//
// The two flags are mutually exclusive and validated at parse time. When neither
// is given the wizard asks, so the returned mirror is merely a suggestion: the
// operator still confirms it. When one is given, the wizard skips the question.
func (o *cliOptions) cnMirror() (mirror core.CNMirror, skipPrompt bool) {
	switch {
	case o.cn:
		return core.CNMirror{Enabled: true}, true
	case o.noCN:
		return core.CNMirror{Enabled: false}, true
	default:
		return core.CNMirror{Enabled: core.DetectCNByTimezone(os.Getenv("TZ"))}, false
	}
}

// baseDir resolves the deployment directory for this run.
func (o *cliOptions) baseDir() string {
	return resolveBaseDirForProcess(o.dir)
}

// rootArgs classifies a stray argument on the bare `mcbox` command.
//
// cobra validates flags through SetFlagErrorFunc but does NOT funnel its
// "unknown command" error through that hook, so without this wrapper `mcbox
// deploy` would reach main() untagged and exit 1 instead of 2. Tagging it here is
// what keeps the documented contract (a usage mistake is exit 2, a runtime
// failure is exit 1) true for every kind of malformed command line.
func rootArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("%w: unknown command %q for %q (run `mcbox --help` to see the available commands)",
		ErrUsage, args[0], cmd.CommandPath())
}

// noArgs is cobra.NoArgs with the usage-classified error, for the subcommands.
// A stray argument to `mcbox version` is a typo, not a failure to run.
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %q accepts no arguments, got %q (run `%s --help`)",
		ErrUsage, cmd.CommandPath(), args[0], cmd.CommandPath())
}

// newRootCmd builds the whole command tree.
//
// SilenceUsage/SilenceErrors are set so that a *runtime* error (Docker down, a
// failed write) prints one actionable line instead of dumping the usage text at
// someone who already knows how to type `mcbox`; main() is the single place that
// prints the error. A bad flag is the one case where usage is still shown, via
// SetFlagErrorFunc below.
func newRootCmd() *cobra.Command {
	opts := &cliOptions{}

	root := &cobra.Command{
		Use:   "mcbox",
		Short: "Zero-config Minecraft server appliance and TUI manager",
		Long: `mcbox deploys, diagnoses and manages a containerized Minecraft server over SSH.

With no arguments it does what an SSH login needs: if a server is already
deployed it opens the management dashboard, otherwise it starts the setup wizard.
`,
		Args:          rootArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseDir := opts.baseDir()
			state := DetectDeploymentState(cmd.Context(), baseDir)
			if state.Err != nil {
				// Never swallow a broken probe: the operator is told why the wizard
				// is about to start even though something is in the way.
				fmt.Fprintf(cmd.ErrOrStderr(), "mcbox: warning: %v\n", state.Err)
			}
			if DecideRoute(state) == RouteDashboard {
				return launchDashboard(cmd.Context(), baseDir)
			}
			return launchWizard(cmd.Context(), baseDir, opts)
		},
	}

	root.PersistentFlags().StringVar(&opts.dir, "dir", "",
		"deployment directory (default: "+DefaultOptBaseDir+" when it is writable, else ~/"+fallbackBaseDirName+")")
	root.PersistentFlags().BoolVar(&opts.cn, "cn", false,
		"use a mainland-China Docker Hub mirror and CN plugin mirrors (skips the network question)")
	root.PersistentFlags().BoolVar(&opts.noCN, "no-cn", false,
		"never use a China mirror, even if the timezone suggests it (skips the network question)")

	// A usage error is the only case where cobra should still print the usage
	// text: a dead Docker daemon must not dump the help screen at someone who
	// already knows how to type `mcbox`. The error is tagged with ErrUsage so that
	// run() can both print it and pick exit code 2 without re-parsing the message.
	root.SetFlagErrorFunc(func(failed *cobra.Command, err error) error {
		failed.SilenceUsage = false
		return fmt.Errorf("%w: %v", ErrUsage, err)
	})

	root.AddCommand(
		newWizardCmd(opts),
		newDashboardCmd(opts),
		newDoctorCmd(opts),
		newVersionCmd(),
	)
	return root
}

// newWizardCmd forces the setup wizard even when a deployment already exists.
func newWizardCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "wizard",
		Short: "Run the setup wizard (forces a first-run deployment)",
		Long: `Run the interactive setup wizard.

It pre-flights the host (RAM, ports, Docker), plans a heap size that cannot be
OOM-killed, and writes a docker-compose.yml next to the world directory. Running
it on an existing deployment re-checks and rewrites the compose file; the world
data is never touched.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return launchWizard(cmd.Context(), opts.baseDir(), opts)
		},
	}
}

// newDashboardCmd forces the dashboard for an existing deployment.
func newDashboardCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "dashboard",
		Short: "Open the management dashboard (requires an existing deployment)",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseDir := opts.baseDir()
			state := DetectDeploymentState(cmd.Context(), baseDir)
			if !state.ComposeExists && !state.ContainerRunning {
				return fmt.Errorf("%w: no deployment found in %s: run `mcbox wizard` first, or `mcbox doctor` to see what is missing",
					ErrPreflight, baseDir)
			}
			return launchDashboard(cmd.Context(), baseDir)
		},
	}
}

// newDoctorCmd is the non-interactive "why is my server broken" command.
func newDoctorCmd(opts *cliOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose the host and the deployment (non-interactive, safe over SSH)",
		Long: `Run every pre-flight check and print the result as plain text.

It never opens a TUI and needs no TTY: it is the command to run over a plain
SSH session or from a monitoring script. Exit code 0 means healthy, 1 means
something is blocking, 2 means the request itself could not be satisfied.`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			baseDir := opts.baseDir()
			state := collectDoctorState(cmd.Context(), baseDir)
			checks, blocking := BuildDoctorReport(state)
			if err := renderDoctorReport(cmd.OutOrStdout(), state, checks); err != nil {
				return fmt.Errorf("writing the doctor report: %w", err)
			}
			if blocking {
				return fmt.Errorf("doctor found blocking problems (marked FAIL above): fix them and re-run `mcbox doctor`")
			}
			return nil
		},
	}
}

// newVersionCmd prints the build identity.
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version, commit and Go build information",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := io.WriteString(cmd.OutOrStdout(), versionText()); err != nil {
				return fmt.Errorf("writing the version: %w", err)
			}
			return nil
		},
	}
}

// launchWizard pre-flights the deployment directory and hands control to the
// Huh wizard.
//
// The directory is created here rather than during routing: this is the moment
// mcbox has committed to writing a deployment, so a failure is a real preflight
// error the operator must see, not a routing side effect.
func launchWizard(ctx context.Context, baseDir string, opts *cliOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := infra.EnsureDir(baseDir, 0o755); err != nil {
		return fmt.Errorf("%w: preparing the deployment directory: %v (pass --dir to use another location, e.g. --dir ~/mcbox)", ErrPreflight, err)
	}

	mirror, skipPrompt := core.CNMirror{}, false
	if opts != nil {
		mirror, skipPrompt = opts.cnMirror()
	}

	result, err := ui.RunWizard(ctx, ui.WizardOptions{
		BaseDir:      baseDir,
		DataDir:      filepath.Join(baseDir, "data"),
		BackupDir:    filepath.Join(baseDir, "backups"),
		MirrorURL:    core.DefaultMirrorURL,
		CNMirror:     mirror,
		SkipCNPrompt: skipPrompt,
	})
	if err != nil {
		return classifyRunError(err)
	}

	// Hand straight over to the dashboard. Leaving the operator at a bash prompt
	// after a successful deploy means the first thing they must do is type the
	// command they were already in — the wizard is the start of the session, not
	// the end of it.
	//
	// This only runs when there is a terminal to take over. Under `mcbox wizard`
	// in a script, or with stdout redirected, requireTerminal refuses and we fall
	// through to the quiet success path instead of erroring: the deployment did
	// succeed, and that is what the exit code should say.
	if result != nil && ui.CanTakeOverTerminal() {
		fmt.Fprintln(os.Stdout, "")
		fmt.Fprintln(os.Stdout, ui.Theme.Success.Render(ui.GlyphCheck+" server is up — opening the dashboard (press Q to leave)"))
		if err := ui.RunDashboard(ctx, dashboardConfigFromResult(ctx, baseDir, result)); err == nil {
			return nil
		}
		// A dashboard failure after a successful deploy is not a deploy failure.
		// Fall back to the quiet exit so the operator is not told the wrong thing.
	}
	// Success prints nothing: the SSH takeover hook drops straight back to the
	// bash prompt, where `mcbox` reopens the (now deployed) dashboard.
	_ = result
	return nil
}

// dashboardConfigFromResult builds the dashboard configuration for a deployment
// the wizard just created, without re-reading the compose file.
//
// It exists rather than simply calling launchDashboard because that function
// re-parses the file from disk; here the authoritative values are already in
// memory, and a parse round-trip could only introduce a divergence between what
// was deployed and what is displayed.
func dashboardConfigFromResult(ctx context.Context, baseDir string, result *ui.WizardResult) ui.DashboardConfig {
	cfg := result.Config

	serverName := strings.TrimSpace(cfg.ServerName)
	if serverName == "" {
		serverName = core.DefaultServerName
	}

	javaPort := cfg.Port
	if javaPort <= 0 {
		javaPort = core.DefaultPort
	}

	return ui.DashboardConfig{
		ServerName:    serverName,
		ContainerName: cfg.ContainerName(),
		ComposePath:   result.ComposePath,
		DataDir:       result.DataDir,
		BackupDir:     filepath.Join(baseDir, "backups"),
		MCVersion:     displayOr(cfg.MCVersion, core.DefaultMCVersion),
		CoreType:      string(cfg.CoreType),
		Address:       publicAddress(ctx, javaPort),
		UID:           cfg.RunAsUID,
		GID:           cfg.RunAsGID,
		MirrorURL:     cfg.MirrorURL,
	}
}

// launchDashboard assembles the dashboard's configuration from the deployment on
// disk and hands control to Bubble Tea.
//
// The compose file is the only persisted state (the wizard keeps no side-car
// metadata, deliberately, so the file an operator can read is the file mcbox
// obeys), so everything the dashboard needs is derived from it here.
func launchDashboard(ctx context.Context, baseDir string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	deployment, err := readDeployment(baseDir)
	if err != nil {
		return err
	}

	// The container name is the server name's slug (core.SanitizeContainerName
	// prefixes "mcbox-"), so stripping the prefix recovers a printable name. When
	// the compose file names no container, the deployment directory's own name is
	// the best remaining description of which server this is.
	serverName := strings.TrimPrefix(deployment.ContainerName, "mcbox-")
	if strings.TrimSpace(serverName) == "" || serverName == deployment.ContainerName {
		serverName = filepath.Base(filepath.Clean(baseDir))
	}
	if strings.TrimSpace(serverName) == "" {
		serverName = core.DefaultServerName
	}

	containerName := deployment.ContainerName
	if containerName == "" {
		containerName = core.SanitizeContainerName(serverName)
	}

	javaPort := deployment.JavaPort
	if javaPort <= 0 {
		javaPort = core.DefaultPort
	}

	cfg := ui.DashboardConfig{
		ServerName:    serverName,
		ContainerName: containerName,
		ComposePath:   filepath.Join(baseDir, core.ComposeFileName),
		DataDir:       deployment.DataDir,
		BackupDir:     filepath.Join(baseDir, "backups"),
		MCVersion:     displayOr(deployment.MCVersion, core.DefaultMCVersion),
		// ui.DashboardConfig.CoreType is a plain string: the UI only ever
		// displays it, so it does not need (and must not need) core's type.
		CoreType:  deployment.CoreType,
		Address:   publicAddress(ctx, javaPort),
		UID:       deployment.UID,
		GID:       deployment.GID,
		MirrorURL: core.DefaultMirrorURL,
	}

	if err := ui.RunDashboard(ctx, cfg); err != nil {
		return classifyRunError(err)
	}
	return nil
}
