package infra

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

// Transport-level and presentation constants of the Docker wrapper.
const (
	// dockerProbeTimeout bounds the daemon reachability probe of
	// DockerAvailable. It is deliberately short: an SSH login hook must not
	// stall a terminal because a socket is unreachable.
	dockerProbeTimeout = 5 * time.Second

	// composeProbeTimeout bounds the `docker compose version` probe that
	// detects which compose CLI is installed.
	composeProbeTimeout = 10 * time.Second

	// defaultStatsInterval is the sampling period used by StatsStream when the
	// caller asks for a non-positive interval.
	defaultStatsInterval = time.Second

	// execDrainTimeout bounds how long SendCommand waits for the exec output
	// reader to unwind after the context is cancelled. The read is normally
	// released immediately by closing the hijacked connection; the timeout only
	// exists so that a misbehaving transport can never hang the caller.
	execDrainTimeout = 2 * time.Second

	// dockerClientProgram and dockerComposeProgram are the executables involved
	// in compose detection. `docker compose` is the Compose v2 plugin that ships
	// with Docker 20.10 and later; `docker-compose` is the legacy standalone
	// binary, which is still the only option on older distributions.
	dockerClientProgram     = "docker"
	dockerComposeProgram    = "docker-compose"
	composePluginSubcommand = "compose"

	// stdinStreamID, stdoutStreamID, stderrStreamID and systemStreamID are the
	// stream identifiers of the Docker multiplexed (stdcopy) framing. They are
	// part of the Engine API, not of the Go SDK, so they are spelled out here.
	stdioStreamID   = 0
	stdoutStreamID  = 1
	stderrStreamID  = 2
	systemStreamID  = 3
	stdCopyHdrSize  = 8        // 1 byte stream id + 3 bytes padding + 4 bytes big-endian size
	maxLogFrameSize = 16 << 20 // 16 MiB, a sanity ceiling that rejects garbage headers

	// logReadBufferSize is the chunk size used when the stream is not framed.
	logReadBufferSize = 32 * 1024

	// logChannelBuffer is the buffer of the line channel returned by Logs. One
	// slot lets the producer hand off the line it is holding while the consumer
	// renders the previous one.
	logChannelBuffer = 1

	// pullPercentUnknown is reported in PullProgress.Percent, and returned by
	// AggregatePullPercent, when no layer has told us its total size yet. -1 is
	// used instead of 0 so that a caller can distinguish "unknown" from a real
	// 0% progress and render an indeterminate progress bar.
	pullPercentUnknown = -1.0

	// maxPullPercent caps the aggregate pull percentage. A registry may report a
	// layer as complete while its own total grows afterwards, which would
	// otherwise make the bar jump past its end.
	maxPullPercent = 100.0
)

// Package-level stream labels reported by LogLine.Stream.
const (
	// logStreamStdout labels lines that came from the container's stdout, which
	// is also what an unframed (TTY) log stream is treated as.
	logStreamStdout = "stdout"
	// logStreamStderr labels lines that came from the container's stderr.
	logStreamStderr = "stderr"
	// logStreamSystem labels frames the daemon itself injected into the stream.
	logStreamSystem = "system"
)

// dockerHint is appended to Docker API failures so that the operator is told
// what to check instead of only seeing an opaque socket error (CLAUDE.md §4.5).
const dockerHint = "is the docker daemon running? is the current user allowed to use docker (member of the `docker` group)?"

// errNilClient reports that a method was called on a DockerClient that was not
// produced by NewDockerClient. It exists so that a zero value degrades into a
// clean error instead of a nil-pointer panic.
var errNilClient = errors.New("docker client is not initialised: call NewDockerClient first and pass the value it returned")

// ErrContainerNotFound reports that no container with the requested name exists
// on the daemon. Management calls (Stop, Restart, Stats, Logs, SendCommand)
// return it wrapped with the container name; callers can test it with
// errors.Is. Inspect deliberately does NOT return it: a container that does not
// exist yet is a normal state for the setup wizard, so Inspect reports
// ContainerStateNotFound with a nil error instead.
var ErrContainerNotFound = errors.New("container not found")

// DockerAvailable reports whether a Docker daemon is reachable through the
// environment the process runs in (DOCKER_HOST, or the platform default socket).
//
// The probe is a single API Ping bounded by dockerProbeTimeout and by the
// deadline of ctx, whichever expires first, so it can never hang, and it never
// panics when Docker is not installed at all: the returned error names the
// problem and carries an actionable hint ("is the docker daemon running? is the
// current user in the docker group?").
//
// A nil error means the daemon answered and the mcbox deployment can proceed.
func DockerAvailable(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d, err := NewDockerClient()
	if err != nil {
		return err
	}
	defer func() {
		_ = d.Close()
	}()

	probeCtx, cancel := context.WithTimeout(ctx, dockerProbeTimeout)
	defer cancel()

	if _, err := d.cli.Ping(probeCtx); err != nil {
		return fmt.Errorf("probing the docker daemon: %w (%s)", err, dockerHint)
	}
	return nil
}

// DockerClient wraps the official Docker Engine client with the operations
// mcbox needs. It is safe for concurrent use because the underlying
// *client.Client is.
type DockerClient struct {
	cli *client.Client
}

// NewDockerClient builds a Docker API client from the process environment
// (client.FromEnv honours DOCKER_HOST, DOCKER_API_VERSION, DOCKER_CERT_PATH and
// DOCKER_TLS_VERIFY) and negotiates the API version with the daemon on first
// use.
//
// Constructing the client performs no I/O, so it succeeds even when no daemon
// exists; the missing daemon surfaces on the first API call as a clear error.
// Use DockerAvailable to check reachability up front.
func NewDockerClient() (*DockerClient, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("creating the docker client: %w (check DOCKER_HOST and the DOCKER_CERT_PATH/DOCKER_TLS_VERIFY variables)", err)
	}
	return &DockerClient{cli: cli}, nil
}

// Close releases the idle HTTP connections held by the client. It is nil-safe
// so that a deferred Close never panics on a client that failed to build.
func (d *DockerClient) Close() error {
	if d == nil || d.cli == nil {
		return nil
	}
	if err := d.cli.Close(); err != nil {
		return fmt.Errorf("closing the docker client: %w", err)
	}
	return nil
}

