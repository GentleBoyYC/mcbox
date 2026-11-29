package core

import (
	"strings"
	"testing"
)

// TestCalculateSafeMemoryRejectsLowMemoryHost is the headline guardrail from
// CLAUDE.md §4.1: a host under 1.5 GB must be rejected with a clear error, never
// handed a compose file with a 1024 MB heap it cannot back with real pages.
func TestCalculateSafeMemoryRejectsLowMemoryHost(t *testing.T) {
	for _, host := range []int{1, 512, 1024, 1535} {
		heap, limit, err := CalculateSafeMemory(host)
		if err == nil {
			t.Fatalf("CalculateSafeMemory(%d) = (%d, %d, nil), want an error for sub-%d MB hosts",
				host, heap, limit, MinHostMemoryMB)
		}
		if heap != 0 || limit != 0 {
			t.Errorf("CalculateSafeMemory(%d) returned (%d, %d) alongside an error, want zeros", host, heap, limit)
		}
		msg := err.Error()
		if !strings.Contains(msg, "minimum") {
			t.Errorf("CalculateSafeMemory(%d) error %q should explain the minimum requirement", host, msg)
		}
		if !strings.Contains(msg, "1536") && !strings.Contains(msg, "below") {
			t.Errorf("CalculateSafeMemory(%d) error %q should name the threshold", host, msg)
		}
	}
}

// TestCalculateSafeMemoryRejectsNonPositive covers a failed host-RAM probe,
// which must not be confused with "a host with 0 MB" and must not silently
// produce a plan.
func TestCalculateSafeMemoryRejectsNonPositive(t *testing.T) {
	for _, host := range []int{0, -1, -4096} {
		if _, _, err := CalculateSafeMemory(host); err == nil {
			t.Fatalf("CalculateSafeMemory(%d) returned nil error, want a probe-failure error", host)
		}
	}
}

// TestCalculateSafeMemoryTable pins the algorithm's exact outputs so a later
// "optimisation" of the constants cannot quietly hand a 4 GB VPS 3.5 GB of heap.
func TestCalculateSafeMemoryTable(t *testing.T) {
	tests := []struct {
		name        string
		hostMB      int
		wantHeapMB  int
		wantLimitMB int
	}{
		{"exact floor (1.5 GiB)", 1536, 1024, 1280},
		{"2 GiB", 2048, 1148, 1532},
		{"4 GiB", 4096, 3196, 3580},
		{"8 GiB", 8192, 7292, 7676},
		{"16 GiB", 16384, 15484, 15868},
		{"just above floor", 1537, 1024, 1281},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			heap, limit, err := CalculateSafeMemory(tc.hostMB)
			if err != nil {
				t.Fatalf("CalculateSafeMemory(%d) unexpected error: %v", tc.hostMB, err)
			}
			if heap != tc.wantHeapMB {
				t.Errorf("heap = %d, want %d", heap, tc.wantHeapMB)
			}
			if limit != tc.wantLimitMB {
				t.Errorf("containerLimit = %d, want %d", limit, tc.wantLimitMB)
			}
		})
	}
}

// TestCalculateSafeMemoryInvariants checks the properties that must hold for
// *every* host size, not just the pinned table. These are the invariants that
// actually prevent CrashLoopBackOff.
func TestCalculateSafeMemoryInvariants(t *testing.T) {
	for host := MinHostMemoryMB; host <= 128*1024; host += 137 {
		heap, limit, err := CalculateSafeMemory(host)
		if err != nil {
			t.Fatalf("CalculateSafeMemory(%d) unexpected error: %v", host, err)
		}

		// 1. The heap is always strictly smaller than the host: never allocate
		//    the whole box to the JVM.
		if heap >= host {
			t.Errorf("host %d MB: heap %d MB allocates the entire host", host, heap)
		}
		// 2. The container must never be allowed to eat the whole host; a floor
		//    is left for the kernel, sshd and the docker daemon.
		if limit > host-HostOSFloorMB {
			t.Errorf("host %d MB: container limit %d MB leaves less than the %d MB OS floor",
				host, limit, HostOSFloorMB)
		}
		// 3. The JVM needs off-heap room inside the container, otherwise the
		//    cgroup OOM killer fires on metaspace/Netty buffers.
		if limit-heap < MinContainerOverheadMB {
			t.Errorf("host %d MB: only %d MB off-heap headroom (heap=%d limit=%d), need >= %d",
				host, limit-heap, heap, limit, MinContainerOverheadMB)
		}
		// 4. The heap is never below the minimum that can boot Paper.
		if heap < MinMinecraftMemoryMB {
			t.Errorf("host %d MB: heap %d MB is below the %d MB boot minimum",
				host, heap, MinMinecraftMemoryMB)
		}
		// 5. The heap is capped so a 512 GB host does not produce a slower JVM.
		if heap > MaxMinecraftMemoryMB {
			t.Errorf("host %d MB: heap %d MB exceeds the %d MB ceiling", host, heap, MaxMinecraftMemoryMB)
		}
	}
}

