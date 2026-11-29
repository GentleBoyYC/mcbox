package main

// Tests for the command layer. Everything asserted here is pure: no TUI is
// started, no Docker daemon is contacted and no real /opt directory is touched.
// That is a hard rule, not a preference — the deployment target is a stranger's
// VPS, so the routing decision and the exit-code contract must be provable on a
// developer laptop with no Docker installed.
//
// The consequence is that DecideRoute, ResolveBaseDir, ExitCodeFor and
// BuildDoctorReport each take their observations as plain arguments. The probes
// that produce those observations (DetectDeploymentState, collectDoctorState) are
// the untested half by design.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GentleBoyYC/mcbox/internal/ui"
)

// -----------------------------------------------------------------------------
// 1. DecideRoute
// -----------------------------------------------------------------------------

func TestDecideRoute(t *testing.T) {
	tests := []struct {
		name  string
		state DeploymentState
		want  RouteMode
	}{
		{
			name:  "compose file present routes to the dashboard",
			state: DeploymentState{BaseDir: "/opt/mcbox", ComposeExists: true},
			want:  RouteDashboard,
		},
		{
			name: "running container without a compose file still routes to the dashboard",
			state: DeploymentState{
				BaseDir:          "/opt/mcbox",
				ContainerRunning: true,
				ContainerExists:  true,
			},
			want: RouteDashboard,
		},
		{
			name:  "nothing deployed routes to the wizard",
			state: DeploymentState{BaseDir: "/opt/mcbox"},
			want:  RouteWizard,
		},
		{
			// A probe that could not read the deployment directory proves nothing,
			// so the wizard is the safe answer: it re-checks the host and surfaces
			// the error, instead of opening a dashboard for a server that may not
			// exist.
			name:  "a broken probe routes to the wizard rather than guessing",
			state: DeploymentState{BaseDir: "/opt/mcbox", Err: errors.New("permission denied")},
			want:  RouteWizard,
		},
		{
			name: "a broken probe does not route to the dashboard even if the other fields look promising",
			state: DeploymentState{
				BaseDir:       "/opt/mcbox",
				ComposeExists: true,
				Err:           errors.New("stat /opt/mcbox: permission denied"),
			},
			want: RouteWizard,
		},
		{
			// A stopped container is not a deployment to inspect, it is a deployment
			// to redo: the wizard re-plans memory and rewrites the compose file.
			name: "an existing but stopped container routes to the wizard",
			state: DeploymentState{
				BaseDir:          "/opt/mcbox",
				ContainerExists:  true,
				ContainerRunning: false,
			},
			want: RouteWizard,
		},
		{
			name: "a container that exists, is stopped, and has no compose file routes to the wizard",
			state: DeploymentState{
				BaseDir:         "/opt/mcbox",
				ContainerExists: true,
			},
			want: RouteWizard,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := DecideRoute(test.state)
			if got != test.want {
				t.Fatalf("DecideRoute(%+v) = %v (%d), want %v (%d)",
					test.state, got, got, test.want, test.want)
			}
		})
	}
}

// TestDecideRouteZeroValueNeverPanics is the belt-and-braces guard: the zero value
// is what a caller gets if it forgets to run a probe, and it must route to the
// wizard rather than nil-panic or silently claim a deployment exists.
func TestDecideRouteZeroValueNeverPanics(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("DecideRoute panicked on the zero DeploymentState: %v", recovered)
		}
	}()

	var zero DeploymentState
	if got := DecideRoute(zero); got != RouteWizard {
		t.Fatalf("DecideRoute(zero) = %v, want RouteWizard: an unprobed state must not claim a deployment", got)
	}

	// A partially filled state (only BaseDir) is the shape a caller produces when
	// it stops after the filesystem check; it must behave the same way.
	if got := DecideRoute(DeploymentState{BaseDir: "/opt/mcbox"}); got != RouteWizard {
		t.Fatalf("DecideRoute(BaseDir only) = %v, want RouteWizard", got)
	}
}

