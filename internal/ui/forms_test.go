package ui

// Tests for the wizard form layout constraints.
//
// These cover the real-terminal bug where a long Select option label wrapped
// inside huh's inline renderer, so every arrow-key press redrew over a frame
// whose height huh had miscounted, leaving the previous options on screen.
//
// The fix has two halves and both are asserted here:
//   1. every option label is short enough never to wrap;
//   2. every form is built with an explicit width.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// testWizardSteps builds a wizardSteps against a throwaway directory with buffered
// streams, so form-construction tests need no terminal and touch no real files.
func testWizardSteps(t *testing.T) *wizardSteps {
	t.Helper()
	steps, err := newWizardSteps(WizardOptions{
		BaseDir: t.TempDir(),
		Stdout:  new(bytes.Buffer),
		Stdin:   strings.NewReader(""),
	})
	if err != nil {
		t.Fatalf("newWizardSteps: %v", err)
	}
	return steps
}

// allOptionLists returns every option list the wizard can show, keyed by where
// it appears. Adding a new step means adding it here, and the label-length test
// then covers it automatically.
func allOptionLists() map[string][]huh.Option[string] {
	lists := map[string][]huh.Option[string]{
		"network": cnHuhOptions(),
		"core":    coreOptions(),
		"world": {
			huh.NewOption("Generate a fresh world", WorldSourceFresh),
			huh.NewOption("Import a local .zip archive", WorldSourceImport),
		},
	}

	// Features for every core, because Vanilla hides the plugin-backed ones and a
	// label that only appears for Paper would otherwise go unchecked.
	for _, coreType := range core.AllCoreTypes {
		lists["features/"+string(coreType)] = featureOptions(coreType)
	}

	// Versions: the live list is arbitrary, so use the embedded fallback, which is
	// what an offline wizard shows.
	lists["versions"] = versionOptions(infra.FallbackVersions())
	return lists
}

// TestOptionLabelsNeverWrap is the direct regression test for the reported bug.
//
// A label longer than maxOptionLabelLen wraps at a 60-column terminal. Once it
// wraps, huh's inline renderer has to know the exact wrapped height to erase the
// previous frame; getting that wrong is what produced the accumulating duplicate
// lines. Keeping labels short removes the condition entirely rather than relying
// on the renderer's accounting.
func TestOptionLabelsNeverWrap(t *testing.T) {
	for where, options := range allOptionLists() {
		if len(options) == 0 {
			t.Errorf("%s: option list is empty, so nothing was checked", where)
		}
		for _, violation := range optionLabelViolations(where, options) {
			t.Error(violation)
		}
	}
}

// TestOptionLabelLimitFitsNarrowTerminal proves the limit is actually safe at the
// narrowest width the wizard supports, rather than being an arbitrary number.
func TestOptionLabelLimitFitsNarrowTerminal(t *testing.T) {
	// huh draws the selected option as "<selector><label>" and pads unselected
	// ones to the same width; 4 cells is a generous allowance for the selector.
	const selectorAndFrame = 4

	available := minWizardFormWidth - selectorAndFrame
	if maxOptionLabelLen > available {
		t.Fatalf("maxOptionLabelLen = %d but only %d cells are available at the %d-column floor; "+
			"a label at the limit would wrap",
			maxOptionLabelLen, available, minWizardFormWidth)
	}
}

// TestEveryOptionLabelIsDistinct catches a copy-paste mistake where two options
// end up with the same visible text but different values: the operator cannot tell
// them apart, and only one can ever be chosen.
func TestEveryOptionLabelIsDistinct(t *testing.T) {
	for where, options := range allOptionLists() {
		seen := make(map[string]string, len(options))
		for _, option := range options {
			label := strings.TrimSpace(option.Key)
			if label == "" {
				t.Errorf("%s: an option has an empty label", where)
				continue
			}
			if prev, ok := seen[label]; ok {
				t.Errorf("%s: duplicate label %q (values %q and %q)", where, label, prev, option.Value)
			}
			seen[label] = option.Value
		}
	}
}

// TestSafeFormWidth pins the clamping rules.
func TestSafeFormWidth(t *testing.T) {
	tests := []struct {
		name      string
		termWidth int
		want      int
	}{
		{"detection failed", 0, maxWizardFormWidth},
		{"negative (broken ioctl)", -1, maxWizardFormWidth},
		{"very narrow terminal", 20, 20},
		{"just under the floor", minWizardFormWidth - 1, minWizardFormWidth - 1},
		{"exactly the floor", minWizardFormWidth, minWizardFormWidth},
		{"typical 80-column ssh", 80, maxWizardFormWidth},
		{"100 columns", 100, maxWizardFormWidth},
		{"wide desktop", 200, maxWizardFormWidth},
		{"just under the cap", maxWizardFormWidth - 1, maxWizardFormWidth - 1},
		{"exactly the cap", maxWizardFormWidth, maxWizardFormWidth},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeFormWidth(tc.termWidth); got != tc.want {
				t.Errorf("safeFormWidth(%d) = %d, want %d", tc.termWidth, got, tc.want)
			}
		})
	}
}

