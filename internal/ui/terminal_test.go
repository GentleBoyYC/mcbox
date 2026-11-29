package ui

// Tests for terminal hand-back.
//
// The bug this covers is cosmetic but very visible: after pressing Q, the shell
// prompt came back with a literal "1;0c" in front of it. That is the terminal's
// reply to the DA1 device-attribute query, which is still sitting in the input
// buffer after the TUI has exited, so the shell reads it as typed input.
//
// The fix drains pending input before returning. These tests use a fake reader so
// the behaviour is asserted without a terminal.

import (
	"errors"
	"io"
	"testing"
	"time"
)

// fakeReader is a scripted pendingInputReader.
type fakeReader struct {
	// chunks are returned by successive Read calls.
	chunks [][]byte
	// errs are returned after each chunk (nil means "no error").
	errs []error
	// deadlineErr is returned by SetReadDeadline.
	deadlineErr error
	// setDeadlineCalls counts SetReadDeadline invocations.
	setDeadlineCalls int
	// readCalls counts Read invocations.
	readCalls int
}

func (f *fakeReader) SetReadDeadline(_ time.Time) error {
	f.setDeadlineCalls++
	return f.deadlineErr
}

func (f *fakeReader) Read(p []byte) (int, error) {
	f.readCalls++
	idx := f.readCalls - 1
	if idx >= len(f.chunks) {
		// Nothing left: behave like a terminal that has gone quiet.
		return 0, timeoutErr{}
	}
	n := copy(p, f.chunks[idx])
	var err error
	if idx < len(f.errs) {
		err = f.errs[idx]
	}
	if err != nil {
		return n, err
	}
	if n == 0 {
		return 0, timeoutErr{}
	}
	return n, nil
}

// timeoutErr stands in for a read deadline expiring.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// TestDrainConsumesPendingEscapeSequence is the direct regression test: the DA1
// reply "ESC[?1;0c" must be consumed, not handed to the shell.
func TestDrainConsumesPendingEscapeSequence(t *testing.T) {
	da1 := []byte("\x1b[?1;0c")
	r := &fakeReader{chunks: [][]byte{da1}}

	n := drainPendingInput(r, 50*time.Millisecond)
	if n != len(da1) {
		t.Errorf("drainPendingInput consumed %d bytes, want %d", n, len(da1))
	}
}

// TestDrainConsumesMultipleResponses covers the case where both a DA1 reply and a
// cursor-position report are pending.
func TestDrainConsumesMultipleResponses(t *testing.T) {
	r := &fakeReader{chunks: [][]byte{
		[]byte("\x1b[?1;0c"),
		[]byte("\x1b[12;40R"),
		[]byte("leftover"),
	}}

	n := drainPendingInput(r, 100*time.Millisecond)
	if n == 0 {
		t.Fatal("drain consumed nothing")
	}
	// It must stop once the reader goes quiet, which the fake signals with a
	// timeout error; consuming fewer than everything is fine, hanging is not.
	if r.readCalls > 10 {
		t.Errorf("drain made %d read calls; it should stop when the reader is quiet", r.readCalls)
	}
}

// TestDrainStopsOnTimeout is the anti-hang property: a terminal is never at EOF,
// so the loop must end on a read timeout rather than looping forever.
func TestDrainStopsOnTimeout(t *testing.T) {
	r := &fakeReader{chunks: nil}

	done := make(chan int, 1)
	go func() {
		done <- drainPendingInput(r, 30*time.Millisecond)
	}()

	select {
	case n := <-done:
		if n != 0 {
			t.Errorf("drain on a quiet reader returned %d bytes, want 0", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drainPendingInput did not return; it would hang the exit")
	}
}

// TestDrainRespectsBudgetBounded ensures the total time is bounded even when the
// reader keeps answering.
func TestDrainRespectsBudgetBounded(t *testing.T) {
	// A reader that always returns data: without a budget this never ends.
	chunks := make([][]byte, 1000)
	for i := range chunks {
		chunks[i] = []byte("x")
	}
	r := &fakeReader{chunks: chunks}

	start := time.Now()
	n := drainPendingInput(r, 40*time.Millisecond)
	elapsed := time.Since(start)

	if elapsed > 2*time.Second {
		t.Errorf("drain took %s with a 40ms budget", elapsed)
	}
	// Sanity: it really did read something before the budget expired.
	if n == 0 && r.readCalls == 0 {
		t.Error("drain never attempted a read")
	}
}

// TestDrainNilAndZeroBudget covers the defensive paths a caller might hit.
func TestDrainNilAndZeroBudget(t *testing.T) {
	if n := drainPendingInput(nil, time.Second); n != 0 {
		t.Errorf("nil reader returned %d, want 0", n)
	}
	r := &fakeReader{chunks: [][]byte{[]byte("x")}}
	if n := drainPendingInput(r, 0); n != 0 {
		t.Errorf("zero budget returned %d, want 0", n)
	}
	if r.readCalls != 0 {
		t.Errorf("zero budget still performed %d reads", r.readCalls)
	}
}

// TestDrainStopsWhenDeadlinesUnsupported covers a pipe, where SetReadDeadline
// fails. Draining must stop rather than risk a blocking read: a stray escape
// sequence is cosmetic, a hung exit is a broken tool.
func TestDrainStopsWhenDeadlinesUnsupported(t *testing.T) {
	r := &fakeReader{
		chunks:      [][]byte{[]byte("data")},
		deadlineErr: errors.New("deadline not supported"),
	}

	done := make(chan int, 1)
	go func() { done <- drainPendingInput(r, time.Second) }()

	select {
	case n := <-done:
		if n != 0 {
			t.Errorf("drain returned %d bytes despite an unsupported deadline, want 0", n)
		}
		if r.readCalls != 0 {
			t.Errorf("drain performed %d reads despite an unsupported deadline", r.readCalls)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drainPendingInput blocked when deadlines were unsupported")
	}
}

// TestDrainHandlesReadError makes sure an error mid-drain ends it cleanly.
func TestDrainHandlesReadError(t *testing.T) {
	r := &fakeReader{
		chunks: [][]byte{[]byte("abc")},
		errs:   []error{io.ErrUnexpectedEOF},
	}
	n := drainPendingInput(r, 50*time.Millisecond)
	if n != 3 {
		t.Errorf("drain returned %d bytes, want the 3 it read before the error", n)
	}
}

// TestRestoreTerminalIsSafeWithoutTTY proves the function is a no-op when stdin is
// not a character device (the test process itself). It must not panic and must not
// consume anything: this test's own stdin is the one at risk.
func TestRestoreTerminalIsSafeWithoutTTY(t *testing.T) {
	// Under `go test` stdin is usually /dev/null or a pipe, so this exercises the
	// "not a terminal" branch.
	restoreTerminal()
	// Reaching here without panicking or hanging is the assertion.
}

// TestTerminalDrainBudgetIsShort keeps the exit snappy. A budget measured in
// seconds would make every `Q` feel like a hang.
func TestTerminalDrainBudgetIsShort(t *testing.T) {
	if terminalDrainBudget <= 0 {
		t.Fatal("terminalDrainBudget must be positive")
	}
	if terminalDrainBudget > 500*time.Millisecond {
		t.Errorf("terminalDrainBudget is %s; it must stay well under a second so exit feels instant",
			terminalDrainBudget)
	}
}
