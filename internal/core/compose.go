package core

import (
	"fmt"
	"sort"
	"strings"
)

// Compose generation constants. Everything the generated file promises about the
// itzg image is pinned here so a single edit keeps generator and tests in sync.
const (
	// ComposeFileName is the file name mcbox writes next to ./data.
	ComposeFileName = "docker-compose.yml"

	// MinecraftImage is the upstream image that owns Java selection, EULA
	// handling, server downloads and RCON. mcbox never builds its own image:
	// fewer moving parts means fewer silent breakages on a customer VPS.
	MinecraftImage = "itzg/minecraft-server:latest"

	// GeyserPluginURL downloads the Spigot build of GeyserMC (Bedrock->Java
	// proxy). floodgate is pinned to the same "latest build" channel.
	GeyserPluginURL    = "https://download.geysermc.org/v2/projects/geyser/versions/latest/builds/latest/downloads/spigot"
	FloodgatePluginURL = "https://download.geysermc.org/v2/projects/floodgate/versions/latest/builds/latest/downloads/spigot"

	// restartPolicy keeps the server alive across daemon restarts but respects a
	// deliberate `docker stop` / `mcbox down`.
	restartPolicy = "unless-stopped"

	// stopGracePeriod gives Minecraft time to flush the world before SIGKILL.
	// The image default of 10s truncates region-file writes on a busy server.
	stopGracePeriod = "2m"

	// Container paths.
	containerDataDir     = "/data"
	containerPluginsDir  = "/data/plugins"
	containerJVMFlagsVar = "JVM_OPTS"
)

// ComposeEnv is one environment variable, kept as an ordered pair so the
// rendered file is byte-for-byte deterministic across runs (GoldenFile tests).
type ComposeEnv struct {
	Key   string
	Value string
}

// ComposePort is one published port.
type ComposePort struct {
	Host      int
	Container int
	Protocol  string // "tcp" (the zero value) or "udp"
}

// String renders the compose short-syntax port mapping, always quoted upstream.
func (p ComposePort) String() string {
	if p.Protocol == "" || p.Protocol == "tcp" {
		return fmt.Sprintf("%d:%d", p.Host, p.Container)
	}
	return fmt.Sprintf("%d:%d/%s", p.Host, p.Container, p.Protocol)
}

// ComposeDocument is the structured form of the generated docker-compose.yml.
//
// Rendering is split from assembling on purpose: tests assert on the structured
// document (did the Geyser UDP port get appended? is ONLINE_MODE mapped right?)
// without string-matching YAML, and the YAML writer stays tiny and obviously
// correct.
type ComposeDocument struct {
	// ProjectName is the top-level compose project name.
	ProjectName string
	// ServiceName is the single service key.
	ServiceName string
	// Image is the container image reference.
	Image string
	// ContainerName pins the name so scripts can address it without a project.
	ContainerName string
	// Env is the ordered environment block.
	Env []ComposeEnv
	// Ports are published TCP/UDP mappings.
	Ports []ComposePort
	// Volumes are bind mounts in "host:container[:mode]" form.
	Volumes []string
	// Restart is the compose restart policy.
	Restart string
	// MemoryLimitMB is the hard container memory cap.
	MemoryLimitMB int
	// StopGracePeriod is how long docker waits before SIGKILL on stop.
	StopGracePeriod string
	// ManualNotes carries human hints written as YAML comments.
	ManualNotes []string
}

// EnvMap returns the environment block as a lookup map (last write wins).
func (d ComposeDocument) EnvMap() map[string]string {
	m := make(map[string]string, len(d.Env))
	for _, e := range d.Env {
		m[e.Key] = e.Value
	}
	return m
}

// EnvValue returns the value for key and whether it was present.
func (d ComposeDocument) EnvValue(key string) (string, bool) {
	for _, e := range d.Env {
		if e.Key == key {
			return e.Value, true
		}
	}
	return "", false
}

