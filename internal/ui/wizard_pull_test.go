package ui

// Tests for the wizard's image-pull failure path.
//
// The bug this covers: on a Chinese host the pull fails with a bare
// `i/o timeout`, the wizard printed that raw daemon text, and the operator was
// left with no hint that a registry mirror exists. The bilingual guide now comes
// from core's crash-parser rules and is rendered as a card before the error.

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/GentleBoyYC/mcbox/internal/core"
)

// pullTimeoutError mimics `docker compose pull` on a host that cannot reach the
// registry.
func pullTimeoutError() error {
	return errors.New(`Get "https://registry-1.docker.io/v2/": dial tcp 44.208.254.194:443: i/o timeout`)
}

// stepsWithBuffer builds a wizardSteps whose stdout can be inspected.
func stepsWithBuffer(t *testing.T) (*wizardSteps, *bytes.Buffer) {
	t.Helper()
	out := new(bytes.Buffer)
	steps, err := newWizardSteps(WizardOptions{
		BaseDir: t.TempDir(),
		Stdout:  out,
		Stdin:   strings.NewReader(""),
	})
	if err != nil {
		t.Fatalf("newWizardSteps: %v", err)
	}
	return steps, out
}

// TestExplainPullFailureNetworkIsFriendly is the behavioural requirement: a
// timeout must end in a readable, bilingual card and a short error — not the
// daemon's raw text as the only thing on screen.
func TestExplainPullFailureNetworkIsFriendly(t *testing.T) {
	steps, out := stepsWithBuffer(t)

	err := steps.explainPullFailure(pullTimeoutError(), "itzg/minecraft-server:latest", false)
	rendered := out.String()

	if err == nil {
		t.Fatal("explainPullFailure returned nil")
	}
	if !errors.Is(err, ErrImagePullFailed) {
		t.Errorf("error = %v, want it to wrap ErrImagePullFailed", err)
	}
	// The daemon's raw wording must not be the message the operator is left with.
	if strings.Contains(err.Error(), "dial tcp") || strings.Contains(err.Error(), "i/o timeout") {
		t.Errorf("returned error still contains the raw daemon text: %v", err)
	}

	// The card must carry the mirror guidance, in both languages.
	for _, want := range []string{
		"Image pull failed",
		core.DefaultCNImagePrefix,
		"镜像加速",
		"registry-mirrors",
		"mcbox wizard --cn",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered output is missing %q:\n%s", want, rendered)
		}
	}
}

// TestExplainPullFailureCNModeUsesDifferentAdvice: when CN mode is already on, the
// "configure a mirror" line is wrong advice, so the card must change.
func TestExplainPullFailureCNModeUsesDifferentAdvice(t *testing.T) {
	internationalOpts, internationalOut := stepsWithBuffer(t)
	_ = internationalOpts.explainPullFailure(pullTimeoutError(), "img", false)

	cnSteps, cnOut := stepsWithBuffer(t)
	_ = cnSteps.explainPullFailure(pullTimeoutError(), "img", true)

	international := internationalOut.String()
	cn := cnOut.String()
	if international == cn {
		t.Fatal("the rendered advice is identical with CN mode on and off")
	}
	if !strings.Contains(cn, "--no-cn") {
		t.Errorf("CN-mode card does not suggest verifying against Docker Hub directly:\n%s", cn)
	}
}

// TestExplainPullFailureNonNetworkKeepsTheCause: for a bad tag or a private image,
// the daemon's message IS the actionable part, so it must survive.
func TestExplainPullFailureNonNetworkKeepsTheCause(t *testing.T) {
	steps, out := stepsWithBuffer(t)
	cause := errors.New("invalid reference format: repository name must be lowercase")

	err := steps.explainPullFailure(cause, "Bad/Tag", false)
	if err == nil {
		t.Fatal("explainPullFailure returned nil")
	}
	if errors.Is(err, ErrImagePullFailed) {
		t.Errorf("a non-network failure was reported as an image-pull sentinel: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid reference format") {
		t.Errorf("the daemon's cause was dropped from the error: %v", err)
	}
	if strings.Contains(out.String(), "镜像加速") {
		t.Errorf("a non-network failure got mirror guidance:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Image pull failed") {
		t.Errorf("no card was printed:\n%s", out.String())
	}
}

// TestPullUsesTheConfiguredImageReference is a structural guard for a real bug
// found while writing this: the wizard pulled core.MinecraftImage (Docker Hub)
// even when CN mode had generated a compose file referencing the mirror, so the
// mirror feature could never help the pull and `docker compose up` then failed on
// an image that was never fetched.
//
// huh and Docker both hide the thing being asserted, so the assertion is on the
// source: pullImage must resolve the reference from the config.
func TestPullUsesTheConfiguredImageReference(t *testing.T) {
	source, err := os.ReadFile("wizard.go")
	if err != nil {
		t.Fatalf("reading wizard.go: %v", err)
	}

	// Isolate the pullImage function body.
	text := string(source)
	start := strings.Index(text, "func (s *wizardSteps) pullImage(")
	if start < 0 {
		t.Fatal("pullImage not found in wizard.go")
	}
	end := strings.Index(text[start:], "\n}\n")
	if end < 0 {
		t.Fatal("could not delimit the pullImage body")
	}
	body := text[start : start+end]

	if !strings.Contains(body, "cfg.ImageReference()") {
		t.Errorf("pullImage does not resolve the image from the config; with CN mode on it would pull "+
			"the Docker Hub reference instead of the configured mirror prefix:\n%s", body)
	}
	if strings.Contains(body, "core.MinecraftImage") {
		t.Errorf("pullImage hard-codes core.MinecraftImage, ignoring the configured prefix:\n%s", body)
	}
}

// TestPullFailureDiagnosisIsAvailableToTheDoctor keeps the two consumers aligned:
// the doctor renders core.Diagnosis values, so the guide has to be reachable
// through ActionableFix, not only through the wizard's return value.
func TestPullFailureDiagnosisIsAvailableToTheDoctor(t *testing.T) {
	diagnoses, guide := core.DiagnosePullFailure(pullTimeoutError(), core.PullFailureOptions{
		Image: "itzg/minecraft-server:latest",
	})
	if guide == "" {
		t.Fatal("no guide produced")
	}
	var checked bool
	for _, d := range diagnoses {
		if d.Code == core.CodeNetworkFailure {
			checked = true
			if d.ActionableFix != guide {
				t.Error("the network diagnosis does not carry the guide in ActionableFix")
			}
		}
	}
	if !checked {
		t.Error("no network diagnosis produced")
	}
}
