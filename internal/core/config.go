// Package core holds mcbox's pure domain models and business logic.
//
// Architectural rule (CLAUDE.md §3): this package MUST NOT import any CLI/TUI
// package. It only depends on the Go standard library so that every rule below
// stays unit-testable without Docker, a network, or a terminal.
package core

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// CoreType identifies the Minecraft server implementation to deploy.
//
// mcbox only supports the three families the itzg/minecraft-server image can
// install and auto-update itself; anything modded (Forge/Fabric/NeoForge)
// needs a curated modpack and is deliberately out of scope for v1.
type CoreType string

const (
	// CorePaper is PaperMC — the default: best performance and plugin support.
	CorePaper CoreType = "paper"
	// CorePurpur is Purpur — a Paper fork exposing extra gameplay settings.
	CorePurpur CoreType = "purpur"
	// CoreVanilla is the unmodified Mojang server.
	CoreVanilla CoreType = "vanilla"
)

// AllCoreTypes lists every supported core, in the order the wizard presents them.
var AllCoreTypes = []CoreType{CorePaper, CorePurpur, CoreVanilla}

// Defaults for a fresh deployment. They are intentionally also the values used
// by ServerConfig.Normalize, so "zero value" and "sane default" never diverge
// in confusing ways.
const (
	// DefaultServerName is the fallback display name and MOTD base.
	DefaultServerName = "mcbox"
	// DefaultMCVersion asks the image for the newest supported release.
	DefaultMCVersion = "LATEST"
	// DefaultPort is the vanilla Java Edition port.
	DefaultPort = 25565
	// DefaultBedrockPort is GeyserMC's listen port for Bedrock clients.
	DefaultBedrockPort = 19132
	// DefaultDataDir is the host directory bind-mounted to the container's /data.
	DefaultDataDir = "./data"
	// DefaultMirrorURL is the canonical Modrinth API v2 base URL. Operators in
	// mainland China can swap in a mirror to speed up plugin downloads.
	DefaultMirrorURL = "https://api.modrinth.com/v2"
)

// GenerateCore parses a human-supplied core name into a CoreType.
func GenerateCore(raw string) (CoreType, error) {
	return ParseCoreType(raw)
}

// ParseCoreType converts a user-supplied string into a CoreType, accepting the
// common aliases operators type in the wild ("papermc", "mojang", ...).
func ParseCoreType(raw string) (CoreType, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "paper", "papermc":
		return CorePaper, nil
	case "purpur":
		return CorePurpur, nil
	case "vanilla", "mojang", "official":
		return CoreVanilla, nil
	default:
		return "", fmt.Errorf("unsupported core type %q: pick one of paper, purpur, vanilla", raw)
	}
}