// PullProgress is one event of an image pull, normalised across the different
// shapes the registry stream uses.
//
// Percent is the aggregate progress of the whole pull (sum of every layer's
// downloaded bytes over the sum of their total bytes) rather than the progress
// of this single event, because that is what a progress bar needs. It is
// pullPercentUnknown (-1) while no layer has reported a total size yet, so a
// caller can switch to an indeterminate indicator.
type PullProgress struct {
	Status  string  // human readable state, e.g. "Downloading" or "Pull complete"
	ID      string  // layer id the event belongs to, empty for image-level events
	Current int64   // bytes transferred for this layer, 0 when the event carries no progress
	Total   int64   // total bytes of this layer, 0 when unknown
	Percent float64 // aggregate pull progress 0-100, or -1 when still unknown
}

// pullMessage is the wire format of GET /images/create (the pull stream). Only
// the fields mcbox renders are decoded; the `progress` string is omitted on
// purpose because it is already reflected by Status/Current/Total.
type pullMessage struct {
	Status         string `json:"status"`
	ID             string `json:"id"`
	ProgressDetail struct {
		Current int64 `json:"current"`
		Total   int64 `json:"total"`
	} `json:"progressDetail"`
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

// pullLayerProgress is the byte progress of a single layer of an image pull.
type pullLayerProgress struct {
	Current int64
	Total   int64
}

// AggregatePullPercent converts the per-layer byte counters reported by a pull
// stream into a single 0-100 percentage: the sum of the bytes transferred over
// the sum of the bytes expected, clamped to [0, 100].
//
// Layers that do not report a total (metadata-only events such as "Pulling fs
// layer") are ignored, which keeps the percentage monotonic. When no layer
// reports a total at all the result is pullPercentUnknown (-1) rather than 0, so
// that "we do not know yet" is not confused with "nothing has been downloaded".
func AggregatePullPercent(layers map[string]pullLayerProgress) float64 {
	var current, total int64
	for _, layer := range layers {
		if layer.Total <= 0 {
			continue
		}
		done := layer.Current
		if done < 0 {
			done = 0
		}
		if done > layer.Total {
			done = layer.Total
		}
		current += done
		total += layer.Total
	}
	if total <= 0 {
		return pullPercentUnknown
	}
	percent := float64(current) / float64(total) * maxPullPercent
	if percent < 0 {
		return 0
	}
	if percent > maxPullPercent {
		return maxPullPercent
	}
	return percent
}

// PullImage pulls ref (for example "itzg/minecraft-server:latest") and reports
// every progress event to onProgress when it is not nil.
//
// The registry stream is JSON-decoded event by event; a stream-level `error` or
// `errorDetail` becomes an error that names the registry failure and points at
// the usual causes (a registry mirror or a missing `docker login`). The response
// body is always closed, and ctx cancellation aborts the pull.
func (d *DockerClient) PullImage(ctx context.Context, ref string, onProgress func(PullProgress)) error {
	if d == nil || d.cli == nil {
		return errNilClient
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return errors.New("pulling an image: the image reference is empty (expected something like itzg/minecraft-server:latest)")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	reader, err := d.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pulling image %s: %w (%s)", ref, err, dockerHint)
	}
	defer func() {
		_ = reader.Close()
	}()

	layers := make(map[string]pullLayerProgress)
	decoder := json.NewDecoder(reader)
	for {
		var message pullMessage
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("pulling image %s: %w", ref, ctxErr)
			}
			return fmt.Errorf("decoding the pull stream of image %s: %w", ref, err)
		}

		if message.Error != "" || message.ErrorDetail.Message != "" {
			reason := message.Error
			if message.ErrorDetail.Message != "" {
				reason = message.ErrorDetail.Message
			}
			return fmt.Errorf("the registry rejected the pull of image %s: %s (check the image reference, run `docker login` for private images, and verify any configured registry mirror)", ref, reason)
		}

		if message.ID != "" {
			layer := layers[message.ID]
			if message.ProgressDetail.Current > 0 {
				layer.Current = message.ProgressDetail.Current
			}
			if message.ProgressDetail.Total > 0 {
				layer.Total = message.ProgressDetail.Total
			}
			layers[message.ID] = layer
		}

		if onProgress != nil {
			onProgress(PullProgress{
				Status:  message.Status,
				ID:      message.ID,
				Current: message.ProgressDetail.Current,
				Total:   message.ProgressDetail.Total,
				Percent: AggregatePullPercent(layers),
			})
		}
	}
}

// composeKind identifies which compose CLI is driven.
type composeKind int

const (
	// composeKindPlugin is the Compose v2 plugin invoked as `docker compose`.
	composeKindPlugin composeKind = iota
	// composeKindStandalone is the legacy `docker-compose` binary.
	composeKindStandalone
)

// composeAction is a compose subcommand mcbox drives directly.
type composeAction string

const (
	// composeActionUp brings the project up in detached mode.
	composeActionUp composeAction = "up"
	// composeActionDown tears the project down (containers and networks).
	composeActionDown composeAction = "down"
)

// composeInvocation is a fully resolved compose command line. It is kept
// separate from execution so that the argv of both the plugin and the legacy
// binary can be asserted without a compose binary being installed.
type composeInvocation struct {
	Kind    composeKind
	Program string   // "docker" or "docker-compose"
	Args    []string // arguments, without the program name
}

// argv returns the program name followed by its arguments, i.e. the complete
// argument vector for os/exec.
func (c composeInvocation) argv() []string {
	argv := make([]string, 0, len(c.Args)+1)
	argv = append(argv, c.Program)
	argv = append(argv, c.Args...)
	return argv
}

// String renders the command line for error messages.
func (c composeInvocation) String() string {
	return strings.Join(c.argv(), " ")
}

