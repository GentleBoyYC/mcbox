package core

import (
	"strings"
	"testing"
)

// deployedConfig returns a valid, fully-planned config usable by every test.
func deployedConfig(t *testing.T) ServerConfig {
	t.Helper()
	cfg, err := DefaultServerConfig().WithSafeMemory(8192)
	if err != nil {
		t.Fatalf("WithSafeMemory(8192): %v", err)
	}
	return cfg
}

// TestBuildComposeDocumentHappyPath checks the mandatory contract from the
// Phase 1 spec: image, env mapping, volume, port, restart policy, hard limit.
func TestBuildComposeDocumentHappyPath(t *testing.T) {
	cfg := deployedConfig(t)
	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}

	if doc.Image != MinecraftImage {
		t.Errorf("Image = %q, want %q", doc.Image, MinecraftImage)
	}
	if doc.Restart != "unless-stopped" {
		t.Errorf("Restart = %q, want %q", doc.Restart, "unless-stopped")
	}
	if doc.MemoryLimitMB != cfg.EffectiveContainerLimitMB() {
		t.Errorf("MemoryLimitMB = %d, want %d", doc.MemoryLimitMB, cfg.EffectiveContainerLimitMB())
	}

	// The hard limit must exceed the heap, or the kernel kills the JVM.
	if doc.MemoryLimitMB <= cfg.AllocatedMemoryMB {
		t.Errorf("MemoryLimitMB %d MB does not exceed the %d MB heap", doc.MemoryLimitMB, cfg.AllocatedMemoryMB)
	}

	// Data volume must be the exact ./data:/data bind mount.
	if len(doc.Volumes) != 1 || doc.Volumes[0] != DefaultDataDir+":/data" {
		t.Errorf("Volumes = %v, want [%q]", doc.Volumes, DefaultDataDir+":/data")
	}

	env := doc.EnvMap()
	mandatory := map[string]string{
		"EULA":             "TRUE",
		"TYPE":             "PAPER",
		"VERSION":          cfg.MCVersion,
		"MEMORY":           "7292M",
		"ONLINE_MODE":      "TRUE",
		"ENABLE_WHITELIST": "FALSE",
		"USE_AIKAR_FLAGS":  "true",
	}
	for k, want := range mandatory {
		got, ok := env[k]
		if !ok {
			t.Errorf("environment is missing mandatory key %q", k)
			continue
		}
		if got != want {
			t.Errorf("environment[%q] = %q, want %q", k, got, want)
		}
	}

	// No Geyser: exactly one published port and it is the TCP Java port.
	if len(doc.Ports) != 1 {
		t.Fatalf("Ports = %v, want exactly the java port when Geyser is off", doc.Ports)
	}
	if doc.Ports[0].String() != "25565:25565" {
		t.Errorf("Ports[0] = %q, want %q", doc.Ports[0].String(), "25565:25565")
	}
	if _, ok := env["PLUGINS"]; ok {
		t.Error("PLUGINS must not be emitted when Geyser is disabled")
	}
}

