package ui

// Form layout constraints for the setup wizard.
//
// Why this file exists
// --------------------
// The wizard runs in *inline* mode: huh + Bubble Tea render into the normal
// terminal buffer rather than the alternate screen, and re-draw by moving the
// cursor up over the previous frame. That only works if the renderer knows
// exactly how many rows the last frame occupied.
//
// On a real 80-100 column host, a Select option whose label was ~100 characters
// wrapped onto a second visual row. huh had no explicit width for the field, so
// its own row accounting assumed one row while the terminal drew two: every
// arrow-key press left the previous frame behind, and the option list appeared to
// accumulate duplicate lines until the wrong entry was selected.
//
// Two independent guards remove the failure mode:
//
//  1. every form is built with an explicit width (safeFormWidth), so huh wraps at
//     a width it knows about instead of being surprised by the terminal;
//  2. every option label is short enough never to wrap in the first place
//     (maxOptionLabelLen), which is what keeps the width guard from having to do
//     any work at the sizes people actually use.
//
// The second guard is deliberately stricter than the first: with short labels the
// rendering is identical at 60, 80 and 120 columns, so there is no width-dependent
// behaviour left to get wrong.

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/x/term"
)

const (
	// maxOptionLabelLen is the longest Select/MultiSelect option label the wizard
	// may show. 45 leaves room for the "> " selector plus huh's own frame at a
	// 60-column terminal, which is the narrowest width the TUI supports
	// (MinDashboardWidth). Details belong in the field Description, not the label.
	maxOptionLabelLen = 45

	// maxWizardFormWidth is the widest the forms are laid out. Beyond 78 columns a
	// full-width prose line is hard to read, and capping here makes the wizard look
	// the same on an 80-column tmux pane and a 200-column desktop.
	maxWizardFormWidth = 78

	// minWizardFormWidth is the narrowest width the forms are laid out at. Below it
	// the layout (not just the options) starts to break up; the wizard is not
	// usable in a 30-column window, and pretending otherwise hides that.
	minWizardFormWidth = 56
)

// safeFormWidth clamps a detected terminal width into the range the wizard forms
// are designed for.
//
// It is a pure function of one integer so the clamping rules can be asserted
// without a terminal. A non-positive input means "detection failed", which falls
// back to the maximum rather than to zero: a wrong-but-readable width is better
// than a form laid out at zero columns.
func safeFormWidth(termWidth int) int {
	if termWidth <= 0 {
		return maxWizardFormWidth
	}
	if termWidth < minWizardFormWidth {
		// Honour the real width: inventing a wider form would overflow horizontally.
		return termWidth
	}
	if termWidth > maxWizardFormWidth {
		return maxWizardFormWidth
	}
	return termWidth
}

// detectTerminalWidth reports the current terminal width, or 0 when it cannot be
// determined (piped stdin, no tty, a platform without an ioctl).
//
// It is a variable so tests can replace it; production reads the size of stdout,
// which is where the form is drawn.
var detectTerminalWidth = func() int {
	if os.Stdout == nil {
		return 0
	}
	width, _, err := term.GetSize(os.Stdout.Fd())
	if err != nil {
		return 0
	}
	return width
}

// formWidth is the width every wizard form is built with.
func (s *wizardSteps) formWidth() int {
	return safeFormWidth(detectTerminalWidth())
}

// newForm builds a huh form with the wizard's width and help settings applied.
//
// Every form in wizard.go goes through this function rather than calling
// huh.NewForm directly. That is the point: a new step added later cannot forget
// the width constraint, because there is no other way to build one.
func (s *wizardSteps) newForm(groups ...*huh.Group) *huh.Form {
	return huh.NewForm(groups...).
		WithShowHelp(true).
		WithWidth(s.formWidth())
}

// optionLabelViolations returns the option labels that exceed maxOptionLabelLen.
//
// It is used by the tests, which walk every option-producing function in the
// package. Keeping the check in production code (rather than duplicating the
// length rule in the test) means the limit and the check cannot drift apart.
func optionLabelViolations[T comparable](where string, options []huh.Option[T]) []string {
	var violations []string
	for _, option := range options {
		if len([]rune(option.Key)) > maxOptionLabelLen {
			violations = append(violations,
				fmt.Sprintf("%s: label %q is %d chars (limit %d)",
					where, option.Key, len([]rune(option.Key)), maxOptionLabelLen))
		}
	}
	return violations
}

// describeOptions renders the label list as an indented block, for the
// Description of a field whose details moved out of the labels.
func describeOptions(lines ...string) string {
	return strings.Join(lines, "\n")
}
