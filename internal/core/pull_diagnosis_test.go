package core

// Tests for the image-pull diagnosis and its bilingual mirror guide.
//
// This is the path a first-time operator hits before any container exists: a
// Chinese cloud host tries to pull from Docker Hub, the daemon answers with a bare
// `i/o timeout`, and the wizard has to turn that into something actionable in both
// languages.

import (
	"errors"
	"strings"
	"testing"
)

// pullTimeoutError is what `docker compose pull` produces on a host that cannot
// reach the registry: a wrapper line plus the daemon's own text.
func pullTimeoutError() error {
	return errors.New(`pulling docker.1ms.run/itzg/minecraft-server:latest: ` +
		`Get "https://registry-1.docker.io/v2/": dial tcp 44.208.254.194:443: i/o timeout`)
}

// TestDiagnosePullFailureNetworkIsActionable is the headline case: a timeout must
// produce a network diagnosis plus a guide, not a shrug.
func TestDiagnosePullFailureNetworkIsActionable(t *testing.T) {
	diagnoses, guide := DiagnosePullFailure(pullTimeoutError(), PullFailureOptions{
		Image: "itzg/minecraft-server:latest",
	})

	if len(diagnoses) == 0 {
		t.Fatal("DiagnosePullFailure returned no diagnoses for a timeout")
	}
	if guide == "" {
		t.Fatal("DiagnosePullFailure returned an empty guide for a network failure")
	}

	var found bool
	for _, d := range diagnoses {
		if d.Code != CodeNetworkFailure {
			continue
		}
		found = true
		if d.Severity != SeverityCritical {
			t.Errorf("network diagnosis severity = %v, want critical", d.Severity)
		}
		for name, value := range map[string]string{
			"Title": d.Title, "Cause": d.Cause, "ActionableFix": d.ActionableFix,
		} {
			if strings.TrimSpace(value) == "" {
				t.Errorf("network diagnosis has an empty %s", name)
			}
		}
		// The fix must be the guide, so a renderer that only prints ActionableFix
		// still shows the mirror instructions.
		if d.ActionableFix != guide {
			t.Error("network diagnosis ActionableFix is not the guide")
		}
	}
	if !found {
		t.Errorf("no CodeNetworkFailure among the diagnoses: %+v", diagnoses)
	}
}

// TestMirrorGuideIsBilingual is the requirement in one assertion: the operator may
// read Chinese or English, and both must be present.
func TestMirrorGuideIsBilingual(t *testing.T) {
	guide := MirrorAccelerationGuide("itzg/minecraft-server:latest", false)

	hasChinese := false
	for _, r := range guide {
		if r >= 0x4E00 && r <= 0x9FFF {
			hasChinese = true
			break
		}
	}
	if !hasChinese {
		t.Errorf("guide has no Chinese text:\n%s", guide)
	}
	for _, want := range []string{"Cause", "What to do", "镜像加速", "解决办法"} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide is missing %q:\n%s", want, guide)
		}
	}
}

// TestMirrorGuideIsCopyPasteable checks the pieces an operator needs: the daemon
// config path, the mirror key, a restart, and the mcbox flag.
func TestMirrorGuideIsCopyPasteable(t *testing.T) {
	guide := MirrorAccelerationGuide("itzg/minecraft-server:latest", false)

	for _, want := range []string{
		"/etc/docker",              // where the config goes
		"daemon.json",              // the file
		"registry-mirrors",         // the key
		DefaultCNImagePrefix,       // the mirror host
		"systemctl restart docker", // the reload
		"mcbox wizard --cn",        // the mcbox-native alternative
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide is missing %q:\n%s", want, guide)
		}
	}
}

// TestMirrorGuideNamesTheImage makes the "docker pull …" line concrete: an
// operator should be able to paste it and see whether the mirror has the image.
func TestMirrorGuideNamesTheImage(t *testing.T) {
	const image = "itzg/minecraft-server:1.21.4"
	guide := MirrorAccelerationGuide(image, false)
	if !strings.Contains(guide, DefaultCNImagePrefix+"/"+image) {
		t.Errorf("guide does not show how to pull the prefixed image %q:\n%s",
			DefaultCNImagePrefix+"/"+image, guide)
	}
}

// TestMirrorGuideFallsBackToTheDefaultImage covers an empty image field.
func TestMirrorGuideFallsBackToTheDefaultImage(t *testing.T) {
	guide := MirrorAccelerationGuide("", false)
	if !strings.Contains(guide, MinecraftImage) {
		t.Errorf("guide with an empty image does not fall back to %q:\n%s", MinecraftImage, guide)
	}
}