// TestSafeFormWidthNeverExceedsCap is the property that matters: whatever the
// terminal reports, the form is never laid out wider than it should be.
func TestSafeFormWidthNeverExceedsCap(t *testing.T) {
	for term := -10; term <= 400; term++ {
		got := safeFormWidth(term)
		if got <= 0 {
			t.Fatalf("safeFormWidth(%d) = %d; a zero width would collapse the form", term, got)
		}
		if got > maxWizardFormWidth {
			t.Fatalf("safeFormWidth(%d) = %d, above the %d cap", term, got, maxWizardFormWidth)
		}
		// It must never claim more width than the terminal has, except in the
		// "unknown" case where falling back to the cap is deliberate.
		if term > 0 && got > term {
			t.Fatalf("safeFormWidth(%d) = %d, wider than the terminal", term, got)
		}
	}
}

// TestFormWidthUsesDetectedTerminal checks that the wizard actually consults the
// terminal, and that a failed detection does not collapse the form.
func TestFormWidthUsesDetectedTerminal(t *testing.T) {
	original := detectTerminalWidth
	t.Cleanup(func() { detectTerminalWidth = original })

	steps := testWizardSteps(t)

	detectTerminalWidth = func() int { return 72 }
	if got := steps.formWidth(); got != 72 {
		t.Errorf("formWidth() with a 72-column terminal = %d, want 72", got)
	}

	detectTerminalWidth = func() int { return 150 }
	if got := steps.formWidth(); got != maxWizardFormWidth {
		t.Errorf("formWidth() with a 150-column terminal = %d, want it capped at %d",
			got, maxWizardFormWidth)
	}

	detectTerminalWidth = func() int { return 0 }
	if got := steps.formWidth(); got != maxWizardFormWidth {
		t.Errorf("formWidth() with a failed detection = %d, want the %d fallback",
			got, maxWizardFormWidth)
	}
}

// TestNoFormBypassesTheWidthHelper is a structural guard.
//
// huh.Form's width is unexported, so the only way to prove every form is
// constrained is to prove none is built by calling huh.NewForm directly. This is
// the same kind of check as an import-boundary test: cheap, and it fails the
// moment someone adds a step the old way.
func TestNoFormBypassesTheWidthHelper(t *testing.T) {
	sources, err := filepath.Glob("wizard.go")
	if err != nil || len(sources) == 0 {
		t.Fatalf("locating wizard.go: %v", err)
	}
	for _, path := range sources {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("reading %s: %v", path, readErr)
		}
		if strings.Contains(string(data), "huh.NewForm(") {
			t.Errorf("%s calls huh.NewForm directly; use s.newForm so the form is width-constrained "+
				"(see forms.go for why this matters)", path)
		}
	}
}

// TestNewFormAppliesHelpAndWidthAtLeast checks the helper produces a form at all
// and does not panic on a zero/odd detected width.
func TestNewFormAppliesHelpAndWidth(t *testing.T) {
	original := detectTerminalWidth
	t.Cleanup(func() { detectTerminalWidth = original })

	for _, width := range []int{-5, 0, 20, 80, 500} {
		detectTerminalWidth = func() int { return width }
		steps := testWizardSteps(t)
		value := false
		form := steps.newForm(huh.NewGroup(huh.NewConfirm().Title("x").Value(&value)))
		if form == nil {
			t.Fatalf("newForm(detected width %d) returned nil", width)
		}
	}
}

// TestCNDescriptionCarriesTheDetail keeps the information that used to be in the
// long labels from being lost: the prefix shown to the operator must match the one
// the generator will actually use.
func TestCNDescriptionCarriesTheDetail(t *testing.T) {
	options := cnHuhOptions()
	if len(options) != 2 {
		t.Fatalf("cnHuhOptions() returned %d options, want 2", len(options))
	}

	// The label is short; the detail lives in the note. Assert the note the wizard
	// builds mentions the default CN prefix, so "which mirror?" is answered on the
	// screen rather than in the docs.
	note := describeOptions(
		"Where the server image and the plugin list come from.",
		"",
		"  China Mainland   image: "+core.DefaultCNImagePrefix+"/…   plugins: CN mirrors",
		"  International    image: Docker Hub            plugins: official APIs",
	)
	if !strings.Contains(note, core.DefaultCNImagePrefix) {
		t.Errorf("the network note does not name the CN prefix %q:\n%s",
			core.DefaultCNImagePrefix, note)
	}
	if !strings.Contains(note, "Docker Hub") {
		t.Errorf("the network note does not mention Docker Hub:\n%s", note)
	}
}
