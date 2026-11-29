// Command mcbox is the single entrypoint for the mcbox appliance.
//
// The command tree lives in root.go; this file only owns the process boundary:
// the build identity, the signal handling and the exit code. That split is
// deliberate — everything in main() is untestable because it ends in os.Exit, so
// it is kept to the smallest possible surface.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
)

// Build identity. Both are overridable at link time:
//
//	go build -ldflags "-X main.version=1.2.3 -X main.commit=$(git rev-parse --short HEAD)"
//
// The defaults are what a `go run .` or a plain `go build` reports, so a binary
// built without ldflags is honest about being a development build rather than
// claiming a release number it does not have.
var (
	version = "dev"
	commit  = ""
)

// forceExitCode is the code an interrupted second time returns. 130 is the
// conventional "terminated by SIGINT" status a shell reports, so a wrapper script
// can tell a deliberate force-quit apart from a failure.
const forceExitCode = 130

// main is the process boundary: it installs the exit code and nothing else.
func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run builds the command tree, executes it and maps the outcome to an exit code.
//
// It takes its streams as arguments so that the tests can drive the real tree
// (including `version`) without touching the process's own stdout.
//
// The context is cancelled by Ctrl+C or SIGTERM. Cancelling is what lets a TUI
// unwind and return instead of being killed: a killed Bubble Tea program leaves
// the terminal in raw mode with the alternate screen still active, which is the
// "my SSH session is now broken" bug this project must never ship.
func run(args []string, stdout, stderr io.Writer) int {
	ctx, stop, interrupted := interruptContext()
	defer stop()

	root := newRootCmd()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetIn(os.Stdin)

	execErr := root.ExecuteContext(ctx)
	if interrupted() {
		// A signal arrived. reportInterrupt explains the outcome once; whatever the
		// command managed to return afterwards must not print a second message.
		return reportInterrupt(stderr, execErr)
	}
	if execErr == nil {
		return ExitOK
	}

	// A usage error is the one case where the usage text is worth printing, and
	// newRootCmd has already un-silenced it on the offending command; all that is
	// left here is the message and exit code 2.
	if errors.Is(execErr, ErrUsage) {
		fmt.Fprintf(stderr, "mcbox: %v\n", execErr)
		return ExitPreflight
	}

	code := ExitCodeFor(execErr)
	if code == ExitOK {
		// ErrUserQuit: the operator pressed Q or Ctrl+C. Quietly hand the terminal
		// back to the shell. Printing anything here is what makes an SSH takeover
		// feel like a crash.
		return ExitOK
	}
	fmt.Fprintf(stderr, "mcbox: %v\n", execErr)
	return code
}

// interruptContext returns a context that is cancelled by Ctrl+C / SIGTERM, a
// stop function and a predicate reporting whether a signal was observed.
//
// A second signal force-exits. That is the escape hatch for a TUI that is wedged
// (a Docker socket that never answers), and it is why the first signal is handled
// rather than terminating: terminating on the first Ctrl+C is what strands a raw
// terminal.
func interruptContext() (ctx context.Context, stop func(), interrupted func() bool) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	var seen bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-signals:
				if seen {
					// Second Ctrl+C: the operator has decided. Leave without
					// letting a wedged goroutine hold the terminal hostage.
					os.Exit(forceExitCode)
				}
				seen = true
				cancel()
			case <-ctx.Done():
				return
			}
		}
	}()

	stop = func() {
		signal.Stop(signals)
		cancel()
		<-done
	}
	interrupted = func() bool { return seen }
	return ctx, stop, interrupted
}

// reportInterrupt decides what to say (and what to exit with) when a signal
// arrived while a command was running.
//
// The rule is that a Ctrl+C is a clean quit, not an error: exit 0 and print
// nothing, exactly like pressing Q in the dashboard. The exception is a command
// that had already failed for its own reason before the signal landed, whose
// message is more useful than silence.
func reportInterrupt(stderr io.Writer, execErr error) int {
	if execErr == nil || errors.Is(execErr, context.Canceled) || errors.Is(execErr, ErrUserQuit) {
		return ExitOK
	}
	code := ExitCodeFor(execErr)
	if code == ExitOK {
		return ExitOK
	}
	fmt.Fprintf(stderr, "mcbox: interrupted: %v\n", execErr)
	return code
}

// versionText is what `mcbox version` prints.
//
// It names the build, the commit when one was linked in, and the exact Go runtime
// and target the binary was built with. That last part is not decoration: a
// crash report that does not say whether the binary is linux/arm64 or linux/amd64
// costs a support round trip.
func versionText() string {
	return fmt.Sprintf("mcbox %s\ncommit: %s\ngo: %s %s/%s\n",
		version,
		displayOr(resolveCommit(), "unknown (built without -ldflags -X main.commit=...)"),
		goRuntimeVersion(),
		goRuntimeGOOS(),
		goRuntimeGOARCH(),
	)
}

// resolveCommit returns the linked-in commit, or "" when the build did not
// provide one.
func resolveCommit() string { return commit }

// goRuntimeVersion returns the Go release the binary was built with.
func goRuntimeVersion() string { return runtime.Version() }

// goRuntimeGOOS returns the OS the binary targets.
func goRuntimeGOOS() string { return runtime.GOOS }

// goRuntimeGOARCH returns the architecture the binary targets.
func goRuntimeGOARCH() string { return runtime.GOARCH }