// buildComposeInvocation returns the command line that runs action for the
// compose file at composePath with the given compose flavour.
//
// `docker compose -f <path> up -d` and `docker-compose -f <path> up -d` differ
// only by the leading subcommand, which is exactly what this helper encodes.
// The function is pure: it neither looks at the file system nor runs anything.
func buildComposeInvocation(kind composeKind, composePath string, action composeAction) (composeInvocation, error) {
	path := strings.TrimSpace(composePath)
	if path == "" {
		return composeInvocation{}, errors.New("running docker compose: the compose file path is empty")
	}

	var actionArgs []string
	switch action {
	case composeActionUp:
		actionArgs = []string{"up", "-d"}
	case composeActionDown:
		actionArgs = []string{"down"}
	default:
		return composeInvocation{}, fmt.Errorf("running docker compose: unsupported action %q (want %q or %q)", action, composeActionUp, composeActionDown)
	}

	switch kind {
	case composeKindPlugin:
		args := make([]string, 0, len(actionArgs)+3)
		args = append(args, composePluginSubcommand, "-f", path)
		args = append(args, actionArgs...)
		return composeInvocation{Kind: kind, Program: dockerClientProgram, Args: args}, nil
	case composeKindStandalone:
		args := make([]string, 0, len(actionArgs)+2)
		args = append(args, "-f", path)
		args = append(args, actionArgs...)
		return composeInvocation{Kind: kind, Program: dockerComposeProgram, Args: args}, nil
	default:
		return composeInvocation{}, fmt.Errorf("running docker compose: unknown compose flavour %d", kind)
	}
}

// detectComposeKind picks the compose CLI to drive: `docker compose` (Compose v2
// plugin, the default since Docker 20.10) is preferred, and the standalone
// `docker-compose` binary is the documented fallback for older hosts where the
// plugin is not installed. Both probes are bounded by composeProbeTimeout.
func detectComposeKind(ctx context.Context) (composeKind, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	dockerErr := probeComposeCLI(ctx, dockerClientProgram, composePluginSubcommand, "version")
	if dockerErr == nil {
		return composeKindPlugin, nil
	}
	standaloneErr := probeComposeCLI(ctx, dockerComposeProgram, "version")
	if standaloneErr == nil {
		return composeKindStandalone, nil
	}
	return composeKindPlugin, fmt.Errorf("no docker compose CLI found: %v; %v (install the Compose v2 plugin, e.g. `apt install docker-compose-plugin`, or the standalone `docker-compose` binary)", dockerErr, standaloneErr)
}

// probeComposeCLI runs one compose detection command and reports whether it
// succeeded. An empty argument means "no argument at all".
func probeComposeCLI(ctx context.Context, program string, args ...string) error {
	if _, err := exec.LookPath(program); err != nil {
		return fmt.Errorf("%s is not installed or not on PATH: %w", program, err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, composeProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(probeCtx, program, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctxErr := probeCtx.Err(); ctxErr != nil {
			return fmt.Errorf(`running %s %s timed out: %w`, program, strings.Join(args, " "), ctxErr)
		}
		return fmt.Errorf("running %s %s: %w (output: %s)", program, strings.Join(args, " "), err, truncateForError(string(out)))
	}
	return nil
}

// Up applies the compose project described by composePath in detached mode by
// shelling out to `docker compose -f <path> up -d`, falling back to
// `docker-compose -f <path> up -d` on hosts without the Compose v2 plugin.
//
// Shelling out (instead of re-implementing compose in terms of containers and
// networks) keeps the generated docker-compose.yml the single source of truth
// and produces byte-for-byte the same deployment a user would get by hand. The
// combined stdout/stderr of the command is included in the returned error, and
// ctx cancellation kills the child process.
func (d *DockerClient) Up(ctx context.Context, composePath string) error {
	return runCompose(ctx, composePath, composeActionUp)
}

// Down tears down the project described by composePath with `docker compose -f
// <path> down` (or `docker-compose -f <path> down`), removing its containers and
// networks while keeping named volumes, i.e. the world data, intact.
func (d *DockerClient) Down(ctx context.Context, composePath string) error {
	return runCompose(ctx, composePath, composeActionDown)
}

// runCompose detects the compose CLI, builds the invocation and executes it.
func runCompose(ctx context.Context, composePath string, action composeAction) error {
	if ctx == nil {
		ctx = context.Background()
	}
	kind, err := detectComposeKind(ctx)
	if err != nil {
		return fmt.Errorf("running docker compose %s: %w", action, err)
	}
	invocation, err := buildComposeInvocation(kind, composePath, action)
	if err != nil {
		return err
	}

	// #nosec G204 -- the program name is a constant and the compose path comes
	// from mcbox's own state directory, not from untrusted input.
	cmd := exec.CommandContext(ctx, invocation.Program, invocation.Args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("running %s: %w (output: %s)", invocation.String(), ctxErr, truncateForError(string(out)))
		}
		return fmt.Errorf("running %s: %w (output: %s)", invocation.String(), err, truncateForError(string(out)))
	}
	return nil
}

// ContainerState is the lifecycle state of the Minecraft container as reported
// to the TUI.
type ContainerState string

// The states a container can be observed in. ContainerStateNotFound is not a
// Docker state: it is synthesised by Inspect when no container carries the
// requested name yet, which is the normal situation before the wizard deploys.
const (
	ContainerStateRunning    ContainerState = "running"
	ContainerStateExited     ContainerState = "exited"
	ContainerStateRestarting ContainerState = "restarting"
	ContainerStatePaused     ContainerState = "paused"
	ContainerStateCreated    ContainerState = "created"
	ContainerStateDead       ContainerState = "dead"
	ContainerStateNotFound   ContainerState = "not_found"
)

// ContainerStatus is a flattened view of the container state that the dashboard
// can render without knowing anything about the Docker API.
type ContainerStatus struct {
	ContainerID string         // full container id, empty when not found
	Name        string         // requested name, without the leading "/"
	State       ContainerState // lifecycle state, ContainerStateNotFound when absent
	Health      string         // "", "healthy", "unhealthy" or "starting"; "" when no healthcheck exists
	ExitCode    int            // exit code of the last run, 0 while running
	StatusText  string         // docker's own one-line summary, e.g. "Up 3 minutes (healthy)"
	StartedAt   time.Time      // zero when the container never started
}

// MapContainerState converts a Docker state string to the ContainerState mcbox
// renders.
//
// The Engine API documents these values: "created", "running", "paused",
// "restarting", "removing", "exited" and "dead". The mapping is:
//
//	created    -> ContainerStateCreated
//	running    -> ContainerStateRunning
//	paused     -> ContainerStatePaused
//	restarting -> ContainerStateRestarting
//	exited     -> ContainerStateExited
//	dead       -> ContainerStateDead
//	removing   -> ContainerStateDead   (transitional; the container is going away)
//	""         -> ContainerStateNotFound (the daemon reported no state at all)
//	anything else -> ContainerStateDead
//
// An unrecognised state maps to ContainerStateDead rather than to NotFound,
// because claiming that a container does not exist (and therefore deploying over
// it) would be a dangerous lie: the container is there and unusable, which is
// exactly what "dead" means to the operator.
func MapContainerState(state string) ContainerState {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case string(ContainerStateCreated):
		return ContainerStateCreated
	case string(ContainerStateRunning):
		return ContainerStateRunning
	case string(ContainerStatePaused):
		return ContainerStatePaused
	case string(ContainerStateRestarting):
		return ContainerStateRestarting
	case string(ContainerStateExited):
		return ContainerStateExited
	case string(ContainerStateDead), "removing":
		return ContainerStateDead
	case "":
		return ContainerStateNotFound
	default:
		return ContainerStateDead
	}
}