// ServerConfig is the single source of truth for one Minecraft deployment.
//
// It is a plain value type on purpose: the wizard builds it, the compose
// generator renders it, the Docker layer applies it. Nothing is mutated behind
// the operator's back — derived fields are always produced by explicit methods
// (Normalize, WithSafeMemory) that return copies.
type ServerConfig struct {
	// ServerName is the human-facing name (also the MOTD prefix).
	ServerName string
	// CoreType selects the server implementation (paper/purpur/vanilla).
	CoreType CoreType
	// MCVersion is the Minecraft version, e.g. "1.21.4" or "LATEST".
	MCVersion string
	// Port is the host/container TCP port for Java Edition clients.
	Port int
	// OnlineMode true requires Mojang authentication (正版验证).
	OnlineMode bool
	// Whitelist true enforces the server whitelist (ENABLE_WHITELIST).
	Whitelist bool
	// EnableGeyser true installs GeyserMC + Floodgate and exposes the UDP
	// Bedrock port so phone/console clients (基岩版) can join.
	EnableGeyser bool
	// AllocatedMemoryMB is the JVM heap (-Xms/-Xmx) given to Minecraft.
	AllocatedMemoryMB int
	// WorldZipPath points at a world archive to import. Empty means "generate
	// a fresh world". Only relevant once infra/world.go has staged the file.
	WorldZipPath string
	// MirrorURL is the base URL used for plugin API/download acceleration.
	MirrorURL string

	// BedrockPort is GeyserMC's UDP port. Zero means DefaultBedrockPort.
	BedrockPort int
	// DataDir is the host directory bind-mounted to /data. Zero means "./data".
	DataDir string
	// ContainerLimitMB is the hard docker memory cap for the container. It is
	// always strictly greater than AllocatedMemoryMB so that JVM off-heap
	// allocations (metaspace, code cache, thread stacks, Netty direct buffers)
	// are never what trips the OOM killer. Zero means "derive it" from the heap
	// plus ContainerOverheadMB; WithSafeMemory sets it from the host budget.
	ContainerLimitMB int
	// RunAsUID/RunAsGID optionally pin the container user so that files created
	// in ./data stay owned by an unprivileged host account. Zero means "keep the
	// image default", which is what a single-tenant VPS wants.
	RunAsUID int
	RunAsGID int

	// EnableCNMirror switches on the mainland-China network adaptations: a Docker
	// Hub registry prefix for the base image, and mirror base URLs for the plugin
	// APIs. It is opt-in because a wrong registry prefix turns a slow pull into a
	// hard "manifest unknown" failure, which is worse than the slow pull.
	EnableCNMirror bool
	// CNImagePrefix overrides the auto-chosen registry prefix when EnableCNMirror
	// is set. Empty means core.DefaultCNImagePrefix. A value such as
	// "registry.example.com/" is used verbatim, which is how an operator on a
	// VPC points at their internal mirror.
	CNImagePrefix string
	// CNModrinthBase and CNPaperAPIBase override the plugin API bases. Empty means
	// "derive from EnableCNMirror".
	CNModrinthBase string
	CNPaperAPIBase string
	// BaseImage overrides the server image reference entire. Empty means
	// MinecraftImage. It exists so an operator can pin a digest or a private
	// mirror; the CN prefix is applied on top of it.
	BaseImage string
}

// DefaultServerConfig returns the configuration the wizard starts from.
func DefaultServerConfig() ServerConfig {
	return ServerConfig{
		ServerName:        DefaultServerName,
		CoreType:          CorePaper,
		MCVersion:         DefaultMCVersion,
		Port:              DefaultPort,
		OnlineMode:        true,
		Whitelist:         false,
		EnableGeyser:      false,
		AllocatedMemoryMB: 0, // must be planned from the host budget
		WorldZipPath:      "",
		MirrorURL:         DefaultMirrorURL,
		BedrockPort:       DefaultBedrockPort,
		DataDir:           DefaultDataDir,
		ContainerLimitMB:  0,
	}
}