// TestDecideRouteIsTotal over the full cross product of the four inputs: whatever
// combination of booleans is handed over, the answer must be one of the two known
// routes. That is what "total function" means here — no third value can leak out.
func TestDecideRouteIsTotal(t *testing.T) {
	booleanStates := []bool{false, true}
	for _, compose := range booleanStates {
		for _, running := range booleanStates {
			for _, exists := range booleanStates {
				for _, broken := range booleanStates {
					state := DeploymentState{
						BaseDir:          "/opt/mcbox",
						ComposeExists:    compose,
						ContainerRunning: running,
						ContainerExists:  exists,
					}
					if broken {
						state.Err = errors.New("probe failed")
					}
					got := DecideRoute(state)
					if got != RouteWizard && got != RouteDashboard {
						t.Fatalf("DecideRoute(%+v) = %d, which is neither route", state, got)
					}
					if broken && got != RouteWizard {
						t.Fatalf("DecideRoute(%+v) = %v, want RouteWizard for a broken probe", state, got)
					}
				}
			}
		}
	}
}

// -----------------------------------------------------------------------------
// 2. Deployment-directory resolution
// -----------------------------------------------------------------------------

func TestResolveBaseDir(t *testing.T) {
	optDir := "/opt/mcbox"
	homeDir := "/home/mc/.mcbox"

	tests := []struct {
		name       string
		candidates []string
		existing   map[string]bool
		want       string
	}{
		{
			name:       "prefers /opt/mcbox when it exists",
			candidates: []string{optDir, homeDir},
			existing:   map[string]bool{optDir: true, homeDir: true},
			want:       optDir,
		},
		{
			name:       "falls back to ~/.mcbox when /opt does not exist",
			candidates: []string{optDir, homeDir},
			existing:   map[string]bool{homeDir: true},
			want:       homeDir,
		},
		{
			// Nothing exists yet: the fallback (last candidate) is returned so the
			// caller knows which directory to create. Returning "" here would force
			// every caller to duplicate the preference order.
			name:       "returns the fallback when no candidate exists",
			candidates: []string{optDir, homeDir},
			existing:   map[string]bool{},
			want:       homeDir,
		},
		{
			name:       "single candidate that exists",
			candidates: []string{optDir},
			existing:   map[string]bool{optDir: true},
			want:       optDir,
		},
		{
			name:       "single candidate that does not exist still returns it",
			candidates: []string{optDir},
			existing:   map[string]bool{},
			want:       optDir,
		},
		{
			name:       "empty candidate list yields the empty string",
			candidates: nil,
			existing:   map[string]bool{},
			want:       "",
		},
		{
			name:       "blank candidates are skipped rather than chosen",
			candidates: []string{"", "  ", homeDir},
			existing:   map[string]bool{homeDir: true},
			want:       homeDir,
		},
		{
			name:       "first existing candidate wins even when later ones also exist",
			candidates: []string{"/first", "/second", "/third"},
			existing:   map[string]bool{"/second": true, "/third": true},
			want:       "/second",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exists := func(path string) bool { return test.existing[path] }
			if got := ResolveBaseDir(test.candidates, exists); got != test.want {
				t.Fatalf("ResolveBaseDir(%v) = %q, want %q", test.candidates, got, test.want)
			}
		})
	}
}

func TestResolveBaseDirNilExistsDoesNotPanic(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("ResolveBaseDir panicked on a nil exists func: %v", recovered)
		}
	}()
	// A nil probe cannot confirm anything, so the fallback is the honest answer.
	if got := ResolveBaseDir([]string{"/opt/mcbox", "/home/u/.mcbox"}, nil); got != "/home/u/.mcbox" {
		t.Fatalf("ResolveBaseDir(nil exists) = %q, want the fallback", got)
	}
}