// containerMatchesName reports whether a listing entry is the container the
// caller named. Docker accepts a name or an id prefix in the API, so both are
// matched; the name filter of the list call is a substring/regex match, which is
// why an exact comparison is still required here.
func containerMatchesName(summary container.Summary, want string) bool {
	if want == "" {
		return false
	}
	if summary.ID == want {
		return true
	}
	for _, name := range summary.Names {
		if strings.TrimPrefix(name, "/") == want {
			return true
		}
	}
	return false
}

// findContainer looks the named container up, including stopped ones. The
// boolean result reports whether it exists.
func (d *DockerClient) findContainer(ctx context.Context, containerName string) (container.Summary, bool, error) {
	name := strings.TrimSpace(containerName)
	if name == "" {
		return container.Summary{}, false, errors.New("container name is empty")
	}
	list, err := d.cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("name", name)),
	})
	if err != nil {
		return container.Summary{}, false, fmt.Errorf("listing containers: %w (%s)", err, dockerHint)
	}
	for _, summary := range list {
		if containerMatchesName(summary, name) {
			return summary, true, nil
		}
	}
	return container.Summary{}, false, nil
}

// resolveContainerID returns the full id of the named container or an error that
// wraps ErrContainerNotFound.
func (d *DockerClient) resolveContainerID(ctx context.Context, containerName string) (string, container.Summary, error) {
	summary, found, err := d.findContainer(ctx, containerName)
	if err != nil {
		return "", container.Summary{}, err
	}
	if !found {
		return "", container.Summary{}, fmt.Errorf("looking up container %q: %w", containerName, ErrContainerNotFound)
	}
	return summary.ID, summary, nil
}

// Inspect reads the current state of the named container.
//
// A container that does not exist is NOT an error: it is reported as
// ContainerStatus{State: ContainerStateNotFound} with a nil error, because
// "nothing deployed yet" is a normal situation for the setup wizard. Every other
// failure (daemon down, permission denied, unknown name filter) is returned as
// an error.
//
// The listing supplies the name and the human readable status line; a second
// Inspect call supplies the exit code, the start time and the healthcheck
// result. A truncated or unparsable StartedAt is reported as the zero time
// rather than as an error, since it is cosmetic information.
func (d *DockerClient) Inspect(ctx context.Context, containerName string) (ContainerStatus, error) {
	if d == nil || d.cli == nil {
		return ContainerStatus{}, errNilClient
	}
	if ctx == nil {
		ctx = context.Background()
	}

	name := strings.TrimSpace(containerName)
	summary, found, err := d.findContainer(ctx, name)
	if err != nil {
		return ContainerStatus{}, fmt.Errorf("inspecting container %q: %w", containerName, err)
	}
	if !found {
		return ContainerStatus{Name: name, State: ContainerStateNotFound}, nil
	}

	status := ContainerStatus{
		ContainerID: summary.ID,
		Name:        strings.TrimPrefix(name, "/"),
		State:       MapContainerState(summary.State),
		StatusText:  summary.Status,
	}

	inspected, err := d.cli.ContainerInspect(ctx, summary.ID)
	if err != nil {
		// The container may have been removed between the list and the inspect
		// (a redeploy racing the dashboard refresh); that is not an error.
		if isContainerMissing(err) {
			return ContainerStatus{Name: status.Name, State: ContainerStateNotFound}, nil
		}
		return status, fmt.Errorf("inspecting container %q: %w (%s)", containerName, err, dockerHint)
	}
	if inspected.ContainerJSONBase == nil || inspected.State == nil {
		return status, nil
	}

	status.State = MapContainerState(inspected.State.Status)
	status.ExitCode = inspected.State.ExitCode
	status.StartedAt = parseDockerTime(inspected.State.StartedAt)
	if health := inspected.State.Health; health != nil {
		if mapped := normaliseHealth(health.Status); mapped != "" {
			status.Health = mapped
		}
	}
	return status, nil
}

// normaliseHealth maps Docker's health value to the strings ContainerStatus
// documents: "none" means "there is no healthcheck", which is reported as an
// empty string so that the dashboard can omit the field.
func normaliseHealth(health string) string {
	switch strings.ToLower(strings.TrimSpace(health)) {
	case "healthy":
		return "healthy"
	case "unhealthy":
		return "unhealthy"
	case "starting":
		return "starting"
	default:
		// "none" and unknown values carry no information for the operator.
		return ""
	}
}

// parseDockerTime parses the RFC3339-nanosecond timestamps the Engine API
// returns, yielding the zero time for the "never happened" sentinel
// (0001-01-01T00:00:00Z) and for malformed input.
func parseDockerTime(value string) time.Time {
	if strings.TrimSpace(value) == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	if parsed.Year() <= 1 {
		return time.Time{}
	}
	return parsed
}