// TestGeyserAppendsBedrockPorts is the second headline requirement: enabling
// bedrock support must publish the Bedrock port on BOTH TCP and UDP and inject
// both plugin jars.
//
// Both protocols are required: modern GeyserMC defaults to the "nethernet"
// transport, which uses TCP for signalling and UDP for the WebRTC stream.
// Publishing only UDP produces a Bedrock client that authenticates and then
// hangs on "Connecting to server".
func TestGeyserAppendsBedrockPorts(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.EnableGeyser = true

	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}

	var foundTCPJava, foundUDPBedrock, foundTCPBedrock bool
	for _, p := range doc.Ports {
		// Compare structured fields, not strings: the renderer omits the
		// redundant "/tcp" suffix because tcp is the compose default.
		switch {
		case p.Host == 25565 && p.Container == 25565 && p.Protocol == "tcp":
			foundTCPJava = true
		case p.Host == 19132 && p.Container == 19132 && p.Protocol == "udp":
			foundUDPBedrock = true
		case p.Host == 19132 && p.Container == 19132 && p.Protocol == "tcp":
			foundTCPBedrock = true
		default:
			t.Errorf("unexpected port mapping %q", p.String())
		}
	}
	if !foundTCPJava {
		t.Errorf("missing TCP java port; got %v", doc.Ports)
	}
	if !foundUDPBedrock {
		t.Errorf("missing UDP bedrock port 19132/udp; got %v", doc.Ports)
	}
	if !foundTCPBedrock {
		t.Errorf("missing TCP bedrock port 19132/tcp (Geyser nethernet signalling); got %v", doc.Ports)
	}

	plugins, ok := doc.EnvValue("PLUGINS")
	if !ok {
		t.Fatal("PLUGINS env var is missing when Geyser is enabled")
	}
	if !strings.Contains(plugins, GeyserPluginURL) {
		t.Errorf("PLUGINS = %q, want it to contain the Geyser jar %q", plugins, GeyserPluginURL)
	}
	if !strings.Contains(plugins, FloodgatePluginURL) {
		t.Errorf("PLUGINS = %q, want it to contain the Floodgate jar %q", plugins, FloodgatePluginURL)
	}
	// The image separates entries with commas and would treat a space as part
	// of the URL, producing a 404 at boot.
	if strings.ContainsAny(plugins, " \n\t") {
		t.Errorf("PLUGINS = %q contains whitespace; the image splits on commas only", plugins)
	}
	// PLUGINS is a raw mcopy list: Modrinth/Hangar prefixes would be treated as
	// container filesystem paths and fail with "Source file does not exist".
	for _, bad := range []string{"modrinth:", "hangar:", "spigot:"} {
		if strings.Contains(plugins, bad) {
			t.Errorf("PLUGINS = %q contains the %q prefix, which the image does not understand in PLUGINS",
				plugins, bad)
		}
	}

	// Bedrock port must be configurable, not hard-coded.
	cfg.BedrockPort = 19133
	doc2, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() with custom bedrock port: %v", err)
	}
	var custom int
	for _, p := range doc2.Ports {
		if p.Host != 19133 {
			continue
		}
		custom++
		if p.Container != 19133 {
			t.Errorf("bedrock mapping %q must map the same port on both sides", p.String())
		}
	}
	if custom != 2 {
		t.Errorf("custom bedrock port produced %d mappings, want 2 (tcp+udp); ports = %v", custom, doc2.Ports)
	}
}

// TestGeyserRejectedOnVanilla prevents a config that would download plugin jars
// into a server that cannot load them.
func TestGeyserRejectedOnVanilla(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.CoreType = CoreVanilla
	cfg.EnableGeyser = true

	_, err := BuildComposeDocument(cfg)
	if err == nil {
		t.Fatal("BuildComposeDocument() = nil error, want a rejection for Geyser on vanilla")
	}
	if !strings.Contains(err.Error(), "plugin-capable") {
		t.Errorf("error = %q, want it to explain the plugin-capable requirement", err)
	}

	if got := PluginDownloadList(cfg); got != nil {
		t.Errorf("PluginDownloadList() on vanilla = %v, want nil", got)
	}
}