func TestDefaultBaseDirCandidatesPrefersOpt(t *testing.T) {
	candidates := defaultBaseDirCandidates("/home/mc")
	if len(candidates) != 2 {
		t.Fatalf("defaultBaseDirCandidates returned %d candidates, want 2: %v", len(candidates), candidates)
	}
	if candidates[0] != DefaultOptBaseDir {
		t.Fatalf("first candidate = %q, want %q", candidates[0], DefaultOptBaseDir)
	}
	if !strings.Contains(candidates[1], fallbackBaseDirName) {
		t.Fatalf("fallback candidate = %q, want it to contain %q", candidates[1], fallbackBaseDirName)
	}

	// With no HOME the fallback must stay relative rather than becoming "/.mcbox".
	noHome := defaultBaseDirCandidates("")
	if len(noHome) != 2 || strings.HasPrefix(noHome[1], "/") {
		t.Fatalf("defaultBaseDirCandidates(\"\") = %v, want a relative fallback", noHome)
	}
}

// -----------------------------------------------------------------------------
// 3. Ctrl+C / Q cleanliness (error -> exit code)
// -----------------------------------------------------------------------------

func TestExitCodeForCleanQuit(t *testing.T) {
	cleanQuits := []struct {
		name string
		err  error
	}{
		{name: "nil error", err: nil},
		{name: "ErrUserQuit sentinel", err: ErrUserQuit},
		{name: "wrapped ErrUserQuit", err: fmt.Errorf("dashboard: %w", ErrUserQuit)},
		{name: "context.Canceled from a signal", err: context.Canceled},
		{name: "wrapped context.Canceled", err: fmt.Errorf("wizard: %w", context.Canceled)},
		{
			// The wizard translates its own abort into this sentinel, so the
			// command layer never needs to import the form library to recognise a
			// clean quit.
			name: "the wizard's abort sentinel",
			err:  fmt.Errorf("wizard: %w", ui.ErrWizardAborted),
		},
	}

	for _, test := range cleanQuits {
		t.Run(test.name, func(t *testing.T) {
			if got := ExitCodeFor(test.err); got != ExitOK {
				t.Fatalf("ExitCodeFor(%v) = %d, want %d: a deliberate quit must exit 0", test.err, got, ExitOK)
			}
		})
	}
}

func TestExitCodeForRealErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{
			name: "a runtime failure is exit 1",
			err:  errors.New("starting container: docker: no such image"),
			want: ExitFailure,
		},
		{
			name: "a wrapped runtime failure is still exit 1",
			err:  fmt.Errorf("deploying: %w", errors.New("permission denied")),
			want: ExitFailure,
		},
		{
			name: "an explicit preflight sentinel is exit 2",
			err:  ErrPreflight,
			want: ExitPreflight,
		},
		{
			name: "a wrapped preflight sentinel is exit 2",
			err:  fmt.Errorf("no deployment in /opt/mcbox: %w", ErrPreflight),
			want: ExitPreflight,
		},
		{
			name: "a usage error is exit 2",
			err:  fmt.Errorf("%w: unknown flag: --dri", ErrUsage),
			want: ExitPreflight,
		},
		{
			// No terminal is an environment limitation ("cannot do that here"),
			// not a crash: a script that pipes into mcbox must be able to tell it
			// apart from a real TUI failure.
			name: "no terminal is exit 2",
			err:  fmt.Errorf("%w: standard input is not a terminal", ui.ErrNoTerminal),
			want: ExitPreflight,
		},
		{
			name: "the wizard's preflight verdict is exit 2",
			err:  fmt.Errorf("%w: docker: daemon not reachable", ui.ErrPreflightFailed),
			want: ExitPreflight,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ExitCodeFor(test.err); got != test.want {
				t.Fatalf("ExitCodeFor(%v) = %d, want %d", test.err, got, test.want)
			}
		})
	}
}

// TestExitCodeForOnlyReturnsDocumentedCodes pins the contract scripts rely on:
// the process only ever exits 0, 1 or 2, and a clean quit never leaks a failure.
func TestExitCodeForOnlyReturnsDocumentedCodes(t *testing.T) {
	inputs := []error{
		nil,
		ErrUserQuit,
		ErrPreflight,
		ErrUsage,
		context.Canceled,
		context.DeadlineExceeded,
		ui.ErrWizardAborted,
		ui.ErrPreflightFailed,
		ui.ErrNoTerminal,
		errors.New("boom"),
		fmt.Errorf("wrapped: %w", ErrPreflight),
		fmt.Errorf("%w: wrapped: %v", ErrUsage, errors.New("boom")),
	}
	for _, err := range inputs {
		code := ExitCodeFor(err)
		if code != ExitOK && code != ExitFailure && code != ExitPreflight {
			t.Fatalf("ExitCodeFor(%v) = %d, which is not one of the documented exit codes", err, code)
		}
	}
}