// TestPlanMemoryKeepsReserveForHost documents the mandated formula literally:
// safe heap = max(1024, host - 900).
func TestPlanMemoryKeepsReserveForHost(t *testing.T) {
	plan, err := PlanMemory(8192)
	if err != nil {
		t.Fatalf("PlanMemory(8192) error: %v", err)
	}
	if want := 8192 - HostReserveMB; plan.HeapMB != want {
		t.Errorf("PlanMemory(8192).HeapMB = %d, want %d (host minus %d MB reserve)",
			plan.HeapMB, want, HostReserveMB)
	}
	if plan.HostTotalMB != 8192 {
		t.Errorf("HostTotalMB = %d, want 8192", plan.HostTotalMB)
	}
	if got, want := plan.OffHeapMB(), plan.ContainerLimitMB-plan.HeapMB; got != want {
		t.Errorf("OffHeapMB() = %d, want %d", got, want)
	}
	if plan.OffHeapMB() < MinContainerOverheadMB {
		t.Errorf("off-heap headroom %d MB is below the %d MB minimum", plan.OffHeapMB(), MinContainerOverheadMB)
	}
}

// TestParseCoreType covers wizard input and the aliases operators actually type.
func TestParseCoreType(t *testing.T) {
	tests := []struct {
		in      string
		want    CoreType
		wantErr bool
	}{
		{"paper", CorePaper, false},
		{"PAPER", CorePaper, false},
		{"  PaperMc  ", CorePaper, false},
		{"purpur", CorePurpur, false},
		{"PurPur", CorePurpur, false},
		{"vanilla", CoreVanilla, false},
		{"mojang", CoreVanilla, false},
		{"official", CoreVanilla, false},
		{"forge", "", true},
		{"fabric", "", true},
		{"", "", true},
		{"paper ", CorePaper, false},
		{"papr", "", true},
	}

	for _, tc := range tests {
		got, err := ParseCoreType(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseCoreType(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseCoreType(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseCoreType(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestNormalizeFillsDefaults ensures a zero-value config never reaches the
// compose generator with empty fields.
func TestNormalizeFillsDefaults(t *testing.T) {
	n := ServerConfig{}.Normalize()

	if n.ServerName != DefaultServerName {
		t.Errorf("ServerName = %q, want %q", n.ServerName, DefaultServerName)
	}
	if n.CoreType != CorePaper {
		t.Errorf("CoreType = %q, want %q", n.CoreType, CorePaper)
	}
	if n.MCVersion != DefaultMCVersion {
		t.Errorf("MCVersion = %q, want %q", n.MCVersion, DefaultMCVersion)
	}
	if n.Port != DefaultPort {
		t.Errorf("Port = %d, want %d", n.Port, DefaultPort)
	}
	if n.BedrockPort != DefaultBedrockPort {
		t.Errorf("BedrockPort = %d, want %d", n.BedrockPort, DefaultBedrockPort)
	}
	if n.DataDir != DefaultDataDir {
		t.Errorf("DataDir = %q, want %q", n.DataDir, DefaultDataDir)
	}
	if n.MirrorURL != DefaultMirrorURL {
		t.Errorf("MirrorURL = %q, want %q", n.MirrorURL, DefaultMirrorURL)
	}
	if n.AllocatedMemoryMB != 0 {
		t.Errorf("AllocatedMemoryMB = %d, want 0: Normalize must never invent a heap size", n.AllocatedMemoryMB)
	}
}

// TestNormalizeIsIdempotent guards against Normalize drifting on every call.
func TestNormalizeIsIdempotent(t *testing.T) {
	once := ServerConfig{ServerName: "  My Server  ", MCVersion: " 1.21.4 "}.Normalize()
	twice := once.Normalize()
	if once != twice {
		t.Errorf("Normalize is not idempotent:\n once = %+v\ntwice = %+v", once, twice)
	}
}

// TestValidateRejectsBrokenConfigs walks the failure modes the wizard can hit.
func TestValidateRejectsBrokenConfigs(t *testing.T) {
	valid := func() ServerConfig {
		return ServerConfig{
			ServerName:        "survival",
			CoreType:          CorePaper,
			MCVersion:         "1.21.4",
			Port:              25565,
			OnlineMode:        true,
			AllocatedMemoryMB: 4096,
		}
	}

	tests := []struct {
		name    string
		mutate  func(*ServerConfig)
		wantSub string
	}{
		{"valid baseline", func(*ServerConfig) {}, ""},
		{"unknown core", func(c *ServerConfig) { c.CoreType = "forge" }, "unsupported core type"},
		{"empty name", func(c *ServerConfig) { c.ServerName = "   " }, ""}, // normalizes to default, still valid
		{"bad name chars", func(c *ServerConfig) { c.ServerName = "bad$name!" }, "invalid server name"},
		{"port too low", func(c *ServerConfig) { c.Port = 0 }, ""}, // 0 normalizes to default
		{"port negative", func(c *ServerConfig) { c.Port = -5 }, "invalid port"},
		{"port too high", func(c *ServerConfig) { c.Port = 70000 }, "invalid port"},
		{"bad version", func(c *ServerConfig) { c.MCVersion = "newest" }, "invalid Minecraft version"},
		{"empty version", func(c *ServerConfig) { c.MCVersion = "" }, ""}, // normalizes to LATEST
		{"no memory", func(c *ServerConfig) { c.AllocatedMemoryMB = 0 }, "memory not planned"},
		{"tiny heap", func(c *ServerConfig) { c.AllocatedMemoryMB = 512 }, "below the 1024 MB minimum"},
		{"absurd heap", func(c *ServerConfig) { c.AllocatedMemoryMB = 200000 }, "sanity ceiling"},
		{"limit below heap", func(c *ServerConfig) { c.ContainerLimitMB = 4000 }, "must exceed the 4096 MB heap"},
		{"limit equals heap", func(c *ServerConfig) { c.ContainerLimitMB = 4096 }, "must exceed the 4096 MB heap"},
		{"limit headroom too small", func(c *ServerConfig) { c.ContainerLimitMB = 4200 }, "off-heap"},
		{"bedrock port clash", func(c *ServerConfig) {
			c.Port = 19132
			c.BedrockPort = 19132
		}, "port conflict"},
		{"non-zip world", func(c *ServerConfig) { c.WorldZipPath = "/tmp/world.tar.gz" }, "not a .zip"},
		{"bad mirror scheme", func(c *ServerConfig) { c.MirrorURL = "ftp://example.com" }, "scheme must be http or https"},
		{"mirror without host", func(c *ServerConfig) { c.MirrorURL = "https://" }, "invalid mirror URL"},
		{"negative uid", func(c *ServerConfig) { c.RunAsUID = -1 }, "must be positive"},
		{"uid without gid", func(c *ServerConfig) { c.RunAsUID = 1000 }, "must be set together"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid()
			tc.mutate(&cfg)
			err := cfg.Validate()

			if tc.wantSub == "" {
				if err != nil {
					t.Fatalf("Validate() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want an error containing %q", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("Validate() error = %q, want it to contain %q", err, tc.wantSub)
			}
		})
	}
}

// TestWithSafeMemory ensures the host budget, not the operator, decides the heap.
func TestWithSafeMemory(t *testing.T) {
	cfg := DefaultServerConfig()

	got, err := cfg.WithSafeMemory(4096)
	if err != nil {
		t.Fatalf("WithSafeMemory(4096) error: %v", err)
	}
	if got.AllocatedMemoryMB != 3196 {
		t.Errorf("AllocatedMemoryMB = %d, want 3196", got.AllocatedMemoryMB)
	}
	if got.ContainerLimitMB != 3580 {
		t.Errorf("ContainerLimitMB = %d, want 3580", got.ContainerLimitMB)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("config produced by WithSafeMemory does not validate: %v", err)
	}

	// The original must be untouched: value semantics, no spooky action.
	if cfg.AllocatedMemoryMB != 0 {
		t.Errorf("WithSafeMemory mutated the receiver: AllocatedMemoryMB = %d", cfg.AllocatedMemoryMB)
	}

	// A host that is too small must propagate the error, not a zero config.
	if _, err := cfg.WithSafeMemory(512); err == nil {
		t.Error("WithSafeMemory(512) = nil error, want the low-memory error")
	}
}

// TestValidateForHost catches a config copied from a bigger machine.
func TestValidateForHost(t *testing.T) {
	cfg, err := DefaultServerConfig().WithSafeMemory(16384)
	if err != nil {
		t.Fatalf("WithSafeMemory(16384) error: %v", err)
	}
	if err := cfg.ValidateForHost(16384); err != nil {
		t.Errorf("ValidateForHost(same host) error: %v", err)
	}

	err = cfg.ValidateForHost(2048)
	if err == nil {
		t.Fatal("ValidateForHost(2048) = nil, want a mismatch error for a 15 GB heap on a 2 GB host")
	}
	if !strings.Contains(err.Error(), "can safely provide") {
		t.Errorf("ValidateForHost error = %q, want an actionable hint", err)
	}

	if err := cfg.ValidateForHost(1024); err == nil {
		t.Error("ValidateForHost(1024) = nil, want the low-memory error to propagate")
	}
}

// TestTypeEnvMapping pins the core -> itzg TYPE mapping. Vanilla must never be
// sent to PAPER, or the operator gets a Paper server they did not ask for.
func TestTypeEnvMapping(t *testing.T) {
	tests := []struct {
		core CoreType
		want string
	}{
		{CorePaper, "PAPER"},
		{CorePurpur, "PURPUR"},
		{CoreVanilla, "VANILLA"},
		{"", "PAPER"},
	}
	for _, tc := range tests {
		cfg := ServerConfig{CoreType: tc.core}
		if got := cfg.TypeEnv(); got != tc.want {
			t.Errorf("ServerConfig{CoreType:%q}.TypeEnv() = %q, want %q", tc.core, got, tc.want)
		}
	}
}

// TestMemoryString ensures the itzg MEMORY value is never rounded up to whole GiB.
func TestMemoryString(t *testing.T) {
	tests := []struct {
		mb   int
		want string
	}{
		{1024, "1024M"},
		{1536, "1536M"},
		{3196, "3196M"},
		{7292, "7292M"},
	}
	for _, tc := range tests {
		cfg := ServerConfig{AllocatedMemoryMB: tc.mb}
		if got := cfg.MemoryString(); got != tc.want {
			t.Errorf("MemoryString() with %d MB = %q, want %q", tc.mb, got, tc.want)
		}
	}
}

// TestEffectiveContainerLimit covers both the derived and the explicit path.
func TestEffectiveContainerLimit(t *testing.T) {
	derived := ServerConfig{AllocatedMemoryMB: 4096}
	if got, want := derived.EffectiveContainerLimitMB(), 4096+ContainerOverheadMB; got != want {
		t.Errorf("EffectiveContainerLimitMB() = %d, want %d", got, want)
	}

	explicit := ServerConfig{AllocatedMemoryMB: 4096, ContainerLimitMB: 5000}
	if got := explicit.EffectiveContainerLimitMB(); got != 5000 {
		t.Errorf("EffectiveContainerLimitMB() = %d, want the explicit 5000", got)
	}
}

// TestSanitizeContainerName keeps docker from rejecting the name it is handed.
func TestSanitizeContainerName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"My Server", "mcbox-my-server"},
		{"  survival  ", "mcbox-survival"},
		{"a b  c", "mcbox-a-b-c"},
		{"!!!", "mcbox-server"},
		{"", "mcbox-server"},
		{"Mom's SMP (2024)", "mcbox-mom-s-smp-2024"},
	}

	for _, tc := range tests {
		if got := SanitizeContainerName(tc.in); got != tc.want {
			t.Errorf("SanitizeContainerName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	long := strings.Repeat("x", 200)
	got := SanitizeContainerName(long)
	if len(got) > 63 {
		t.Errorf("SanitizeContainerName(long) produced %d chars, docker allows 63", len(got))
	}
	if !strings.HasPrefix(got, "mcbox-") {
		t.Errorf("SanitizeContainerName(long) = %q, want the mcbox- prefix preserved", got)
	}
}

// TestPluginCapable makes sure Geyser can never be requested on Vanilla.
func TestPluginCapable(t *testing.T) {
	if !CorePaper.PluginCapable() || !CorePurpur.PluginCapable() {
		t.Error("paper and purpur must be plugin-capable, Geyser depends on it")
	}
	if CoreVanilla.PluginCapable() {
		t.Error("vanilla must not be plugin-capable: it cannot load Geyser/Floodgate")
	}
}