// isContainerMissing reports whether an API error means "no such container".
func isContainerMissing(err error) bool {
	if err == nil {
		return false
	}
	if client.IsErrNotFound(err) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no such container") || strings.Contains(message, "no such object")
}

// ResourceStats is one live metrics sample of the container.
type ResourceStats struct {
	CPUPercent    float64 // 0-100 per core, i.e. 250 means 2.5 fully busy cores
	MemoryUsedMB  float64 // resident memory, page cache excluded
	MemoryLimitMB float64 // memory limit of the container, 0 when unlimited
	MemoryPercent float64 // MemoryUsedMB/MemoryLimitMB*100, 0 when unlimited
}

// CPUPercent computes Docker's CPU usage percentage for a non-cgroup-isolated
// container:
//
//	cpuDelta    = curCPU    - preCPU
//	systemDelta = curSystem - preSystem
//	percent     = cpuDelta / systemDelta * onlineCPUs * 100
//
// The function is pure and total: it never returns NaN or ±Inf and never divides
// by zero. A non-positive systemDelta, a zero system usage on either side (the
// daemon has no previous sample to compare against, as happens on the first
// streaming sample and with ContainerStatsOneShot), or a counter reset
// (preCPU > curCPU after a container restart) all yield 0, which reads as
// "not measurable yet" rather than as a bogus spike. A zero onlineCPUs count is
// treated as one core: under-reporting is safer than inventing a core count.
func CPUPercent(preCPU, curCPU, preSystem, curSystem uint64, onlineCPUs uint32) float64 {
	if preSystem == 0 || curSystem == 0 {
		return 0
	}
	if curSystem <= preSystem {
		return 0
	}
	if curCPU < preCPU {
		// The counter wrapped or the container restarted between the samples.
		return 0
	}
	cpus := float64(onlineCPUs)
	if cpus <= 0 {
		cpus = 1
	}
	percent := (float64(curCPU-preCPU) / float64(curSystem-preSystem)) * cpus * 100
	if percent < 0 {
		return 0
	}
	return percent
}

// memoryCacheKeys lists the memory.stat keys that hold reclaimable page cache,
// most specific first: cgroup v2 exposes "inactive_file", cgroup v1 exposes
// "total_inactive_file", and older kernels expose the aggregated "cache".
var memoryCacheKeys = []string{"inactive_file", "total_inactive_file", "cache"}

// MemoryCacheBytes returns the reclaimable page cache reported by a container's
// memory.stat map, using the first key of memoryCacheKeys that is present.
//
// The boolean result reports whether any of the keys existed. When none does, the
// caller must not subtract anything: an unknown cache value would otherwise turn
// into an invented memory figure.
func MemoryCacheBytes(stats map[string]uint64) (uint64, bool) {
	for _, key := range memoryCacheKeys {
		if value, ok := stats[key]; ok {
			return value, true
		}
	}
	return 0, false
}

// MemoryUsage converts raw memory counters into the megabytes the dashboard
// shows.
//
// Following the Docker CLI's formula, the page cache reported by memory.stat is
// subtracted from the cgroup usage because it is reclaimable and would otherwise
// make a Java server look like it is using hundreds of megabytes more than it is.
// Usage is then clamped to [0, limit] so that a transient accounting glitch can
// neither produce a negative figure nor exceed the limit. A zero limit means the
// container is unlimited: used and limit are still reported, but the percentage
// is 0 instead of a division by zero.
func MemoryUsage(usage, limit uint64, stats map[string]uint64) (usedMB, limitMB, percent float64) {
	used := usage
	if cache, ok := MemoryCacheBytes(stats); ok {
		if cache >= usage {
			used = 0
		} else {
			used = usage - cache
		}
	}
	if limit > 0 && used > limit {
		used = limit
	}
	usedMB = float64(used) / float64(bytesPerMiB)
	limitMB = float64(limit) / float64(bytesPerMiB)
	if limit == 0 {
		return usedMB, limitMB, 0
	}
	percent = float64(used) / float64(limit) * 100
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	return usedMB, limitMB, percent
}

// resourceStatsFrom applies the CPU and memory math to one decoded sample.
func resourceStatsFrom(raw container.StatsResponse) ResourceStats {
	usedMB, limitMB, percent := MemoryUsage(
		raw.MemoryStats.Usage,
		raw.MemoryStats.Limit,
		raw.MemoryStats.Stats,
	)
	return ResourceStats{
		CPUPercent: CPUPercent(
			raw.PreCPUStats.CPUUsage.TotalUsage,
			raw.CPUStats.CPUUsage.TotalUsage,
			raw.PreCPUStats.SystemUsage,
			raw.CPUStats.SystemUsage,
			raw.CPUStats.OnlineCPUs,
		),
		MemoryUsedMB:  usedMB,
		MemoryLimitMB: limitMB,
		MemoryPercent: percent,
	}
}

// Stats reads a single metrics sample for the named container.
//
// The sample is taken with ContainerStats(ctx, id, false) rather than with
// ContainerStatsOneShot: the one-shot endpoint returns precpu_stats zeroed, and a
// zeroed precpu makes the CPU delta formula meaningless (CPUPercent reports 0).
// The streaming endpoint with stream=false still returns exactly one sample, but
// the daemon fills in precpu_stats from its own history, so the CPU figure is
// real. A container that is not running yields a sample of zeros.
func (d *DockerClient) Stats(ctx context.Context, containerName string) (ResourceStats, error) {
	if d == nil || d.cli == nil {
		return ResourceStats{}, errNilClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id, _, err := d.resolveContainerID(ctx, containerName)
	if err != nil {
		return ResourceStats{}, err
	}
	return d.statsOnce(ctx, id, containerName)
}

// statsOnce reads and decodes one stats sample for an id that already exists.
func (d *DockerClient) statsOnce(ctx context.Context, containerID, containerName string) (ResourceStats, error) {
	response, err := d.cli.ContainerStats(ctx, containerID, false)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ResourceStats{}, fmt.Errorf("reading stats of container %q: %w", containerName, ctxErr)
		}
		return ResourceStats{}, fmt.Errorf("reading stats of container %q: %w (%s)", containerName, err, dockerHint)
	}
	defer func() {
		_ = response.Body.Close()
	}()

	var raw container.StatsResponse
	if err := json.NewDecoder(response.Body).Decode(&raw); err != nil {
		return ResourceStats{}, fmt.Errorf("decoding the stats of container %q: %w", containerName, err)
	}
	return resourceStatsFrom(raw), nil
}