// -----------------------------------------------------------------------------
// 4. `version` and the command tree
// -----------------------------------------------------------------------------

func TestVersionCommandPrintsNonEmptyString(t *testing.T) {
	if strings.TrimSpace(version) == "" {
		t.Fatal("the version variable is empty: it must default to a printable value even without ldflags")
	}

	text := versionText()
	if strings.TrimSpace(text) == "" {
		t.Fatal("versionText() returned an empty string")
	}
	if !strings.Contains(text, version) {
		t.Fatalf("versionText() = %q, want it to contain the version %q", text, version)
	}
	for _, want := range []string{"mcbox", "commit:", "go:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("versionText() = %q, want it to contain %q", text, want)
		}
	}

	// Run the real subcommand through a real command tree, capturing its output:
	// this is the only test that exercises cobra end to end, and it never touches
	// internal/ui because RunE for `version` prints and returns.
	root := newRootCmd()
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs([]string{"version"})

	if err := root.Execute(); err != nil {
		t.Fatalf("mcbox version returned an error: %v (stderr: %s)", err, errOut.String())
	}
	if strings.TrimSpace(out.String()) == "" {
		t.Fatal("mcbox version printed nothing")
	}
	if !strings.Contains(out.String(), version) {
		t.Fatalf("mcbox version printed %q, want it to contain %q", out.String(), version)
	}
}

func TestRootCommandTree(t *testing.T) {
	root := newRootCmd()

	if root.Name() != "mcbox" {
		t.Fatalf("root command name = %q, want %q", root.Name(), "mcbox")
	}

	wantSubcommands := map[string]bool{
		"wizard":    false,
		"dashboard": false,
		"doctor":    false,
		"version":   false,
	}
	for _, sub := range root.Commands() {
		if _, ok := wantSubcommands[sub.Name()]; ok {
			wantSubcommands[sub.Name()] = true
		}
	}
	for name, found := range wantSubcommands {
		if !found {
			available := make([]string, 0, len(root.Commands()))
			for _, sub := range root.Commands() {
				available = append(available, sub.Name())
			}
			t.Fatalf("subcommand %q is missing; the tree only has %v", name, available)
		}
	}

	// Find is what cobra uses to resolve `mcbox doctor`; asserting through it
	// proves the subcommands are reachable by name, not merely present in a slice.
	for name := range wantSubcommands {
		found, _, err := root.Find([]string{name})
		if err != nil {
			t.Fatalf("root.Find(%q) returned an error: %v", name, err)
		}
		if found == nil || found.Name() != name {
			t.Fatalf("root.Find(%q) resolved to %v, want the %q command", name, found, name)
		}
	}
}

func TestRootCommandRegistersDirFlag(t *testing.T) {
	root := newRootCmd()

	flag := root.PersistentFlags().Lookup("dir")
	if flag == nil {
		t.Fatal("the persistent --dir flag is not registered")
	}
	if flag.DefValue != "" {
		t.Fatalf("--dir default = %q, want the empty string so the resolver picks the default", flag.DefValue)
	}
	if !strings.Contains(flag.Usage, "deployment directory") {
		t.Fatalf("--dir usage text = %q, want it to describe the deployment directory", flag.Usage)
	}

	// Every subcommand must inherit the flag, which is the point of registering it
	// as persistent: `mcbox doctor --dir /srv/mc` has to work.
	root2 := newRootCmd()
	root2.SetArgs([]string{"--dir", "/srv/mc"})
	var out, errOut bytes.Buffer
	root2.SetOut(&out)
	root2.SetErr(&errOut)

	// Parsing only (no subcommand): Execute would run the default route and try to
	// start a TUI, so only the flags are resolved here.
	if err := root2.ParseFlags([]string{"--dir", "/srv/mc"}); err != nil {
		t.Fatalf("parsing --dir failed: %v", err)
	}
	if got, err := root2.PersistentFlags().GetString("dir"); err != nil || got != "/srv/mc" {
		t.Fatalf("--dir parsed to %q (err %v), want %q", got, err, "/srv/mc")
	}
}