// TestPluginDownloadListOrdering keeps Geyser before Floodgate: Floodgate's
// config is written by Geyser on first boot, so installing it first is useless.
func TestPluginDownloadListOrdering(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.EnableGeyser = true

	got := PluginDownloadList(cfg)
	want := []string{GeyserPluginURL, FloodgatePluginURL}
	if len(got) != len(want) {
		t.Fatalf("PluginDownloadList() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("PluginDownloadList()[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Disabled Geyser means nothing to install.
	cfg.EnableGeyser = false
	if got := PluginDownloadList(cfg); got != nil {
		t.Errorf("PluginDownloadList() with Geyser off = %v, want nil", got)
	}
}

// TestOnlineModeWhitelistMapping covers the 正版/离线 switch, which is the single
// most common misconfiguration on cracked-client servers.
func TestOnlineModeWhitelistMapping(t *testing.T) {
	tests := []struct {
		name          string
		onlineMode    bool
		whitelist     bool
		wantOnline    string
		wantWhitelist string
	}{
		{"official server with whitelist", true, true, "TRUE", "TRUE"},
		{"official server open", true, false, "TRUE", "FALSE"},
		{"offline (cracked) server with whitelist", false, true, "FALSE", "TRUE"},
		{"offline (cracked) server open", false, false, "FALSE", "FALSE"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := deployedConfig(t)
			cfg.OnlineMode = tc.onlineMode
			cfg.Whitelist = tc.whitelist

			doc, err := BuildComposeDocument(cfg)
			if err != nil {
				t.Fatalf("BuildComposeDocument() error: %v", err)
			}

			if got, _ := doc.EnvValue("ONLINE_MODE"); got != tc.wantOnline {
				t.Errorf("ONLINE_MODE = %q, want %q", got, tc.wantOnline)
			}
			if got, _ := doc.EnvValue("ENABLE_WHITELIST"); got != tc.wantWhitelist {
				t.Errorf("ENABLE_WHITELIST = %q, want %q", got, tc.wantWhitelist)
			}
		})
	}
}

// TestCoreTypeEnvMapping makes sure the TYPE line matches the selected core.
func TestCoreTypeEnvMapping(t *testing.T) {
	tests := []struct {
		core CoreType
		want string
	}{
		{CorePaper, "PAPER"},
		{CorePurpur, "PURPUR"},
		{CoreVanilla, "VANILLA"},
	}
	for _, tc := range tests {
		cfg := deployedConfig(t)
		cfg.CoreType = tc.core
		doc, err := BuildComposeDocument(cfg)
		if err != nil {
			t.Fatalf("BuildComposeDocument(%s) error: %v", tc.core, err)
		}
		if got, _ := doc.EnvValue("TYPE"); got != tc.want {
			t.Errorf("TYPE for core %q = %q, want %q", tc.core, got, tc.want)
		}
	}
}

// TestAikarFlagsNotEmpty and ZGC never coexist: they are competing GC profiles.
func TestAikarFlagsNotEmpty(t *testing.T) {
	cfg := deployedConfig(t)
	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}
	if got, ok := doc.EnvValue("USE_AIKAR_FLAGS"); !ok || got != "true" {
		t.Errorf("USE_AIKAR_FLAGS = %q (present=%v), want \"true\"", got, ok)
	}
	// We must not also pin a ZGC flag: Aikar's flags already select G1.
	if jvm, ok := doc.EnvValue(containerJVMFlagsVar); ok && strings.Contains(jvm, "ZGC") {
		t.Errorf("%s = %q pins ZGC while Aikar flags are on; the two GC profiles conflict", containerJVMFlagsVar, jvm)
	}
}

// TestComposeYAMLIsStructuredAndSafe checks the rendered file itself: quotes,
// section order and the absence of the classic YAML pitfalls.
func TestComposeYAMLIsStructuredAndSafe(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.EnableGeyser = true

	out, err := GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("GenerateCompose() error: %v", err)
	}

	required := []string{
		`image: "itzg/minecraft-server:latest"`,
		`restart: "unless-stopped"`,
		`- "25565:25565"`,
		`- "19132:19132/udp"`,
		`- "19132:19132"`, // tcp is compose's default, so it carries no suffix
		`- "./data:/data"`,
		`mem_limit: "7676m"`,
		`EULA: "TRUE"`,
		`TYPE: "PAPER"`,
		`MEMORY: "7292M"`,
		`ONLINE_MODE: "TRUE"`,
		`ENABLE_WHITELIST: "FALSE"`,
		`USE_AIKAR_FLAGS: "true"`,
		"services:",
		"    environment:",
		"    ports:",
		"    volumes:",
	}
	for _, want := range required {
		if !strings.Contains(out, want) {
			t.Errorf("generated compose is missing %q\n---\n%s", want, out)
		}
	}

	// Ports must be quoted: YAML 1.1 parses an unquoted 19132:19132 as a
	// sexagesimal integer, quietly corrupting the mapping.
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "- ") {
			continue
		}
		item := strings.TrimPrefix(trimmed, "- ")
		if !strings.HasPrefix(item, `"`) || !strings.HasSuffix(item, `"`) {
			t.Errorf("list item is not quoted: %q", line)
		}
	}

	// No tabs: YAML forbids them for indentation.
	if strings.Contains(out, "\t") {
		t.Error("generated compose contains a tab; YAML indentation must be spaces")
	}
}