// StatsStream pushes one ResourceStats sample every interval until ctx is
// cancelled or an error occurs.
//
// Both returned channels are closed by the producer: the samples channel when the
// stream ends, the error channel after at most one error has been delivered.
// Cancelling ctx stops the sampling goroutine promptly, so a dashboard tab that
// is no longer visible does not leave a poller behind. A non-positive interval is
// replaced by defaultStatsInterval.
func (d *DockerClient) StatsStream(ctx context.Context, containerName string, interval time.Duration) (<-chan ResourceStats, <-chan error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = defaultStatsInterval
	}

	samples := make(chan ResourceStats, 1)
	errs := make(chan error, 1)

	go func() {
		defer close(errs)
		defer close(samples)

		if d == nil || d.cli == nil {
			notifyError(errs, errNilClient)
			return
		}
		id, _, err := d.resolveContainerID(ctx, containerName)
		if err != nil {
			notifyError(errs, err)
			return
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			sample, err := d.statsOnce(ctx, id, containerName)
			if err != nil {
				if ctx.Err() == nil {
					notifyError(errs, err)
				}
				return
			}
			select {
			case samples <- sample:
			case <-ctx.Done():
				return
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}()

	return samples, errs
}

// notifyError delivers err on a buffered error channel that may already be full,
// which makes every producer path non-blocking.
func notifyError(errs chan<- error, err error) {
	if err == nil {
		return
	}
	select {
	case errs <- err:
	default:
	}
}

// LogLine is one line of container output.
type LogLine struct {
	Stream string // "stdout", "stderr" or "system"
	Text   string // the line without its trailing newline
}

// Logs streams the container's output until ctx is cancelled.
//
// tailLines selects how much history is replayed: a negative value means "all",
// zero means "none" (new lines only) and a positive value is a line count. When
// follow is false the stream ends by itself once the history has been delivered.
//
// Both returned channels are closed exactly once by the producer, and cancelling
// ctx closes them promptly: the blocking read is released by closing the response
// body, so no goroutine is left behind. At most one error is delivered before the
// channels close.
func (d *DockerClient) Logs(ctx context.Context, containerName string, tailLines int, follow bool) (<-chan LogLine, <-chan error) {
	if ctx == nil {
		ctx = context.Background()
	}

	lines := make(chan LogLine, logChannelBuffer)
	errs := make(chan error, 1)

	go func() {
		defer close(errs)
		defer close(lines)

		if d == nil || d.cli == nil {
			notifyError(errs, errNilClient)
			return
		}
		id, _, err := d.resolveContainerID(ctx, containerName)
		if err != nil {
			notifyError(errs, err)
			return
		}

		body, err := d.cli.ContainerLogs(ctx, id, container.LogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Follow:     follow,
			Tail:       logTailValue(tailLines),
			Timestamps: false,
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				notifyError(errs, fmt.Errorf("streaming logs of container %q: %w", containerName, ctxErr))
				return
			}
			notifyError(errs, fmt.Errorf("streaming logs of container %q: %w (%s)", containerName, err, dockerHint))
			return
		}
		defer func() {
			_ = body.Close()
		}()

		// Watchdog: closing the body is what unblocks a Follow=true read when the
		// context is cancelled, and it guarantees that the read cannot outlive ctx
		// even if the transport ignored the cancellation.
		stopWatchdog := make(chan struct{})
		defer close(stopWatchdog)
		go func() {
			select {
			case <-ctx.Done():
				_ = body.Close()
			case <-stopWatchdog:
			}
		}()

		readErr := demuxLogStreamErr(body, func(stream, text string) {
			select {
			case lines <- LogLine{Stream: stream, Text: text}:
			case <-ctx.Done():
			}
		})
		if readErr != nil && ctx.Err() == nil {
			notifyError(errs, fmt.Errorf("streaming logs of container %q: %w", containerName, readErr))
		}
	}()

	return lines, errs
}

// logTailValue converts a tail line count into the value the Engine API expects.
// Docker uses the literal "all" for the complete history and a decimal number
// otherwise; there is no separate "no history" token, so 0 is passed through.
func logTailValue(tailLines int) string {
	if tailLines < 0 {
		return "all"
	}
	return strconv.Itoa(tailLines)
}

// demuxLogStream reads a Docker log stream and calls emit for every complete line
// together with the stream it came from.
//
// The Engine API multiplexes stdout and stderr when the container has no TTY:
// each frame is `[1 byte stream id, 3 bytes padding, 4 bytes big-endian length]`
// followed by the payload. With a TTY there is no framing at all and the stream
// is raw text. demuxLogStream detects the shape from the first eight bytes and
// falls back to raw mode when they are not a valid header, so both a multiplexed
// and a TTY container are handled.
//
// Transport errors are swallowed by this entry point, which exists for the
// documented signature and for callers that only care about the lines;
// demuxLogStreamErr reports them.
func demuxLogStream(r io.Reader, emit func(stream, line string)) {
	_ = demuxLogStreamErr(r, emit)
}

// demuxLogStreamErr is demuxLogStream with the transport error reported.
//
// A stream that ends in the middle of a frame (the daemon was killed, the
// connection was cut) is treated as a normal end: the complete lines that arrived
// are emitted and the truncated tail is dropped, because there is no way to tell
// how much of it was real output. An error is returned only for a genuine read
// failure.
func demuxLogStreamErr(r io.Reader, emit func(stream, line string)) error {
	if r == nil || emit == nil {
		return nil
	}
	assembler := newLogLineAssembler(emit)
	if err := demuxInto(r, assembler); err != nil {
		return err
	}
	assembler.flush()
	return nil
}