// Normalize returns a copy with every optional field filled in.
//
// It never invents a memory figure: AllocatedMemoryMB left at zero stays zero
// so Validate can report "plan the memory first" instead of silently shipping a
// server that will be OOM-killed.
func (c ServerConfig) Normalize() ServerConfig {
	n := c
	n.ServerName = strings.TrimSpace(n.ServerName)
	if n.ServerName == "" {
		n.ServerName = DefaultServerName
	}
	if n.CoreType == "" {
		n.CoreType = CorePaper
	}
	n.CoreType = CoreType(strings.ToLower(strings.TrimSpace(string(n.CoreType))))
	n.MCVersion = strings.TrimSpace(n.MCVersion)
	if n.MCVersion == "" {
		n.MCVersion = DefaultMCVersion
	}
	if n.Port == 0 {
		n.Port = DefaultPort
	}
	if n.BedrockPort == 0 {
		n.BedrockPort = DefaultBedrockPort
	}
	n.DataDir = strings.TrimSpace(n.DataDir)
	if n.DataDir == "" {
		n.DataDir = DefaultDataDir
	}
	n.MirrorURL = strings.TrimSpace(n.MirrorURL)
	if n.MirrorURL == "" {
		n.MirrorURL = DefaultMirrorURL
	}
	n.WorldZipPath = strings.TrimSpace(n.WorldZipPath)

	// CN fields: trim only. Resolving the effective prefix is deliberately NOT
	// done here — Normalize must stay a pure "fill in blanks" step, and the
	// prefix depends on EnableCNMirror (see EffectiveImagePrefix), so freezing it
	// here would make toggling CN mode a no-op unless the caller rebuilt the
	// config. An explicitly set MirrorURL wins over the CN default so that a
	// custom mirror survives switching CN mode on.
	n.CNImagePrefix = strings.TrimSpace(n.CNImagePrefix)
	n.CNModrinthBase = strings.TrimSpace(n.CNModrinthBase)
	n.CNPaperAPIBase = strings.TrimSpace(n.CNPaperAPIBase)
	n.BaseImage = strings.TrimSpace(n.BaseImage)
	if n.EnableCNMirror && n.CNModrinthBase != "" && n.MirrorURL == DefaultMirrorURL {
		n.MirrorURL = n.CNModrinthBase
	}
	return n
}

// Validate reports every reason the configuration would produce a broken
// deployment. It validates the normalized form, so callers may pass a
// zero-value config plus the fields they care about.
func (c ServerConfig) Validate() error {
	n := c.Normalize()

	if _, err := ParseCoreType(string(n.CoreType)); err != nil {
		return err
	}

	if err := validateName(n.ServerName); err != nil {
		return err
	}

	if !versionPattern.MatchString(n.MCVersion) {
		return fmt.Errorf("invalid Minecraft version %q: use a concrete release like 1.21.4, or %q",
			n.MCVersion, DefaultMCVersion)
	}

	if err := validatePort("port", n.Port); err != nil {
		return err
	}
	if err := validatePort("bedrock port", n.BedrockPort); err != nil {
		return err
	}
	if n.Port == n.BedrockPort {
		return fmt.Errorf("port conflict: java port and bedrock port are both %d; pick a different bedrock port",
			n.Port)
	}

	if n.AllocatedMemoryMB <= 0 {
		return fmt.Errorf("memory not planned: set AllocatedMemoryMB via WithSafeMemory or CalculateSafeMemory " +
			"(never hand-write a heap size, the host budget is the only safe source)")
	}
	if n.AllocatedMemoryMB < MinMinecraftMemoryMB {
		return fmt.Errorf("allocated memory %d MB is below the %d MB minimum: Paper plus its plugins will "+
			"thrash or refuse to start", n.AllocatedMemoryMB, MinMinecraftMemoryMB)
	}
	if n.AllocatedMemoryMB > MaxMinecraftMemoryMB {
		return fmt.Errorf("allocated memory %d MB exceeds the %d MB sanity ceiling: the JVM gets slower, not "+
			"faster, beyond this point", n.AllocatedMemoryMB, MaxMinecraftMemoryMB)
	}

	if n.ContainerLimitMB != 0 {
		if n.ContainerLimitMB <= n.AllocatedMemoryMB {
			return fmt.Errorf("container limit %d MB must exceed the %d MB heap: the JVM's off-heap memory "+
				"(metaspace, code cache, thread stacks, Netty buffers) would be OOM-killed immediately",
				n.ContainerLimitMB, n.AllocatedMemoryMB)
		}
		if n.ContainerLimitMB-n.AllocatedMemoryMB < MinContainerOverheadMB {
			return fmt.Errorf("container limit %d MB leaves only %d MB for JVM off-heap work; at least %d MB "+
				"is required", n.ContainerLimitMB, n.ContainerLimitMB-n.AllocatedMemoryMB, MinContainerOverheadMB)
		}
	}

	if n.WorldZipPath != "" && !strings.EqualFold(filepathExt(n.WorldZipPath), ".zip") {
		return fmt.Errorf("world archive %q is not a .zip: export the world folder as a zip before importing",
			n.WorldZipPath)
	}

	if err := validateMirrorURL(n.MirrorURL); err != nil {
		return err
	}

	// CN settings: validate the prefix and, if the compose file will be written,
	// prove the final image reference is well formed. A prefix that produces
	// "//itzg/minecraft-server" would fail at `docker compose pull` with a
	// message that says nothing about the prefix, so it is rejected here instead.
	if err := ValidateImagePrefix(n.EffectiveImagePrefix()); err != nil {
		return err
	}
	if _, err := n.ImageReference(); err != nil {
		return err
	}
	if n.EnableCNMirror {
		if err := n.CNMirrorFromConfig().Validate(); err != nil {
			return err
		}
	}

	if n.RunAsUID < 0 || n.RunAsGID < 0 {
		return fmt.Errorf("run-as UID/GID must be positive, got uid=%d gid=%d", n.RunAsUID, n.RunAsGID)
	}
	if (n.RunAsUID == 0) != (n.RunAsGID == 0) {
		return fmt.Errorf("run-as UID and GID must be set together (got uid=%d gid=%d)", n.RunAsUID, n.RunAsGID)
	}

	return nil
}

