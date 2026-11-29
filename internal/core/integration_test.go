package core_test

// This file is the only place where core is exercised against a real host
// probe. It lives in the external test package on purpose:
//
//   - internal/core's own tests stay pure (no OS access, no timing), which is
//     what makes them fast and deterministic;
//   - the seam that must actually hold in production — "whatever RAM the host
//     reports, the planned heap is safe for it" — is still covered, on the real
//     machine, by the test below.
//
// CLAUDE.md §4.1 makes the memory rule a hard requirement, so it is verified
// against real host values here rather than only against a table of constants.

import (
	"testing"

	"github.com/GentleBoyYC/mcbox/internal/core"
	"github.com/GentleBoyYC/mcbox/internal/infra"
)

// TestHostInfoToSafeMemoryIntegration wires the real host probe into the memory
// planner. It must hold on the machine running the tests, whatever that is.
func TestHostInfoToSafeMemoryIntegration(t *testing.T) {
	host, err := infra.ReadHostInfo()
	if err != nil {
		// The documented contract: a non-nil error means the figures are an
		// estimate, not that they are unusable. Proceed and just say so.
		t.Logf("host memory is an estimate, not a measurement: %v", err)
	}

	if host.TotalMemoryMB <= 0 {
		t.Fatalf("ReadHostInfo() reported total memory %d MB, which cannot be planned against", host.TotalMemoryMB)
	}
	if host.CPUCores <= 0 {
		t.Fatalf("ReadHostInfo() reported %d CPU cores", host.CPUCores)
	}
	if host.AvailableMemoryMB > host.TotalMemoryMB {
		t.Errorf("available (%d MB) exceeds total (%d MB)", host.AvailableMemoryMB, host.TotalMemoryMB)
	}
	t.Logf("host: total=%d MB available=%d MB cores=%d", host.TotalMemoryMB, host.AvailableMemoryMB, host.CPUCores)

	heapMB, limitMB, err := core.CalculateSafeMemory(host.TotalMemoryMB)
	if host.TotalMemoryMB < core.MinHostMemoryMB {
		// A genuinely tiny host must be refused, and the error must be actionable.
		if err == nil {
			t.Fatalf("CalculateSafeMemory(%d) accepted a sub-%d MB host", host.TotalMemoryMB, core.MinHostMemoryMB)
		}
		t.Logf("correctly refused a %d MB host: %v", host.TotalMemoryMB, err)
		return
	}
	if err != nil {
		t.Fatalf("CalculateSafeMemory(%d) on a supported host: %v", host.TotalMemoryMB, err)
	}

	// The plan must leave headroom on the real machine, not just in theory.
	if heapMB >= host.TotalMemoryMB {
		t.Errorf("planned heap %d MB does not leave the host any memory (total %d MB)", heapMB, host.TotalMemoryMB)
	}
	if limitMB <= heapMB {
		t.Errorf("planned container limit %d MB does not exceed the heap %d MB", limitMB, heapMB)
	}
	if limitMB > host.TotalMemoryMB {
		t.Errorf("planned container limit %d MB exceeds host RAM %d MB", limitMB, host.TotalMemoryMB)
	}
	if heapMB < core.MinMinecraftMemoryMB {
		t.Errorf("planned heap %d MB is below the %d MB boot minimum", heapMB, core.MinMinecraftMemoryMB)
	}

	// A config built from this plan must pass validation and produce a compose
	// file whose hard limit matches the plan: the end-to-end guarantee.
	cfg, err := core.DefaultServerConfig().WithSafeMemory(host.TotalMemoryMB)
	if err != nil {
		t.Fatalf("WithSafeMemory(%d): %v", host.TotalMemoryMB, err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config planned for this host does not validate: %v", err)
	}

	doc, err := core.BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument(): %v", err)
	}
	if doc.MemoryLimitMB != limitMB {
		t.Errorf("compose mem_limit = %d MB, want the planned %d MB", doc.MemoryLimitMB, limitMB)
	}
	if got, _ := doc.EnvValue("MEMORY"); got != cfg.MemoryString() {
		t.Errorf("compose MEMORY = %q, want %q", got, cfg.MemoryString())
	}

	// And the plan must be safe for the *available* memory too: a host that is
	// already 80% full cannot back the same container it could when idle.
	if host.AvailableMemoryMB > 0 && limitMB > host.AvailableMemoryMB {
		t.Logf("note: planned container limit %d MB exceeds currently available %d MB; "+
			"the pre-flight check must warn the operator to free memory before deploying",
			limitMB, host.AvailableMemoryMB)
	}
}