// demuxInto performs the framing detection and the copy loop, leaving the
// trailing partial line in the assembler.
func demuxInto(r io.Reader, assembler *logLineAssembler) error {
	header := make([]byte, stdCopyHdrSize)
	n, err := io.ReadFull(r, header)
	switch {
	case err == nil:
		stream, size, ok := parseStdCopyHeader(header)
		if ok {
			return copyFramedLogStream(r, header, stream, size, assembler)
		}
		// Not a frame header: this is a TTY stream, so the eight bytes are the
		// first eight characters of output.
		assembler.write(logStreamStdout, header)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		if n == 0 {
			return nil
		}
		// Fewer than eight bytes in total: it cannot be framed.
		assembler.write(logStreamStdout, header[:n])
	default:
		return fmt.Errorf("reading the docker log stream: %w", err)
	}
	return copyRawLogStream(r, assembler)
}

// copyFramedLogStream emits the first frame (whose header has already been read)
// and then every following frame, falling back to raw mode if the framing is lost
// mid-stream.
func copyFramedLogStream(r io.Reader, header []byte, stream string, size uint32, assembler *logLineAssembler) error {
	for {
		if err := copyLogFrame(r, stream, size, assembler); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				// Truncated trailing frame: stop cleanly.
				return nil
			}
			return err
		}

		if _, err := io.ReadFull(r, header); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return fmt.Errorf("reading the docker log frame header: %w", err)
		}

		nextStream, nextSize, ok := parseStdCopyHeader(header)
		if !ok {
			// The daemon switched to an unframed stream (a container restarted
			// with a TTY). Treat the rest of the connection as raw stdout.
			assembler.write(logStreamStdout, header)
			return copyRawLogStream(r, assembler)
		}
		stream, size = nextStream, nextSize
	}
}

// copyLogFrame copies one frame payload of size bytes into the assembler.
//
// A frame that ends early (the daemon was killed or the connection was cut) still
// carries real output, so the bytes that did arrive are handed to the assembler
// and every complete line in them is emitted. What cannot be trusted is the
// unterminated tail of *that* stream, so it is discarded instead of being flushed
// as if it were a whole line.
func copyLogFrame(r io.Reader, stream string, size uint32, assembler *logLineAssembler) error {
	if size == 0 {
		return nil
	}
	payload := make([]byte, size)
	n, err := io.ReadFull(r, payload)
	if n > 0 {
		assembler.write(stream, payload[:n])
	}
	if err != nil {
		assembler.discardPending(stream)
		return err
	}
	return nil
}