// HasGeyser reports whether Bedrock (GeyserMC) support is enabled.
func (c ServerConfig) HasGeyser() bool { return c.EnableGeyser }

// TypeEnv maps the core type onto the itzg image's TYPE environment variable.
func (c ServerConfig) TypeEnv() string {
	switch c.Normalize().CoreType {
	case CorePurpur:
		return "PURPUR"
	case CoreVanilla:
		return "VANILLA"
	default:
		return "PAPER"
	}
}

// ContainerName returns a docker-safe container name derived from ServerName.
func (c ServerConfig) ContainerName() string {
	return SanitizeContainerName(c.Normalize().ServerName)
}

// MemoryString renders the heap size the way the itzg image's MEMORY variable
// expects it ("2048M"). It intentionally avoids "2G" so that a 1536 MB plan is
// never rounded up into swap/OOM territory.
func (c ServerConfig) MemoryString() string {
	return fmt.Sprintf("%dM", c.AllocatedMemoryMB)
}

// EffectiveContainerLimitMB returns the hard memory cap to write into the
// compose file: the explicit ContainerLimitMB when set, otherwise the heap plus
// a conservative off-heap reserve.
func (c ServerConfig) EffectiveContainerLimitMB() int {
	if c.ContainerLimitMB > 0 {
		return c.ContainerLimitMB
	}
	return c.AllocatedMemoryMB + ContainerOverheadMB
}

// -----------------------------------------------------------------------------
// Memory safety math (CLAUDE.md §4.1 — 防 OOM 内存算法)
// -----------------------------------------------------------------------------

// Memory-safety guardrails. These numbers are the whole point of the project:
// a Minecraft container that is handed "all the RAM" does not fail loudly, it
// gets SIGKILLed by the kernel after the world has been running for six hours.
const (
	// MinHostMemoryMB is the hard floor for deployment. Below 1.5 GiB the OS,
	// the Docker daemon, and a JVM cannot coexist without swapping.
	MinHostMemoryMB = 1536

	// HostReserveMB is held back from the host for the kernel, sshd, the docker
	// daemon and JVM off-heap work.
	HostReserveMB = 900

	// MinMinecraftMemoryMB is the smallest heap mcbox will ever hand to a
	// Paper server with plugins loaded.
	MinMinecraftMemoryMB = 1024

	// ContainerOverheadMB is the target off-heap headroom inside the container:
	// metaspace (~120 MB), code cache (~80 MB), ~40 thread stacks, GC
	// bookkeeping and Netty direct buffers.
	ContainerOverheadMB = 384

	// MinContainerOverheadMB is the absolute minimum off-heap headroom we will
	// accept before refusing to render a compose file.
	MinContainerOverheadMB = 256

	// HostOSFloorMB is the most the container may ever consume beyond the heap;
	// the host keeps at least this much once the container limit is applied.
	HostOSFloorMB = 256

	// MaxMinecraftMemoryMB is a sanity ceiling. Beyond 64 GiB a single JVM gets
	// slower (longer GC pauses, more pointer chasing), so mcbox stops growing
	// the heap there and leaves the rest for other workloads.
	MaxMinecraftMemoryMB = 65536
)