// TestMirrorGuideChangesWhenCNIsAlreadyOn: telling a host that already has a mirror
// to "configure a mirror" is useless advice, so the two guides must differ.
func TestMirrorGuideChangesWhenCNIsAlreadyOn(t *testing.T) {
	international := MirrorAccelerationGuide("itzg/minecraft-server:latest", false)
	cn := MirrorAccelerationGuide("itzg/minecraft-server:latest", true)

	if international == cn {
		t.Fatal("the guide is identical with CN mode on and off; the advice would be wrong half the time")
	}
	// With CN already on, the useful next step is to change prefix or go direct.
	if !strings.Contains(cn, "--no-cn") {
		t.Errorf("CN-on guide does not suggest verifying against Docker Hub directly:\n%s", cn)
	}
	if !strings.Contains(cn, "CNImagePrefix") {
		t.Errorf("CN-on guide does not mention overriding the prefix:\n%s", cn)
	}
	// And it must not repeat the "configure a mirror" instruction.
	if strings.Contains(cn, "sudo tee /etc/docker/daemon.json") {
		t.Errorf("CN-on guide still tells the operator to configure a mirror:\n%s", cn)
	}
}

// TestDiagnosePullFailureNonNetworkHasNoGuide: pasting mirror instructions over a
// bad tag would send the operator down the wrong path.
func TestDiagnosePullFailureNonNetworkHasNoGuide(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"invalid reference", errors.New(`invalid reference format: repository name must be lowercase`)},
		{"no such image", errors.New(`Error response from daemon: No such image: itzg/nope:9.9.9`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diagnoses, guide := DiagnosePullFailure(tc.err, PullFailureOptions{Image: "x"})
			if guide != "" {
				t.Errorf("a non-network failure produced a mirror guide:\n%s", guide)
			}
			if len(diagnoses) == 0 {
				t.Error("a non-network failure produced no diagnosis at all; the operator gets nothing")
			}
		})
	}
}

// TestDiagnosePullFailureWithNoError returns nothing, because nothing failed.
func TestDiagnosePullFailureWithNoError(t *testing.T) {
	diagnoses, guide := DiagnosePullFailure(nil, PullFailureOptions{Image: "x"})
	if len(diagnoses) != 0 {
		t.Errorf("DiagnosePullFailure(nil) invented %d diagnoses", len(diagnoses))
	}
	if guide != "" {
		t.Errorf("DiagnosePullFailure(nil) returned a guide")
	}
}

// TestDiagnosePullFailureRecognisesEveryTimeoutSpelling walks the network needles
// that a registry pull actually produces, because the daemon's wording varies by
// platform and Go version.
func TestDiagnosePullFailureRecognisesEveryTimeoutSpelling(t *testing.T) {
	spellings := []string{
		`Get "https://registry-1.docker.io/v2/": dial tcp 1.2.3.4:443: i/o timeout`,
		`net/http: TLS handshake timeout`,
		`dial tcp: lookup registry-1.docker.io: no such host`,
		`Get "https://registry-1.docker.io/v2/": context deadline exceeded`,
		`Error response from daemon: toomanyrequests: You have reached your pull rate limit`,
		`Temporary failure in name resolution`,
		`connection refused`,
	}
	for _, spelling := range spellings {
		t.Run(spelling[:min(len(spelling), 40)], func(t *testing.T) {
			_, guide := DiagnosePullFailure(errors.New(spelling), PullFailureOptions{Image: "x"})
			if guide == "" {
				t.Errorf("no mirror guide for %q", spelling)
			}
		})
	}
}

// TestDiagnosePullFailureIsDeterministic: the wizard prints this once, but a test
// (or a future retry loop) may call it repeatedly.
func TestDiagnosePullFailureIsDeterministic(t *testing.T) {
	opts := PullFailureOptions{Image: "itzg/minecraft-server:latest"}
	firstDiags, firstGuide := DiagnosePullFailure(pullTimeoutError(), opts)
	for i := 0; i < 5; i++ {
		diags, guide := DiagnosePullFailure(pullTimeoutError(), opts)
		if guide != firstGuide {
			t.Fatalf("guide differs between runs")
		}
		if len(diags) != len(firstDiags) {
			t.Fatalf("diagnosis count differs between runs")
		}
		for j := range diags {
			if diags[j].Code != firstDiags[j].Code || diags[j].ActionableFix != firstDiags[j].ActionableFix {
				t.Fatalf("diagnosis %d differs between runs", j)
			}
		}
	}
}

// TestPullFailureOptionsDefaultsToTheMinecraftImage covers the zero value.
func TestPullFailureOptionsDefaultsToTheMinecraftImage(t *testing.T) {
	_, guide := DiagnosePullFailure(pullTimeoutError(), PullFailureOptions{})
	if !strings.Contains(guide, MinecraftImage) {
		t.Errorf("zero-value options did not default the image to %q:\n%s", MinecraftImage, guide)
	}
}