func TestRootCommandSilencesUsageOnRuntimeErrors(t *testing.T) {
	root := newRootCmd()
	if !root.SilenceUsage {
		t.Fatal("SilenceUsage must be true so a runtime failure prints one line, not the whole help text")
	}
	if !root.SilenceErrors {
		t.Fatal("SilenceErrors must be true so main() is the only place that prints the error")
	}
}

// TestRootCommandRejectsStrayArguments proves the argument contract: `mcbox` with
// a positional argument is a usage error rather than silently ignored input.
func TestRootCommandRejectsStrayArguments(t *testing.T) {
	root := newRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"deploy"})

	err := root.Execute()
	if err == nil {
		t.Fatal("mcbox deploy was accepted, but no such subcommand exists")
	}
}

// TestUsageErrorsExitTwo pins the contract that a typo is exit 2, not exit 1.
//
// This is the one place cobra needs help: SetFlagErrorFunc only sees flag errors,
// so an unknown *command* would otherwise reach main() untagged and exit 1. The
// rootArgs/noArgs validators exist for exactly that, and this test is what stops
// them being refactored away.
func TestUsageErrorsExitTwo(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "unknown subcommand", args: []string{"deploy"}},
		{name: "typo'd subcommand", args: []string{"docotr"}},
		{name: "unknown flag", args: []string{"doctor", "--dri", "/tmp/x"}},
		{name: "stray argument to version", args: []string{"version", "extra"}},
		{name: "stray argument to doctor", args: []string{"doctor", "extra"}},
		{name: "stray argument to wizard", args: []string{"wizard", "extra"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Execute on a throwaway tree so the flags of the other subtests stay
			// untouched, and capture the output so usage text does not spam the log.
			root := newRootCmd()
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			root.SetArgs(test.args)

			err := root.Execute()
			if err == nil {
				t.Fatalf("mcbox %v was accepted, want a usage error", test.args)
			}
			if code := ExitCodeFor(err); code != ExitPreflight {
				t.Fatalf("ExitCodeFor(mcbox %v) = %d, want %d (a malformed command line is a usage error)",
					test.args, code, ExitPreflight)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// 5. The doctor report builder
// -----------------------------------------------------------------------------

// healthyDoctorState is a synthetic, fully working host: 8 GiB of RAM, Docker up,
// free ports, a compose file and a running container.
func healthyDoctorState() DoctorState {
	return DoctorState{
		BaseDir:             "/opt/mcbox",
		DeployEntries:       []string{"backups/", "data/", "docker-compose.yml"},
		ComposeExists:       true,
		DataDir:             "/opt/mcbox/data",
		DataDirExists:       true,
		HostTotalMB:         8192,
		HostAvailableMB:     6144,
		CPUCores:            4,
		JavaPort:            25565,
		BedrockPort:         19132,
		DockerErr:           nil,
		ContainerName:       "mcbox-my-world",
		ContainerExists:     true,
		ContainerState:      "running",
		ContainerStatusText: "Up 3 minutes (healthy)",
		ContainerHealth:     "healthy",
	}
}

func TestBuildDoctorReportHealthyHostIsOK(t *testing.T) {
	checks, blocking := BuildDoctorReport(healthyDoctorState())
	if blocking {
		t.Fatalf("a healthy host was reported as blocking; checks: %+v", checks)
	}
	if len(checks) == 0 {
		t.Fatal("BuildDoctorReport returned no checks for a fully populated state")
	}
	for _, check := range checks {
		if check.Status == DoctorBlocking {
			t.Fatalf("check %q/%q is blocking on a healthy host: %s", check.Section, check.Label, check.Value)
		}
	}
	// The verdict must be visible in the rendered text too, since that is all the
	// operator over SSH actually sees.
	var out bytes.Buffer
	if err := renderDoctorReport(&out, healthyDoctorState(), checks); err != nil {
		t.Fatalf("renderDoctorReport returned an error: %v", err)
	}
	if !strings.Contains(out.String(), "[ok") {
		t.Fatalf("the report contains no ok lines:\n%s", out.String())
	}
	if strings.Contains(out.String(), "FAIL") {
		t.Fatalf("the report claims a failure on a healthy host:\n%s", out.String())
	}
}

func TestBuildDoctorReportLowRAMIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.HostTotalMB = 1024 // below core.MinHostMemoryMB
	state.HostAvailableMB = 512

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("a host with %d MB of RAM was not reported as blocking; checks: %+v", state.HostTotalMB, checks)
	}

	memoryCheck, found := findCheck(checks, "memory")
	if !found {
		t.Fatal("the report has no memory check")
	}
	if memoryCheck.Status != DoctorBlocking {
		t.Fatalf("memory check status = %v, want blocking", memoryCheck.Status)
	}
	if memoryCheck.Hint == "" {
		t.Fatal("the blocking memory check carries no actionable hint (CLAUDE.md §4.5)")
	}

	// Exit-code-wise, a blocking doctor must not look healthy to a monitoring
	// script: this is what makes `mcbox doctor` usable from cron.
	if code := ExitCodeFor(fmt.Errorf("doctor found blocking problems")); code != ExitFailure {
		t.Fatalf("ExitCodeFor(doctor failure) = %d, want %d", code, ExitFailure)
	}
}

// TestBuildDoctorReportZeroRAMIsBlocking covers the "could not be read" branch: an
// unknown host must not be silently treated as healthy either.
func TestBuildDoctorReportZeroRAMIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.HostTotalMB = 0
	state.HostAvailableMB = 0

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("a host whose RAM could not be read was reported healthy; checks: %+v", checks)
	}
	if check, ok := findCheck(checks, "memory"); !ok || check.Status != DoctorBlocking {
		t.Fatalf("memory check = %+v (found=%v), want a blocking check", check, ok)
	}
}

func TestBuildDoctorReportDockerDownIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.DockerErr = errors.New("cannot connect to the Docker daemon at unix:///var/run/docker.sock")

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("a dead Docker daemon was not reported as blocking; checks: %+v", checks)
	}
	daemon, found := findCheck(checks, "daemon")
	if !found {
		t.Fatal("the report has no docker daemon check")
	}
	if daemon.Status != DoctorBlocking {
		t.Fatalf("daemon check status = %v, want blocking", daemon.Status)
	}
	// The hint must repeat the underlying error and name the fix; "docker is
	// down" alone sends the operator to a search engine.
	for _, want := range []string{"systemctl", "docker"} {
		if !strings.Contains(daemon.Hint, want) {
			t.Fatalf("daemon hint %q does not mention %q", daemon.Hint, want)
		}
	}
}

func TestBuildDoctorReportStoppedContainerIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.ContainerState = "exited"
	state.ContainerStatusText = "Exited (137) 2 minutes ago"
	state.ContainerHealth = ""

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("an exited container was not reported as blocking; checks: %+v", checks)
	}
	container, found := findCheck(checks, "container")
	if !found {
		t.Fatal("the report has no container check")
	}
	if container.Status != DoctorBlocking {
		t.Fatalf("container check status = %v, want blocking", container.Status)
	}
	if !strings.Contains(container.Value, "137") {
		t.Fatalf("container check value %q does not carry docker's own status text", container.Value)
	}
}

// TestBuildDoctorReportPortInUseSemantics pins the one non-obvious rule: the
// port being busy is expected when mcbox's own server is running, and blocking
// only when nothing explains it.
func TestBuildDoctorReportPortInUseSemantics(t *testing.T) {
	t.Run("port busy with a deployed compose file is only a warning", func(t *testing.T) {
		state := healthyDoctorState()
		state.JavaPortInUse = true
		checks, blocking := BuildDoctorReport(state)
		if blocking {
			t.Fatalf("an expected busy port was reported as blocking; checks: %+v", checks)
		}
		port, found := findCheck(checks, "java port 25565")
		if !found || port.Status != DoctorWarn {
			t.Fatalf("java port check = %+v (found=%v), want a warning", port, found)
		}
	})

	t.Run("port busy with nothing deployed is blocking", func(t *testing.T) {
		state := healthyDoctorState()
		state.ComposeExists = false
		state.JavaPortInUse = true
		checks, blocking := BuildDoctorReport(state)
		if !blocking {
			t.Fatalf("an unexplained busy port was not reported as blocking; checks: %+v", checks)
		}
	})
}