// MemoryPlan is the resolved, self-consistent memory budget for one deployment.
type MemoryPlan struct {
	// HostTotalMB is the physical RAM that was planned against.
	HostTotalMB int
	// HeapMB is the JVM -Xms/-Xmx value.
	HeapMB int
	// ContainerLimitMB is the docker hard limit (heap + off-heap headroom).
	ContainerLimitMB int
}

// OffHeapMB is the headroom the container has above the JVM heap.
func (p MemoryPlan) OffHeapMB() int { return p.ContainerLimitMB - p.HeapMB }

// CalculateSafeMemory derives a crash-proof memory budget from total host RAM.
//
// Algorithm (CLAUDE.md §4.1, applied literally and then made self-consistent):
//
//  1. Reject hosts below MinHostMemoryMB (1536 MB) with an actionable error.
//  2. heap = max(1024, hostTotal - 900)             ← the mandated formula
//  3. heap is additionally capped at MaxMinecraftMemoryMB.
//  4. containerLimit = heap + 384 (JVM off-heap), then clamped so the container
//     never consumes more than hostTotal - 256 (HostOSFloorMB).
//
// Step 4 is what makes the plan safe at both ends: on a 1.5 GiB VPS the
// container limit is clamped so the kernel keeps a floor to breathe, and on a
// 64 GiB host the container is never allowed to claim the whole box.
//
// The returned containerLimitMB is always strictly greater than mcMemoryMB by at
// least MinContainerOverheadMB, which is the invariant docker relies on to avoid
// killing the JVM for non-heap allocations.
func CalculateSafeMemory(hostTotalMB int) (mcMemoryMB int, containerLimitMB int, err error) {
	plan, planErr := PlanMemory(hostTotalMB)
	if planErr != nil {
		return 0, 0, planErr
	}
	return plan.HeapMB, plan.ContainerLimitMB, nil
}

// PlanMemory is CalculateSafeMemory with the full audit trail attached, which is
// what the dashboard and the "why is my server hanging?" diagnostics show.
func PlanMemory(hostTotalMB int) (MemoryPlan, error) {
	if hostTotalMB <= 0 {
		return MemoryPlan{}, fmt.Errorf("cannot plan memory: host RAM was reported as %d MB; "+
			"the detection in infra.ReadHostInfo failed, re-run on the target host", hostTotalMB)
	}
	if hostTotalMB < MinHostMemoryMB {
		return MemoryPlan{}, fmt.Errorf("host RAM %d MB is below the %d MB minimum: a JVM with Aikar flags needs "+
			"~1 GiB of heap plus ~400 MB of off-heap memory, and the kernel still needs room; "+
			"upgrade the VPS or run Minecraft elsewhere", hostTotalMB, MinHostMemoryMB)
	}

	heap := hostTotalMB - HostReserveMB
	if heap < MinMinecraftMemoryMB {
		heap = MinMinecraftMemoryMB
	}
	if heap > MaxMinecraftMemoryMB {
		heap = MaxMinecraftMemoryMB
	}

	limit := heap + ContainerOverheadMB
	if maxContainer := hostTotalMB - HostOSFloorMB; limit > maxContainer {
		limit = maxContainer
	}

	// Defensive: the clamp above can never take us below the invariant for
	// supported hosts, but if a future constant changes that, fail loudly
	// instead of shipping an OOM-producing compose file.
	if limit-heap < MinContainerOverheadMB {
		return MemoryPlan{}, fmt.Errorf("host RAM %d MB cannot satisfy both a %d MB heap and the %d MB JVM "+
			"off-heap reserve; upgrade the host", hostTotalMB, heap, MinContainerOverheadMB)
	}

	return MemoryPlan{
		HostTotalMB:      hostTotalMB,
		HeapMB:           heap,
		ContainerLimitMB: limit,
	}, nil
}