// TestComposeYAMLIsDeterministic is what makes the golden-file style assertions
// safe: two runs of the same config must be byte-identical.
func TestComposeYAMLIsDeterministic(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.EnableGeyser = true

	first, err := GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("GenerateCompose() error: %v", err)
	}
	for i := 0; i < 20; i++ {
		next, err := GenerateCompose(cfg)
		if err != nil {
			t.Fatalf("GenerateCompose() run %d error: %v", i, err)
		}
		if next != first {
			t.Fatalf("GenerateCompose is not deterministic on run %d", i)
		}
	}
}

// TestGenerateComposeRejectsInvalidConfig ensures the generator never writes a
// file for a config the validator already rejected.
func TestGenerateComposeRejectsInvalidConfig(t *testing.T) {
	tests := []struct {
		name   string
		cfg    ServerConfig
		substr string
	}{
		{
			name:   "no memory planned",
			cfg:    ServerConfig{ServerName: "x", CoreType: CorePaper, Port: 25565},
			substr: "memory not planned",
		},
		{
			name: "container limit below heap",
			cfg: ServerConfig{
				ServerName: "x", CoreType: CorePaper, Port: 25565,
				AllocatedMemoryMB: 4096, ContainerLimitMB: 3000,
			},
			substr: "must exceed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, err := GenerateCompose(tc.cfg)
			if err == nil {
				t.Fatalf("GenerateCompose() = nil error, want rejection\n%s", out)
			}
			if out != "" {
				t.Errorf("GenerateCompose() returned content alongside an error:\n%s", out)
			}
			if !strings.Contains(err.Error(), tc.substr) {
				t.Errorf("error = %q, want it to contain %q", err, tc.substr)
			}
			if !strings.Contains(err.Error(), ComposeFileName) {
				t.Errorf("error = %q, want it to name the file it refused to write", err)
			}
		})
	}
}

// TestComposeUserPinning covers the UID/GID volume-permission fix.
//
// The image's own UID/GID env vars are used, not a compose `user:`. A `user:`
// makes the image's root check fail, which skips its `chown -R /data` and
// reintroduces the root-owned-volume bug this project exists to fix.
func TestComposeUserPinning(t *testing.T) {
	cfg := deployedConfig(t)

	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}
	if _, ok := doc.EnvValue("UID"); ok {
		t.Error("UID must not be emitted by default (image default 1000 is already sane)")
	}
	if strings.Contains(doc.YAML(), "user:") {
		t.Error("generated compose must never emit a user: line; it would skip the image's chown")
	}

	cfg.RunAsUID = 1000
	cfg.RunAsGID = 1000
	doc, err = BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() with uid/gid error: %v", err)
	}
	if got, _ := doc.EnvValue("UID"); got != "1000" {
		t.Errorf("UID = %q, want %q", got, "1000")
	}
	if got, _ := doc.EnvValue("GID"); got != "1000" {
		t.Errorf("GID = %q, want %q", got, "1000")
	}
	if strings.Contains(doc.YAML(), "user:") {
		t.Error("generated compose must use the UID/GID env vars, never a user: line")
	}
}

// TestComposeWorldImportNote ensures the world zip is announced, not mounted.
func TestComposeWorldImportNote(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.WorldZipPath = "/home/mc/world-backup.zip"

	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}
	if len(doc.ManualNotes) == 0 {
		t.Fatal("expected a manual note about the world import")
	}
	joined := strings.Join(doc.ManualNotes, "\n")
	if !strings.Contains(joined, "world-backup.zip") {
		t.Errorf("notes = %q, want the world archive path", joined)
	}
	// The zip must never be bind-mounted: the image expects an extracted world.
	for _, v := range doc.Volumes {
		if strings.Contains(v, ".zip") {
			t.Errorf("volumes = %v must not mount the zip archive directly", v)
		}
	}
}