func TestBuildDoctorReportBedrockPortIsOptional(t *testing.T) {
	state := healthyDoctorState()
	state.BedrockEnabled = false
	state.BedrockPortInUse = true

	checks, blocking := BuildDoctorReport(state)
	if blocking {
		t.Fatalf("a busy bedrock port blocked a deployment that does not publish it; checks: %+v", checks)
	}
	bedrock, found := findCheck(checks, "bedrock port 19132")
	if !found || bedrock.Status != DoctorWarn {
		t.Fatalf("bedrock check = %+v (found=%v), want a warning", bedrock, found)
	}
}

func TestBuildDoctorReportUnhealthyContainerIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.ContainerHealth = "unhealthy"
	state.ContainerStatusText = "Up 5 minutes (unhealthy)"

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("an unhealthy container was reported healthy; checks: %+v", checks)
	}
	container, found := findCheck(checks, "container")
	if !found || container.Status != DoctorBlocking {
		t.Fatalf("container check = %+v (found=%v), want blocking", container, found)
	}
}

func TestBuildDoctorReportMissingWorldDirIsBlocking(t *testing.T) {
	state := healthyDoctorState()
	state.DataDirExists = false

	checks, blocking := BuildDoctorReport(state)
	if !blocking {
		t.Fatalf("a missing world directory was not reported as blocking; checks: %+v", checks)
	}
	world, found := findCheck(checks, "world dir")
	if !found || world.Status != DoctorBlocking {
		t.Fatalf("world dir check = %+v (found=%v), want blocking", world, found)
	}
}

// TestBuildDoctorReportNothingDeployedIsNotBlocking: a brand-new box is not
// broken. Doctor must say "nothing here yet" and exit 0, so that the installer can
// run it as a health check before the wizard has ever executed.
func TestBuildDoctorReportNothingDeployedIsNotBlocking(t *testing.T) {
	state := DoctorState{
		BaseDir:         "/opt/mcbox",
		HostTotalMB:     8192,
		HostAvailableMB: 7000,
		CPUCores:        4,
		JavaPort:        25565,
		BedrockPort:     19132,
	}
	checks, blocking := BuildDoctorReport(state)
	if blocking {
		t.Fatalf("an undeployed host was reported as blocking; checks: %+v", checks)
	}
	if _, found := findCheck(checks, "compose file"); !found {
		t.Fatal("the report does not mention the missing compose file")
	}
}

func TestBuildDoctorReportZeroValueNeverPanics(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("BuildDoctorReport panicked on the zero DoctorState: %v", recovered)
		}
	}()
	checks, blocking := BuildDoctorReport(DoctorState{})
	if len(checks) == 0 {
		t.Fatal("BuildDoctorReport(zero) returned no checks")
	}
	if !blocking {
		t.Fatal("BuildDoctorReport(zero) claimed a host with 0 MB of RAM is healthy")
	}
}

// TestRenderDoctorReportAlwaysProducesText: the report is the whole product of
// `mcbox doctor` over SSH, so it must never be empty and must name the directory.
func TestRenderDoctorReportAlwaysProducesText(t *testing.T) {
	state := healthyDoctorState()
	checks, _ := BuildDoctorReport(state)

	var out bytes.Buffer
	if err := renderDoctorReport(&out, state, checks); err != nil {
		t.Fatalf("renderDoctorReport returned an error: %v", err)
	}
	text := out.String()
	for _, want := range []string{"mcbox doctor", state.BaseDir, "Host", "Ports", "Docker", "Deployment"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the report does not contain %q:\n%s", want, text)
		}
	}
}