// WithSafeMemory returns a copy whose memory fields are derived from the host
// budget. Call this instead of hand-setting AllocatedMemoryMB.
func (c ServerConfig) WithSafeMemory(hostTotalMB int) (ServerConfig, error) {
	plan, err := PlanMemory(hostTotalMB)
	if err != nil {
		return c, err
	}
	n := c.Normalize()
	n.AllocatedMemoryMB = plan.HeapMB
	n.ContainerLimitMB = plan.ContainerLimitMB
	return n, nil
}

// ValidateForHost re-checks an existing plan against the host it will run on, so
// a config copied from a bigger machine cannot silently OOM a smaller one.
func (c ServerConfig) ValidateForHost(hostTotalMB int) error {
	plan, err := PlanMemory(hostTotalMB)
	if err != nil {
		return err
	}
	n := c.Normalize()
	if n.AllocatedMemoryMB > plan.HeapMB {
		return fmt.Errorf("config allocates %d MB of heap but this host (total %d MB) can safely provide only %d MB",
			n.AllocatedMemoryMB, hostTotalMB, plan.HeapMB)
	}
	if limit := n.EffectiveContainerLimitMB(); limit > plan.ContainerLimitMB {
		return fmt.Errorf("config sets a %d MB container limit but this host (total %d MB) can safely provide "+
			"only %d MB", limit, hostTotalMB, plan.ContainerLimitMB)
	}
	return nil
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

var (
	versionPattern = regexp.MustCompile(`^(?i:latest|\d+\.\d+(?:\.\d+)?(?:[-+][0-9A-Za-z.\-]+)?)$`)
	namePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.\-()]*$`)
	slugStripper   = regexp.MustCompile(`[^a-z0-9_.\-]+`)
	slugDashes     = regexp.MustCompile(`-{2,}`)
)

func validateName(name string) error {
	if name == "" {
		return fmt.Errorf("server name must not be empty")
	}
	if len(name) > 64 {
		return fmt.Errorf("server name %q is %d bytes long, the limit is 64", name, len(name))
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid server name %q: start with a letter or digit and use only letters, digits, "+
			"spaces and _ . - ( )", name)
	}
	return nil
}

func validatePort(label string, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid %s %d: must be between 1 and 65535", label, port)
	}
	return nil
}

func validateMirrorURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid mirror URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid mirror URL %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("invalid mirror URL %q: missing host", raw)
	}
	return nil
}

// filepathExt returns the lower-cased extension including the dot. It is a tiny
// stand-in for path/filepath.Ext so core stays free of OS-specific semantics.
func filepathExt(p string) string {
	i := strings.LastIndexByte(p, '.')
	j := strings.LastIndexAny(p, `/\`)
	if i <= j || i == -1 {
		return ""
	}
	return strings.ToLower(p[i:])
}

// SanitizeContainerName turns an arbitrary display name into a string docker
// accepts as a container name: [a-zA-Z0-9][a-zA-Z0-9_.-]*, max 63 chars.
func SanitizeContainerName(name string) string {
	slug := strings.ToLower(strings.TrimSpace(name))
	slug = strings.ReplaceAll(slug, " ", "-")
	slug = slugStripper.ReplaceAllString(slug, "-")
	slug = slugDashes.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-_. ")

	const prefix = "mcbox-"
	if slug == "" {
		slug = "server"
	}
	if maxBody := 63 - len(prefix); len(slug) > maxBody {
		slug = strings.Trim(slug[:maxBody], "-_. ")
	}
	return prefix + slug
}