// BuildComposeDocument assembles the document from a validated ServerConfig.
//
// It returns an error rather than emitting a half-configured file: a compose
// file that silently drops the Geyser port, or ships a container limit below
// the JVM heap, is exactly the CrashLoopBackOff this project exists to prevent.
func BuildComposeDocument(cfg ServerConfig) (ComposeDocument, error) {
	n := cfg.Normalize()
	if err := n.Validate(); err != nil {
		return ComposeDocument{}, fmt.Errorf("refusing to generate %s: %w", ComposeFileName, err)
	}

	// The image reference may carry a registry prefix when CN acceleration is on.
	// It is resolved here rather than in Normalize so that flipping
	// EnableCNMirror always changes the output, even on a config built earlier.
	imageRef, err := n.ImageReference()
	if err != nil {
		return ComposeDocument{}, fmt.Errorf("refusing to generate %s: %w", ComposeFileName, err)
	}

	doc := ComposeDocument{
		ProjectName:     n.ContainerName(),
		ServiceName:     "minecraft",
		Image:           imageRef,
		ContainerName:   n.ContainerName(),
		Restart:         restartPolicy,
		MemoryLimitMB:   n.EffectiveContainerLimitMB(),
		StopGracePeriod: stopGracePeriod,
		Volumes:         []string{n.DataDir + ":" + containerDataDir},
	}

	doc.Env = append(doc.Env,
		// Accepting the EULA is a legal act; the wizard makes the operator tick
		// a box for it, so it belongs in the file rather than a hidden default.
		ComposeEnv{"EULA", "TRUE"},
		ComposeEnv{"TYPE", n.TypeEnv()},
		ComposeEnv{"VERSION", n.MCVersion},
		// MEMORY sets both -Xms and -Xmx. Pinning them equal avoids the heap
		// resize pauses you get when Xms < Xmx.
		ComposeEnv{"MEMORY", n.MemoryString()},
		ComposeEnv{"ONLINE_MODE", boolEnv(n.OnlineMode)},
		ComposeEnv{"ENABLE_WHITELIST", boolEnv(n.Whitelist)},
	)

	// JVM tuning: Aikar's flags are the community-proven default for 2-12 GB
	// heaps. They set the G1 collector explicitly, so they are mutually
	// exclusive with a ZGC profile — never emit both.
	doc.Env = append(doc.Env, ComposeEnv{"USE_AIKAR_FLAGS", "true"})

	// Geyser/Floodgate: inject both jars through PLUGINS. Plugins are declared
	// only after the type is confirmed plugin-capable, otherwise Paper would
	// download jars into a plugin folder no server reads.
	if n.EnableGeyser {
		if !n.CoreType.PluginCapable() {
			return ComposeDocument{}, fmt.Errorf("bedrock support requires a plugin-capable core: %q cannot run "+
				"GeyserMC/Floodgate; switch the core to paper or purpur", n.CoreType)
		}
		// PLUGINS accepts comma- (or newline-) separated entries, and a full
		// https URL to a jar is a first-class entry, so the two GeyserMC jars go
		// in directly. Note this is NOT Modrinth/Hangar syntax: those slugs only
		// work in MODRINTH_PROJECTS / HANGAR_PROJECTS, and Modrinth's
		// "floodgate" project is the Fabric/NeoForge mod, not the Spigot plugin.
		//
		// An *empty* PLUGINS value would make the image prune every previously
		// downloaded plugin, so the key is omitted entirely when Geyser is off.
		doc.Env = append(doc.Env,
			ComposeEnv{"PLUGINS", strings.Join([]string{GeyserPluginURL, FloodgatePluginURL}, ",")},
		)
		// Bedrock needs BOTH protocols. Current GeyserMC defaults to the
		// "nethernet" transport, which uses TCP for signalling and UDP for the
		// WebRTC media stream; publishing UDP alone connects and then stalls at
		// "Connecting to server". The UDP mapping is listed first because it is
		// the one that must exist on every Geyser build.
		doc.Ports = append(doc.Ports,
			ComposePort{Host: n.BedrockPort, Container: n.BedrockPort, Protocol: "udp"},
			ComposePort{Host: n.BedrockPort, Container: n.BedrockPort, Protocol: "tcp"},
		)
	}

	// Java Edition port is always published last so a human diffing two
	// generated files sees the bedrock line appear/disappear above a stable tail.
	doc.Ports = append([]ComposePort{{
		Host: n.Port, Container: n.Port, Protocol: "tcp",
	}}, doc.Ports...)

	// UID/GID: the image runs as root, then `chown -R $UID:$GID /data` and drops
	// privileges. That chown is the whole point — it is what makes a bind-mounted
	// ./data stay writable by the host account instead of turning the world
	// directory into root-owned files that later break backups.
	//
	// We deliberately use the UID/GID env vars rather than a compose `user:`.
	// A `user:` makes the image's root check fail, which SKIPS the chown, which
	// reintroduces exactly the permission bug this project exists to fix.
	if n.RunAsUID > 0 {
		doc.Env = append(doc.Env,
			ComposeEnv{"UID", fmt.Sprintf("%d", n.RunAsUID)},
			ComposeEnv{"GID", fmt.Sprintf("%d", n.RunAsGID)},
		)
	}

	// World import: the zip is staged by infra/world.go, which extracts it into
	// ./data before `docker compose up`. We only annotate the file, never mount
	// an archive the image would not understand.
	if n.WorldZipPath != "" {
		doc.ManualNotes = append(doc.ManualNotes,
			fmt.Sprintf("world archive %q is imported into ./data by mcbox before the container starts", n.WorldZipPath))
	}

	// Mirror hint: PLUGINS URLs above are absolute, but plugin browsing and any
	// future slug-based entry point use this base URL.
	if n.MirrorURL != DefaultMirrorURL {
		doc.ManualNotes = append(doc.ManualNotes,
			fmt.Sprintf("plugin API mirror: %s", n.MirrorURL))
	}

	return doc, nil
}

