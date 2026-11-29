package ui

// Terminal hand-back.
//
// When a Bubble Tea program using the alternate screen exits, the terminal is
// restored to the main buffer, but two things can still be in flight:
//
//  1. The terminal's reply to the DA1 device-attribute query that lipgloss/bubbletea
//     sends at startup ("ESC[?1;0c" on a vt100-compatible terminal, "ESC[?62;22c"
//     on others). If the reply arrives after the program has closed stdin, the
//     kernel still has it buffered, and the shell reads it as input. The operator
//     then sees a corrupted prompt such as `1;0cubuntu@host:~$`.
//  2. Any other unsolicited terminal response (cursor position reports, etc.).
//
// The fix is to consume whatever is pending before returning to the shell. Doing
// it wrong is worse than not doing it — a blocking read on a terminal that has
// nothing pending would hang the exit — so the drain is bounded by a short
// deadline and only runs when stdin really is a terminal.

import (
	"os"
	"time"
)

const (
	// terminalDrainBudget is how long the drain may take in total. A terminal
	// that is going to answer does so within a few milliseconds; anything longer
	// is not a pending response and must not delay the operator's shell.
	terminalDrainBudget = 120 * time.Millisecond

	// terminalDrainReadSize is the buffer size for one drain read. Pending escape
	// sequences are tiny; this is generous.
	terminalDrainReadSize = 256
)

// pendingInputReader is the seam the tests replace. Production reads os.Stdin.
type pendingInputReader interface {
	SetReadDeadline(t time.Time) error
	Read(p []byte) (int, error)
}

// drainPendingInput consumes whatever is already buffered on stdin, up to
// budget.
//
// It returns the number of bytes discarded, which the tests assert on. A zero
// return is the normal, healthy case: nothing was pending.
//
// The loop is deliberately not "read until EOF": a terminal is never at EOF, so
// that would hang. Instead it reads with a deadline and stops as soon as a read
// times out, which is the terminal's way of saying "nothing more is waiting".
func drainPendingInput(r pendingInputReader, budget time.Duration) int {
	if r == nil || budget <= 0 {
		return 0
	}
	deadline := time.Now().Add(budget)
	total := 0
	buf := make([]byte, terminalDrainReadSize)

	for {
		if !time.Now().Before(deadline) {
			return total
		}
		if err := r.SetReadDeadline(deadline); err != nil {
			// The platform or the file type does not support read deadlines
			// (a pipe on some systems). Stop rather than risk blocking: a
			// leftover escape sequence in the scrollback is a cosmetic problem,
			// while a hung exit is a broken tool.
			return total
		}
		n, err := r.Read(buf)
		total += n
		if err != nil {
			return total
		}
		if n == 0 {
			return total
		}
	}
}

// CanTakeOverTerminal reports whether the process has an interactive terminal it
// could hand control to.
//
// It is the exported, cheap half of requireTerminal: the command layer uses it to
// decide whether to follow a successful wizard with a dashboard, or to exit
// quietly because the caller was a script and there is no screen to draw on.
func CanTakeOverTerminal() bool {
	return requireTerminal() == nil
}

// restoreTerminal gives the shell back a clean terminal.
//
// It is safe to call when stdin is not a terminal, when stdin is closed, and when
// nothing is pending. Every failure mode is non-fatal: the exit path must never
// turn a clean `Q` into an error message.
func restoreTerminal() {
	stdin := os.Stdin
	if stdin == nil {
		return
	}
	info, err := stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		// Not a terminal (piped, redirected, or already closed): there is no
		// keyboard buffer to drain, and attempting it would consume the next
		// process's input.
		return
	}
	_ = drainPendingInput(stdin, terminalDrainBudget)
}