// copyRawLogStream copies an unframed (TTY) stream as stdout.
func copyRawLogStream(r io.Reader, assembler *logLineAssembler) error {
	buffer := make([]byte, logReadBufferSize)
	for {
		n, err := r.Read(buffer)
		if n > 0 {
			assembler.write(logStreamStdout, buffer[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("reading the docker log stream: %w", err)
		}
	}
}

// parseStdCopyHeader validates a multiplexing header and returns the stream label
// and the payload size.
//
// Validation is what makes the raw-stream fallback safe: the three padding bytes
// must be zero, the stream id must be one of the four defined values and the size
// must stay below maxLogFrameSize. Plain text virtually never satisfies all
// three, whereas a real frame always does.
func parseStdCopyHeader(header []byte) (stream string, size uint32, ok bool) {
	if len(header) < stdCopyHdrSize {
		return "", 0, false
	}
	if header[1] != 0 || header[2] != 0 || header[3] != 0 {
		return "", 0, false
	}
	switch header[0] {
	case stdioStreamID, stdoutStreamID:
		// stdin never appears in a log stream; mapping id 0 to stdout is
		// therefore harmless and keeps detection permissive.
		stream = logStreamStdout
	case stderrStreamID:
		stream = logStreamStderr
	case systemStreamID:
		stream = logStreamSystem
	default:
		return "", 0, false
	}
	size = binary.BigEndian.Uint32(header[4:stdCopyHdrSize])
	if size > maxLogFrameSize {
		return "", 0, false
	}
	return stream, size, true
}

// logStreamOrder fixes the order in which partial lines are flushed, so that a
// stream ending with an unterminated line is deterministic.
var logStreamOrder = []string{logStreamStdout, logStreamStderr, logStreamSystem}

// logLineAssembler accumulates chunks and emits complete lines, keeping the
// unterminated tail of each stream separately so that interleaved stdout/stderr
// frames cannot corrupt each other's lines.
type logLineAssembler struct {
	emit    func(stream, line string)
	pending map[string][]byte
}

// newLogLineAssembler returns an assembler that hands complete lines to emit.
func newLogLineAssembler(emit func(stream, line string)) *logLineAssembler {
	return &logLineAssembler{
		emit:    emit,
		pending: make(map[string][]byte, len(logStreamOrder)),
	}
}

// write feeds one chunk of one stream into the assembler, emitting every line
// the chunk completes.
func (a *logLineAssembler) write(stream string, chunk []byte) {
	if a == nil || len(chunk) == 0 {
		return
	}
	buffer := append(a.pending[stream], chunk...)
	for {
		index := bytes.IndexByte(buffer, '\n')
		if index < 0 {
			break
		}
		a.emitLine(stream, buffer[:index])
		buffer = buffer[index+1:]
	}
	// Copy the remainder so that the backing array of a large chunk is not
	// retained by a short pending line.
	remainder := make([]byte, len(buffer))
	copy(remainder, buffer)
	a.pending[stream] = remainder
}

// flush emits the unterminated tail of every stream, in logStreamOrder.
func (a *logLineAssembler) flush() {
	if a == nil {
		return
	}
	for _, stream := range logStreamOrder {
		pending := a.pending[stream]
		if len(pending) == 0 {
			delete(a.pending, stream)
			continue
		}
		a.emitLine(stream, pending)
		delete(a.pending, stream)
	}
}

// discardPending drops the unterminated tail of one stream without emitting it,
// which is what a truncated frame requires: the bytes may be the first half of a
// line that will never arrive, and emitting it would invent output.
func (a *logLineAssembler) discardPending(stream string) {
	if a == nil {
		return
	}
	delete(a.pending, stream)
}

// emitLine normalises one raw line and hands it to the consumer. A trailing
// carriage return is stripped because Docker logs on a Windows-backed daemon are
// CRLF terminated.
func (a *logLineAssembler) emitLine(stream string, raw []byte) {
	line := strings.TrimSuffix(string(raw), "\r")
	a.emit(stream, line)
}

// SendCommand runs a Minecraft console command inside the container and returns
// what the HTTP endpoint answered.
//
// The itzg/minecraft-server image ships the `rcon-cli` helper, which reads the
// RCON password and port from the container's own environment and prints the
// server's response; running it with an exec is therefore both simpler and more
// portable than speaking RCON ourselves, because it keeps working when the user
// changes the RCON port or password.
//
// The exec's combined output is collected and returned. A non-zero exit code is
// an error whose message includes the output, because rcon-cli reports failures
// (bad password, server not ready) on stderr with exit code 1. Cancelling ctx
// aborts the exec and releases the hijacked connection.
func (d *DockerClient) SendCommand(ctx context.Context, containerName, command string) (string, error) {
	if d == nil || d.cli == nil {
		return "", errNilClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return "", errors.New("sending a console command: the command is empty")
	}

	id, _, err := d.resolveContainerID(ctx, containerName)
	if err != nil {
		return "", err
	}

	created, err := d.cli.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          rconExecArgs(trimmed),
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", fmt.Errorf("creating an exec in container %q: %w (%s)", containerName, err, dockerHint)
	}

	attached, err := d.cli.ContainerExecAttach(ctx, created.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", fmt.Errorf("attaching to the exec in container %q: %w (%s)", containerName, err, dockerHint)
	}

	var output bytes.Buffer
	readDone := make(chan error, 1)
	go func() {
		// The exec stream is multiplexed exactly like a log stream (the exec has
		// no TTY), so the same demultiplexer applies.
		readDone <- demuxLogStreamErr(attached.Reader, func(_, line string) {
			output.WriteString(line)
			output.WriteByte('\n')
		})
	}()

	select {
	case <-readDone:
	case <-ctx.Done():
		attached.Close()
		// Give the reader goroutine a bounded chance to unwind so that it does
		// not keep the connection alive; ignore the outcome, the buffer is
		// discarded on this path.
		select {
		case <-readDone:
		case <-time.After(execDrainTimeout):
		}
		return "", fmt.Errorf("running %q in container %q: %w", trimmed, containerName, ctx.Err())
	}
	attached.Close()

	text := strings.TrimRight(output.String(), "\n")

	inspect, err := d.cli.ContainerExecInspect(ctx, created.ID)
	if err != nil {
		return text, fmt.Errorf("inspecting the exec in container %q: %w (%s)", containerName, err, dockerHint)
	}
	if inspect.ExitCode != 0 {
		hint := "check `RCON_PASSWORD`/`ENABLE_RCON` in the compose file"
		if strings.TrimSpace(text) == "" {
			text = "(no output)"
		}
		return text, fmt.Errorf("running %q in container %q failed with exit code %d: %s (the itzg image exposes the console through rcon-cli, so %s)", trimmed, containerName, inspect.ExitCode, truncateForError(text), hint)
	}
	return text, nil
}

// rconExecArgs returns the argument vector passed to the container's exec.
//
// The command is kept as a single argv element on purpose: rcon-cli forwards
// everything after its own flags verbatim to the server, so a command such as
// `say hello world` must not be split by mcbox (the server parses it, and it may
// itself contain quotes, spaces and slashes).
func rconExecArgs(command string) []string {
	return []string{"rcon-cli", command}
}

// stopTimeoutSeconds converts a graceful stop duration into the whole seconds the
// Engine API expects, rounding up so that a sub-second timeout does not become
// "kill immediately".
//
// The documented sentinels are preserved: a negative duration means "wait
// indefinitely" (-1) and a zero duration means "do not wait for a graceful stop"
// (0), which is Docker's own semantics for StopOptions.Timeout.
func stopTimeoutSeconds(timeout time.Duration) int {
	switch {
	case timeout < 0:
		return -1
	case timeout == 0:
		return 0
	}
	seconds := int((timeout + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// Stop gracefully stops the named container, giving the Minecraft server timeout
// to save its world and shut down before Docker escalates to SIGKILL.
//
// Minecraft servers must not be killed hard: an interrupted save leaves the world
// in a state Paper has to repair on the next start. 30 seconds is a sensible
// timeout for a vanilla server; a negative timeout waits indefinitely and zero
// kills immediately (see stopTimeoutSeconds).
func (d *DockerClient) Stop(ctx context.Context, containerName string, timeout time.Duration) error {
	if d == nil || d.cli == nil {
		return errNilClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id, _, err := d.resolveContainerID(ctx, containerName)
	if err != nil {
		return err
	}

	seconds := stopTimeoutSeconds(timeout)
	options := container.StopOptions{Timeout: &seconds}
	if err := d.cli.ContainerStop(ctx, id, options); err != nil {
		if isContainerMissing(err) {
			return fmt.Errorf("stopping container %q: %w", containerName, ErrContainerNotFound)
		}
		return fmt.Errorf("stopping container %q: %w (%s)", containerName, err, dockerHint)
	}
	return nil
}

// Restart restarts the named container, again giving it timeout to shut down
// gracefully. It is the normal way to apply a changed server.properties or a
// newly installed plugin.
func (d *DockerClient) Restart(ctx context.Context, containerName string, timeout time.Duration) error {
	if d == nil || d.cli == nil {
		return errNilClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id, _, err := d.resolveContainerID(ctx, containerName)
	if err != nil {
		return err
	}

	seconds := stopTimeoutSeconds(timeout)
	options := container.StopOptions{Timeout: &seconds}
	if err := d.cli.ContainerRestart(ctx, id, options); err != nil {
		if isContainerMissing(err) {
			return fmt.Errorf("restarting container %q: %w", containerName, ErrContainerNotFound)
		}
		return fmt.Errorf("restarting container %q: %w (%s)", containerName, err, dockerHint)
	}
	return nil
}