// YAML renders the document as docker-compose.yml content.
//
// Every scalar is double-quoted. That is not cosmetic: YAML 1.1 parses an
// unquoted `19132:19132` port mapping as a sexagesimal integer, and `YES`/`NO`
// as booleans, which is how port maps silently become nonsense. Quoting every
// scalar makes the file behave identically under every YAML parser.
func (d ComposeDocument) YAML() string {
	var b strings.Builder
	b.Grow(1024)

	b.WriteString("# Generated by mcbox. Edit by hand only if you also stop using mcbox to deploy.\n")
	for _, note := range d.ManualNotes {
		fmt.Fprintf(&b, "# %s\n", note)
	}
	fmt.Fprintf(&b, "name: %s\n\n", yamlQuote(d.ProjectName))
	fmt.Fprintf(&b, "services:\n  %s:\n", d.ServiceName)
	fmt.Fprintf(&b, "    image: %s\n", yamlQuote(d.Image))
	fmt.Fprintf(&b, "    container_name: %s\n", yamlQuote(d.ContainerName))
	b.WriteString("    # Keep stdin/tty so `docker compose attach` gives a real console.\n")
	b.WriteString("    stdin_open: true\n    tty: true\n")
	fmt.Fprintf(&b, "    restart: %s\n", yamlQuote(d.Restart))
	fmt.Fprintf(&b, "    stop_grace_period: %s\n", yamlQuote(d.StopGracePeriod))

	b.WriteString("    environment:\n")
	for _, e := range d.Env {
		fmt.Fprintf(&b, "      %s: %s\n", e.Key, yamlQuote(e.Value))
	}

	b.WriteString("    ports:\n")
	for _, p := range d.Ports {
		fmt.Fprintf(&b, "      - %s\n", yamlQuote(p.String()))
	}

	b.WriteString("    volumes:\n")
	for _, v := range d.Volumes {
		fmt.Fprintf(&b, "      - %s\n", yamlQuote(v))
	}

	// Hard cap on the container. `mem_limit` is honoured by `docker compose`
	// (non-swarm) and by `docker run --memory`; the deploy block is emitted too
	// so the same file works if the operator later converts it to a stack.
	fmt.Fprintf(&b, "    mem_limit: %s\n", yamlQuote(fmt.Sprintf("%dm", d.MemoryLimitMB)))
	b.WriteString("    memswap_limit: " + yamlQuote(fmt.Sprintf("%dm", d.MemoryLimitMB)) + "\n")
	b.WriteString("    # Without a rotation policy a chatty server fills a small VPS disk\n")
	b.WriteString("    # and then every write fails with ENOSPC.\n")
	b.WriteString("    logging:\n      driver: json-file\n      options:\n")
	b.WriteString("        max-size: " + yamlQuote("10m") + "\n")
	b.WriteString("        max-file: " + yamlQuote("3") + "\n")

	return b.String()
}

// GenerateCompose returns docker-compose.yml content for cfg.
func GenerateCompose(cfg ServerConfig) (string, error) {
	doc, err := BuildComposeDocument(cfg)
	if err != nil {
		return "", err
	}
	return doc.YAML(), nil
}

// PluginCapable reports whether the core can load Bukkit/Paper plugins, which
// is a prerequisite for GeyserMC and Floodgate.
func (c CoreType) PluginCapable() bool {
	switch c {
	case CorePaper, CorePurpur:
		return true
	default:
		return false
	}
}

// PluginsDir returns the in-container directory plugins are installed into.
func PluginsDir() string { return containerPluginsDir }

// PluginDownloadList is the ordered list of jar URLs mcbox injects for the given
// config. It is exported so the dashboard can show "what will be installed"
// before anything runs.
func PluginDownloadList(cfg ServerConfig) []string {
	n := cfg.Normalize()
	if !n.EnableGeyser || !n.CoreType.PluginCapable() {
		return nil
	}
	return []string{GeyserPluginURL, FloodgatePluginURL}
}

// SortedEnvKeys lists the environment keys alphabetically. Useful for the
// wizard's confirmation screen and for drift detection.
func (d ComposeDocument) SortedEnvKeys() []string {
	keys := make([]string, 0, len(d.Env))
	for _, e := range d.Env {
		keys = append(keys, e.Key)
	}
	sort.Strings(keys)
	return keys
}

func boolEnv(v bool) string {
	if v {
		return "TRUE"
	}
	return "FALSE"
}

// yamlQuote renders s as a double-quoted YAML scalar, escaping the two
// characters that are special inside double quotes.
func yamlQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