// -----------------------------------------------------------------------------
// Deployment compose parsing (the input to DashboardConfig)
// -----------------------------------------------------------------------------

func TestComposeLooksValid(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "a real generated file", content: "name: \"mcbox-x\"\n\nservices:\n  minecraft:\n    image: \"x\"\n", want: true},
		{name: "empty content", content: "", want: false},
		{name: "only whitespace", content: "  \n\t\n", want: false},
		{name: "no services key", content: "name: \"x\"\n", want: false},
		{name: "a half-written file", content: "name: \"x\"\nserv", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := composeLooksValid([]byte(test.content)); got != test.want {
				t.Fatalf("composeLooksValid(%q) = %v, want %v", test.content, got, test.want)
			}
		})
	}
}

func TestParseDeploymentCompose(t *testing.T) {
	// A byte-for-byte sample of what core.GenerateCompose writes, Geyser enabled.
	const content = `# Generated by mcbox. Edit by hand only if you also stop using mcbox to deploy.
name: "mcbox-my-world"

services:
  minecraft:
    image: "itzg/minecraft-server:latest"
    container_name: "mcbox-my-world"
    restart: "unless-stopped"
    environment:
      EULA: "TRUE"
      TYPE: "PAPER"
      VERSION: "1.21.4"
      MEMORY: "6144M"
      UID: "1000"
      GID: "1000"
    ports:
      - "25565:25565"
      - "19132:19132/udp"
      - "19132:19132/tcp"
    volumes:
      - "/opt/mcbox/data:/data"
`

	info := ParseDeploymentCompose(content)

	if info.ContainerName != "mcbox-my-world" {
		t.Fatalf("ContainerName = %q, want %q", info.ContainerName, "mcbox-my-world")
	}
	if info.DataDir != "/opt/mcbox/data" {
		t.Fatalf("DataDir = %q, want %q", info.DataDir, "/opt/mcbox/data")
	}
	if info.JavaPort != 25565 {
		t.Fatalf("JavaPort = %d, want 25565", info.JavaPort)
	}
	if info.BedrockPort != 19132 {
		t.Fatalf("BedrockPort = %d, want 19132", info.BedrockPort)
	}
	if !info.BedrockEnabled() {
		t.Fatal("BedrockEnabled() = false, but the file publishes a UDP port")
	}
	if info.CoreType != "PAPER" {
		t.Fatalf("CoreType = %q, want %q", info.CoreType, "PAPER")
	}
	if info.MCVersion != "1.21.4" {
		t.Fatalf("MCVersion = %q, want %q", info.MCVersion, "1.21.4")
	}
	if info.UID != 1000 || info.GID != 1000 {
		t.Fatalf("UID/GID = %d/%d, want 1000/1000", info.UID, info.GID)
	}
}

func TestParseDeploymentComposeWithoutGeyser(t *testing.T) {
	const content = `services:
  minecraft:
    container_name: "mcbox-solo"
    ports:
      - "25566:25566"
    volumes:
      - "./data:/data"
`
	info := ParseDeploymentCompose(content)
	if info.JavaPort != 25566 {
		t.Fatalf("JavaPort = %d, want 25566", info.JavaPort)
	}
	if info.BedrockEnabled() || info.BedrockPort != 0 {
		t.Fatalf("BedrockPort = %d (enabled=%v), want 0/false", info.BedrockPort, info.BedrockEnabled())
	}
	if info.DataDir != "./data" {
		t.Fatalf("DataDir = %q, want ./data", info.DataDir)
	}
}

func TestParseDeploymentComposeGarbageDoesNotPanic(t *testing.T) {
	for _, content := range []string{"", "\x00\xff", "not: yaml: at: all", "services:\n  - :"} {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					t.Fatalf("ParseDeploymentCompose(%q) panicked: %v", content, recovered)
				}
			}()
			_ = ParseDeploymentCompose(content)
		}()
	}
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

// findCheck returns the check with the given label.
func findCheck(checks []DoctorCheck, label string) (DoctorCheck, bool) {
	for _, check := range checks {
		if check.Label == label {
			return check, true
		}
	}
	return DoctorCheck{}, false
}