// TestComposeMirrorNoteOnlyWhenCustom keeps the generated file quiet for the
// common case while still recording an operator's mirror.
func TestComposeMirrorNoteOnlyWhenCustom(t *testing.T) {
	cfg := deployedConfig(t)
	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}
	for _, n := range doc.ManualNotes {
		if strings.Contains(n, "mirror") {
			t.Errorf("default config should not emit a mirror note, got %q", n)
		}
	}

	cfg.MirrorURL = "https://mirror.example.com/modrinth/v2"
	doc, err = BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() with mirror error: %v", err)
	}
	joined := strings.Join(doc.ManualNotes, "\n")
	if !strings.Contains(joined, cfg.MirrorURL) {
		t.Errorf("notes = %q, want the custom mirror URL", joined)
	}
}

// TestComposeLogRotationPreventsDiskFull guards against a cheap VPS filling its
// disk with json-file logs and then failing every world write.
func TestComposeLogRotationPreventsDiskFull(t *testing.T) {
	cfg := deployedConfig(t)
	out, err := GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("GenerateCompose() error: %v", err)
	}
	for _, want := range []string{"logging:", "driver: json-file", "max-size:", "max-file:"} {
		if !strings.Contains(out, want) {
			t.Errorf("generated compose is missing log rotation key %q", want)
		}
	}
}

// TestComposePortsAlwaysQuoted and memswap parity are the two remaining
// "silently broken on a different host" traps.
func TestComposeMemoryAndSwapParity(t *testing.T) {
	cfg := deployedConfig(t)
	out, err := GenerateCompose(cfg)
	if err != nil {
		t.Fatalf("GenerateCompose() error: %v", err)
	}
	wantLimit := `mem_limit: "7676m"`
	wantSwap := `memswap_limit: "7676m"`
	if !strings.Contains(out, wantLimit) {
		t.Errorf("missing %q", wantLimit)
	}
	// Setting swap higher than memory lets the container thrash instead of
	// failing fast, which is exactly the hang we are avoiding.
	if !strings.Contains(out, wantSwap) {
		t.Errorf("missing %q (memswap must equal mem_limit so the box fails fast instead of thrashing)", wantSwap)
	}
}

// TestComposePortStringFormat pins the short-syntax renderer.
func TestComposePortStringFormat(t *testing.T) {
	tests := []struct {
		port ComposePort
		want string
	}{
		{ComposePort{Host: 25565, Container: 25565}, "25565:25565"},
		{ComposePort{Host: 25565, Container: 25565, Protocol: "tcp"}, "25565:25565"},
		{ComposePort{Host: 19132, Container: 19132, Protocol: "udp"}, "19132:19132/udp"},
		{ComposePort{Host: 25566, Container: 25565}, "25566:25565"},
	}
	for _, tc := range tests {
		if got := tc.port.String(); got != tc.want {
			t.Errorf("ComposePort%+v.String() = %q, want %q", tc.port, got, tc.want)
		}
	}
}

// TestSortedEnvKeysIsSorted is what the wizard's summary screen relies on.
func TestSortedEnvKeysIsSorted(t *testing.T) {
	cfg := deployedConfig(t)
	cfg.EnableGeyser = true
	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		t.Fatalf("BuildComposeDocument() error: %v", err)
	}

	keys := doc.SortedEnvKeys()
	if len(keys) == 0 {
		t.Fatal("SortedEnvKeys() is empty")
	}
	for i := 1; i < len(keys); i++ {
		if keys[i-1] > keys[i] {
			t.Fatalf("SortedEnvKeys() is not sorted: %q before %q", keys[i-1], keys[i])
		}
	}
	// Every emitted key must be present exactly once.
	seen := map[string]int{}
	for _, k := range keys {
		seen[k]++
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("env key %q appears %d times", k, n)
		}
	}
}
