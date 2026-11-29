package core

// This file turns a container exit code plus the tail of latest.log (and/or a
// crash-report text) into a ranked list of human-readable diagnoses. It is pure
// domain logic (CLAUDE.md §3): standard library only, no Docker, no TUI, no
// network, so every rule below stays unit-testable on any OS and any machine.
//
// Design notes:
//
//   - The log is scanned exactly once, line by line, without splitting the input
//     into a []string. Regexps only ever run against the handful of lines that
//     already matched a cheap substring test, so a multi-megabyte log stays
//     cheap to diagnose.
//   - Ordering is deterministic (severity rank, then code), so two identical
//     inputs always produce the identical list in the dashboard.
//   - Evidence keeps the ORIGINAL (trimmed) log line, capped per diagnosis and
//     truncated per line, because the TUI prints it verbatim.

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Severity expresses how urgent a diagnosis is, so the dashboard can colour and
// order the list without knowing any individual rule.
type Severity string

const (
	// SeverityCritical marks a problem that keeps the server from starting or
	// that has already killed it.
	SeverityCritical Severity = "critical"
	// SeverityWarning marks a degraded-but-startable problem the operator should
	// fix soon, for example a plugin the loader disabled.
	SeverityWarning Severity = "warning"
	// SeverityInfo marks an observation that needs no action.
	SeverityInfo Severity = "info"
)

// Severity ranks, used for deterministic ordering. A lower rank is more urgent.
const (
	rankCritical = 0
	rankWarning  = 1
	rankInfo     = 2
	rankUnknown  = 3
)

// Rank is the sort weight of the severity: 0 for critical, 1 for warning, 2 for
// info and 3 for an unrecognised value. A lower rank is more urgent.
func (s Severity) Rank() int {
	switch s {
	case SeverityCritical:
		return rankCritical
	case SeverityWarning:
		return rankWarning
	case SeverityInfo:
		return rankInfo
	default:
		return rankUnknown
	}
}

// DiagnosisCode is the stable, machine-readable identifier of a diagnosis rule.
// Callers switch on it, never on Title text, so wording can be improved without
// breaking automation.
type DiagnosisCode string

const (
	// CodeOutOfMemory is the container OOM kill, the JVM heap/metaspace/native
	// thread exhaustion, or both.
	CodeOutOfMemory DiagnosisCode = "oom"
	// CodeJavaVersionMismatch is a class file compiled for a newer JDK than the
	// one running the server.
	CodeJavaVersionMismatch DiagnosisCode = "java_version_mismatch"
	// CodePortConflict is a listen port that is already bound by something else.
	CodePortConflict DiagnosisCode = "port_conflict"
	// CodeMissingDependency is a plugin/mod whose mandatory dependency is not
	// installed.
	CodeMissingDependency DiagnosisCode = "missing_dependency"
	// CodeNetworkFailure is a registry pull or outbound network failure.
	CodeNetworkFailure DiagnosisCode = "network_failure"
	// CodeUnknown is the fallback: the container failed for a reason none of the
	// rules above recognise, or exited cleanly with nothing to report.
	CodeUnknown DiagnosisCode = "unknown"
)

// ExitCodeSIGKILL is the container exit code for "killed by signal 9"
// (128 + 9). Docker reports it when the cgroup OOM killer, not the JVM, ended
// the process, which makes it the strongest out-of-memory signal available.
const ExitCodeSIGKILL = 137

// Limits that keep a diagnosis renderable in a terminal.
const (
	// maxEvidence is the hard cap on Evidence entries per diagnosis.
	maxEvidence = 5
	// maxEvidenceBytes is the length cap for one evidence line (cut on a rune
	// boundary and marked with "...").
	maxEvidenceBytes = 300
	// maxEvidenceCandidates bounds how many matching lines the scanner buffers
	// per category before the cap is applied, so a pathological log cannot make
	// the parser allocate without bound.
	maxEvidenceCandidates = 64
	// dependencyListLookahead is how many lines after a "missing mandatory
	// dependencies:" header are searched for the dependency entries.
	dependencyListLookahead = 16
)

// Diagnosis is one actionable explanation of why the server is unhealthy.
//
// Every diagnosis is self-contained: the dashboard prints Title, Cause and
// ActionableFix without looking anything else up, and Evidence lets the
// operator confirm that the parser is not guessing.
type Diagnosis struct {
	// Code is the stable identifier of the rule that fired.
	Code DiagnosisCode
	// Severity is the urgency bucket used for ordering and colouring.
	Severity Severity
	// Title is the one-line headline, e.g. "Container killed by the OOM killer".
	Title string
	// Cause explains WHY it happened, in plain language.
	Cause string
	// ActionableFix tells the operator WHAT to do next, concretely: file names,
	// environment variables and commands, never "check the logs".
	ActionableFix string
	// Evidence holds the log lines (or exit-code signals) that triggered the
	// diagnosis, in log order, deduplicated and capped at maxEvidence entries.
	Evidence []string
	// MissingPlugins carries the extracted plugin/mod names for
	// CodeMissingDependency: deduplicated and sorted. It is an empty (never nil)
	// slice for that code and nil for every other code.
	MissingPlugins []string
}

// CrashInput is everything the caller can supply to Diagnose. Every field is
// optional: an OOM kill can be diagnosed from the exit code alone, and every
// other rule needs only the log tail.
type CrashInput struct {
	// ExitCode is the container exit code as reported by `docker inspect`
	// (.State.ExitCode). 0 is a clean exit; 137 is SIGKILL (see
	// ExitCodeSIGKILL).
	ExitCode int
	// Logs is the captured log text: latest.log, the `docker logs` output and/or
	// the text of ./data/crash-reports/*.txt. Matching is case-insensitive while
	// Evidence preserves the original casing.
	Logs string
}

// Diagnose turns a crash context into a prioritized list of diagnoses.
//
// An empty input (clean exit, no logs) yields an empty slice. Every other input
// yields at least one diagnosis: a log with several independent problems yields
// one entry per problem, sorted by severity (critical first) and then by code,
// so repeated calls always return byte-identical output. When nothing matched
// and the container did not exit cleanly the single entry is CodeUnknown at
// critical severity; when nothing matched and the exit was clean the single
// entry is CodeUnknown at info severity, which callers can filter out by
// severity.
func Diagnose(in CrashInput) []Diagnosis {
	s := scanLogs(in.Logs)

	// Exit code 137 is a standalone OOM signal (the JVM was killed before it
	// could print anything), and a caught OutOfMemoryError can still end in a
	// clean exit 0, so both sources are honoured.
	oomTriggered := in.ExitCode == ExitCodeSIGKILL || s.hasOOM

	var out []Diagnosis
	if oomTriggered {
		out = append(out, buildOOMDiagnosis(in, s))
	}
	if s.hasJavaMismatch {
		out = append(out, buildJavaDiagnosis(s))
	}
	if s.hasPortConflict {
		out = append(out, buildPortDiagnosis(s))
	}
	if s.hasMissingDependency {
		out = append(out, buildMissingDependencyDiagnosis(s))
	}
	if s.hasNetwork {
		out = append(out, buildNetworkDiagnosis(s))
	}

	if len(out) == 0 {
		if in.ExitCode == 0 && s.lines == 0 {
			return nil
		}
		out = append(out, buildUnknownDiagnosis(in, s.lines))
	}

	sortDiagnoses(out)
	return out
}

// DiagnoseLogs is the convenience wrapper for callers that only have log text;
// it is exactly Diagnose(CrashInput{Logs: logs}).
func DiagnoseLogs(logs string) []Diagnosis { return Diagnose(CrashInput{Logs: logs}) }

// -----------------------------------------------------------------------------
// log scanning
// -----------------------------------------------------------------------------

// logScan is the single-pass result of walking a log: each category records
// which rules fired plus the first few matching lines, kept as evidence.
type logScan struct {
	lines int // total non-blank lines examined, reported by the info diagnosis

	hasOOM       bool
	heapSpace    bool
	metaspace    bool
	nativeThread bool
	oomLines     []string

	hasJavaMismatch        bool
	requiredClassFileMajor int // from "class file version 65.0"
	runningClassFileMajor  int // from "only recognizes class file versions up to 61.0"
	javaLines              []string

	hasPortConflict bool
	port            int // 0 when the log never names one
	portLines       []string

	hasMissingDependency bool
	missingPluginRaw     []string
	dependencyLines      []string

	hasNetwork   bool
	rateLimited  bool
	networkLines []string
}

// scanLogs walks the log exactly once, without materialising a []string of all
// lines: that keeps a 5 MB log cheap in both allocations and time.
func scanLogs(logs string) logScan {
	var s logScan
	// dependencyList counts down the lines after a "missing mandatory
	// dependencies:" header, during which a bare `Plugin: 'WorldEdit'` line is a
	// dependency entry rather than noise.
	dependencyList := 0
	for start := 0; start < len(logs); {
		end := strings.IndexByte(logs[start:], '\n')
		var raw string
		if end < 0 {
			raw = logs[start:]
			start = len(logs)
		} else {
			raw = logs[start : start+end]
			start += end + 1
		}
		s.scanLine(raw, &dependencyList)
	}
	return s
}

// scanLine classifies one log line and updates the scan state.
func (s *logScan) scanLine(raw string, dependencyList *int) {
	line := strings.TrimSpace(raw)
	if line == "" {
		// Blank lines never consume the dependency-list lookahead: inline
		// entries are usually tab-prefixed, but pretty-printed logs may separate
		// the header from its entries with a blank line.
		return
	}
	s.lines++
	lower := strings.ToLower(line)

	// --- Out of memory -------------------------------------------------------
	// Both the JVM exception and the kernel's own OOM message are signals.
	if strings.Contains(lower, "outofmemoryerror") ||
		strings.Contains(lower, "out of memory: killed process") ||
		strings.Contains(lower, "oom-kill") {
		s.hasOOM = true
		addCandidate(&s.oomLines, line)
		if strings.Contains(lower, "heap space") ||
			strings.Contains(lower, "gc overhead limit exceeded") {
			s.heapSpace = true
		}
		if strings.Contains(lower, "metaspace") {
			s.metaspace = true
		}
		if strings.Contains(lower, "native thread") {
			s.nativeThread = true
		}
	}

	// --- Java version mismatch ----------------------------------------------
	if strings.Contains(lower, "unsupportedclassversionerror") ||
		strings.Contains(lower, "more recent version of the java runtime") ||
		strings.Contains(lower, "class file version") {
		s.hasJavaMismatch = true
		addCandidate(&s.javaLines, line)
		if s.requiredClassFileMajor == 0 {
			if m := classFileVersionRe.FindStringSubmatch(line); m != nil {
				s.requiredClassFileMajor = atoiOrZero(m[1])
			}
		}
		if s.runningClassFileMajor == 0 {
			if m := recognizedClassFileRe.FindStringSubmatch(line); m != nil {
				s.runningClassFileMajor = atoiOrZero(m[1])
			}
		}
	}

	// --- Port conflict ------------------------------------------------------
	if strings.Contains(lower, "bind") || strings.Contains(lower, "already in use") {
		if isPortConflictLine(lower) {
			s.hasPortConflict = true
			addCandidate(&s.portLines, line)
			if s.port == 0 {
				s.port = extractPort(line)
			}
		}
	}

	// --- Missing plugin/mod dependency --------------------------------------
	if isMissingDependencyLine(lower) {
		s.hasMissingDependency = true
		addCandidate(&s.dependencyLines, line)
		s.missingPluginRaw = append(s.missingPluginRaw, extractPluginNames(line)...)
		if strings.Contains(lower, "missing or unsupported mandatory dependenc") ||
			strings.Contains(lower, "missing mandatory dependenc") {
			*dependencyList = dependencyListLookahead
		}
	}
	if *dependencyList > 0 {
		if names := extractDependencyListEntry(line); len(names) > 0 {
			s.hasMissingDependency = true
			addCandidate(&s.dependencyLines, line)
			s.missingPluginRaw = append(s.missingPluginRaw, names...)
		}
		*dependencyList--
	}

	// --- Network / image pull failure ---------------------------------------
	if isNetworkFailureLine(lower) {
		s.hasNetwork = true
		addCandidate(&s.networkLines, line)
		if strings.Contains(lower, "toomanyrequests") ||
			strings.Contains(lower, "too many requests") ||
			strings.Contains(lower, "pull rate limit") {
			s.rateLimited = true
		}
	}
}

// addCandidate buffers a matched line for later evidence selection without ever
// letting a pathological log grow the slice without bound.
func addCandidate(dst *[]string, line string) {
	if len(*dst) < maxEvidenceCandidates {
		*dst = append(*dst, line)
	}
}

// atoiOrZero parses a decimal group captured by a regexp, yielding 0 on failure.
func atoiOrZero(digits string) int {
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// -----------------------------------------------------------------------------
// out of memory
// -----------------------------------------------------------------------------

// oomVariant distinguishes the ways out-of-memory shows up, because each one has
// a different, non-interchangeable fix.
type oomVariant int

const (
	oomVariantNone oomVariant = iota
	oomVariantContainer
	oomVariantGeneric
	oomVariantHeap
	oomVariantMetaspace
	oomVariantNativeThread
)

// oomVariant picks the variant to report. When several are present the most
// specific wins (native thread > metaspace > heap > generic > bare exit code),
// because the specific fix is the one that actually helps.
func (s logScan) oomVariant(exitCode int) oomVariant {
	switch {
	case s.nativeThread:
		return oomVariantNativeThread
	case s.metaspace:
		return oomVariantMetaspace
	case s.heapSpace:
		return oomVariantHeap
	case s.hasOOM:
		return oomVariantGeneric
	case exitCode == ExitCodeSIGKILL:
		return oomVariantContainer
	default:
		return oomVariantNone
	}
}

// buildOOMDiagnosis assembles the OOM diagnosis, explaining the SIGKILL exit
// code whenever the container reported 137.
func buildOOMDiagnosis(in CrashInput, s logScan) Diagnosis {
	title, cause, fix := oomExplanation(s.oomVariant(in.ExitCode))

	evidence := make([]string, 0, maxEvidence)
	if in.ExitCode == ExitCodeSIGKILL {
		// The exit code is what proves the kernel (not the JVM) ended the
		// process, even when a Java-side OutOfMemoryError is also in the log.
		cause += " The container exit code 137 is 128 + 9 (SIGKILL): the process was killed, not exited, and on " +
			"a container host the killer is in practice the cgroup OOM killer."
		evidence = append(evidence, "container exit code 137 = 128 + 9 (SIGKILL): the container was killed, "+
			"typically by the cgroup OOM killer")
	}
	evidence = appendEvidence(evidence, s.oomLines)

	return Diagnosis{
		Code:          CodeOutOfMemory,
		Severity:      SeverityCritical,
		Title:         title,
		Cause:         cause,
		ActionableFix: fix,
		Evidence:      evidence,
	}
}

// oomExplanation returns the wording for one OOM variant. Every variant's fix
// names both the memory-raising step (host memory / MEMORY / mem_limit) and the
// footprint-shrinking step (view-distance and simulation-distance), because
// raising a limit alone only delays the same crash.
func oomExplanation(variant oomVariant) (title, cause, fix string) {
	switch variant {
	case oomVariantHeap:
		title = "JVM heap exhausted (OutOfMemoryError: Java heap space)"
		cause = "the Java heap (-Xms/-Xmx, set by the itzg image's MEMORY variable) is smaller than the live " +
			"working set of the world plus its plugins, so the collector could not free a single object and the " +
			"JVM gave up."
		fix = "raise the JVM heap by setting a larger MEMORY in docker-compose.yml (for example MEMORY=\"4096M\") " +
			"and raise host memory to back it - add RAM to the box or move to a larger one, because MEMORY can " +
			"never exceed what the host has; then lower view-distance to 6-8 and simulation-distance to 4-6 in " +
			"server.properties so the working set shrinks instead of only the heap growing."

	case oomVariantMetaspace:
		title = "JVM Metaspace exhausted (OutOfMemoryError: Metaspace)"
		cause = "Metaspace holds class metadata and lives OUTSIDE the Java heap, so this is an off-heap " +
			"exhaustion: the plugins/classes loaded exceed the space the container allows, or a plugin leaks " +
			"class loaders across reloads."
		fix = "this is not a heap problem, so raising MEMORY alone will not fix it: raise the container memory " +
			"cap (mem_limit and memswap_limit in docker-compose.yml) and raise host memory to back that cap; cap " +
			"Metaspace explicitly with -XX:MaxMetaspaceSize=512m in JVM_OPTS so a leak fails loudly instead of " +
			"eating the container, and remove or update recently added plugins (the usual class-loader leak); " +
			"also lower view-distance to 6-8 and simulation-distance to 4-6 to reduce the overall footprint."

	case oomVariantNativeThread:
		title = "JVM could not create a native thread (OutOfMemoryError: unable to create native thread)"
		cause = "the JVM asked the kernel for another thread and was refused: either the container's pids/threads " +
			"limit was reached or the memory for the new thread stack (~1 MB per thread) was unavailable, so the " +
			"allocation failed at the OS level rather than inside the Java heap."
		fix = "raise the process/thread limits: raise ulimit -u (max user processes) and ulimit -n (open files) " +
			"for the user running the docker daemon, set the container's pids_limit in docker-compose.yml (or " +
			"`docker run --pids-limit`) so the JVM is not thread-capped, and raise the container memory together " +
			"with host memory so the thread stacks fit; a plugin that spawns a thread per connection is the usual " +
			"culprit. Also lower view-distance to 6-8 and simulation-distance to 4-6 to shrink the thread and " +
			"memory demand."

	case oomVariantContainer:
		title = "Container killed by the OOM killer (exit code 137)"
		cause = "exit code 137 is 128 + 9 (SIGKILL): the process did not exit, the kernel killed it. On a " +
			"container host that is almost always the cgroup OOM killer firing because the container reached its " +
			"mem_limit while the JVM was still growing its off-heap memory (metaspace, code cache, thread stacks, " +
			"Netty direct buffers) on top of the heap."
		fix = "confirm with `docker inspect --format '{{.State.OOMKilled}}' <container>` (true means the OOM " +
			"killer fired), then do both halves: lower view-distance to 6-8 and simulation-distance to 4-6 in " +
			"server.properties (and drop unused plugins) to shrink the working set, AND raise host memory - add " +
			"RAM to the box or move to a larger host - because a mem_limit can never be larger than the host " +
			"memory backing it. Keep mem_limit at MEMORY + 384M so the JVM keeps its off-heap headroom."

	default: // oomVariantGeneric
		title = "JVM ran out of memory (OutOfMemoryError)"
		cause = "the JVM reported an OutOfMemoryError without naming a memory pool, so any of the three budgets " +
			"can be the culprit: the Java heap (MEMORY), the container cap (mem_limit) or native/thread memory."
		fix = "raise both budgets together in docker-compose.yml - MEMORY (the JVM heap) and mem_limit (the " +
			"container cap, kept above MEMORY) - and raise host memory to back the new figures by adding RAM to " +
			"the box or moving to a larger one; then lower view-distance to 6-8 and simulation-distance to 4-6 in " +
			"server.properties so the world needs less memory in the first place."
	}
	return title, cause, fix
}

// -----------------------------------------------------------------------------
// Java version mismatch
// -----------------------------------------------------------------------------

// javaVersionForClassFile maps a class-file major version onto the Java release
// that introduced it: 52 -> Java 8, 53 -> 9, ... 65 -> 21, 66 -> 22, 67 -> 23.
// It returns 0 for versions outside that window.
func javaVersionForClassFile(major int) int {
	const (
		firstKnownMajor = 52 // Java 8
		lastKnownMajor  = 67 // Java 23
		majorOffset     = 44 // 52 - 44 = 8
	)
	if major < firstKnownMajor || major > lastKnownMajor {
		return 0
	}
	return major - majorOffset
}

// buildJavaDiagnosis assembles the class-file version mismatch diagnosis.
func buildJavaDiagnosis(s logScan) Diagnosis {
	required := javaVersionForClassFile(s.requiredClassFileMajor)
	running := javaVersionForClassFile(s.runningClassFileMajor)

	title := "Java version mismatch: a class was compiled for a newer JDK"
	if required > 0 {
		title = fmt.Sprintf("Java version mismatch: class file version %d.0 needs Java %d",
			s.requiredClassFileMajor, required)
	}

	cause := "a jar in /data/plugins (or /data/mods) - or the server jar itself - was compiled for a newer " +
		"Java release than the JDK inside the container, so the JVM refuses to load it with " +
		"UnsupportedClassVersionError."
	switch {
	case required > 0 && running > 0:
		cause += fmt.Sprintf(" This log needs Java %d (class file version %d.0) while the running JVM is Java "+
			"%d (it only recognizes class file versions up to %d.0).", required, s.requiredClassFileMajor,
			running, s.runningClassFileMajor)
	case required > 0:
		cause += fmt.Sprintf(" It needs Java %d (class file version %d.0).", required, s.requiredClassFileMajor)
	}

	// The itzg image selects its JDK by image tag (and JAVA_VERSION); Java 21 is
	// the safe starting point when the log never prints the class-file version.
	target := required
	if target == 0 {
		target = 21
	}
	fix := fmt.Sprintf("pin the image tag to a JDK that is new enough for this class file: replace %s with "+
		"itzg/minecraft-server:java%d (the -java%d image tag), or set JAVA_VERSION=%d in the compose environment, "+
		"then redeploy; pinning the image tag also stops the next `docker compose pull` from drifting back to an "+
		"older JDK.", MinecraftImage, target, target, target)
	if required == 0 {
		fix += " The log did not print the class-file version, so Java 21 is only the starting point: if the " +
			"error persists, use the version named by the next UnsupportedClassVersionError."
	}
	if required > 21 {
		fix += fmt.Sprintf(" If the itzg image has no -java%d tag yet, set JAVA_VERSION=%d so the image "+
			"downloads the matching JDK itself.", required, required)
	}

	return Diagnosis{
		Code:          CodeJavaVersionMismatch,
		Severity:      SeverityCritical,
		Title:         title,
		Cause:         cause,
		ActionableFix: fix,
		Evidence:      appendEvidence(make([]string, 0, maxEvidence), s.javaLines),
	}
}

// -----------------------------------------------------------------------------
// port conflict
// -----------------------------------------------------------------------------

// buildPortDiagnosis assembles the bind-conflict diagnosis, naming the port when
// the log states it.
func buildPortDiagnosis(s logScan) Diagnosis {
	title := "Port conflict: the server cannot bind its listen port"
	cause := "another process is already listening on the port the server wants - a leftover mcbox container, a " +
		"second Minecraft server, or a proxy - so the JVM aborts during startup instead of starting."
	fix := "find and stop the other listener (`ss -lntp` / `netstat -lntp`, and `docker ps` for a leftover " +
		"container), or publish Minecraft on a different host port with a mapping such as `ports: - " +
		"\"25566:25565\"` and open that port in the firewall; if an earlier mcbox deployment is still running, " +
		"stop that container first."

	if s.port > 0 {
		title = fmt.Sprintf("Port conflict: host port %d is already in use", s.port)
		fix = fmt.Sprintf("find the process holding port %d (`ss -lntp | grep :%d`, and `docker ps "+
			"--format '{{.Names}} {{.Ports}}'` for a leftover container), stop it, or publish Minecraft on a "+
			"different host port (`ports: - \"25566:25565\"`) and open that port in the firewall; if an earlier "+
			"mcbox deployment on port %d is still running, stop that container first.", s.port, s.port, s.port)
	}

	return Diagnosis{
		Code:          CodePortConflict,
		Severity:      SeverityCritical,
		Title:         title,
		Cause:         cause,
		ActionableFix: fix,
		Evidence:      appendEvidence(make([]string, 0, maxEvidence), s.portLines),
	}
}

// -----------------------------------------------------------------------------
// missing plugin/mod dependency
// -----------------------------------------------------------------------------

// buildMissingDependencyDiagnosis assembles the missing-dependency diagnosis and
// attaches the extracted, deduplicated, sorted dependency names.
func buildMissingDependencyDiagnosis(s logScan) Diagnosis {
	names := s.missingPluginNames()

	title := "Missing plugin/mod dependency"
	fix := "install the missing dependency into ./data/plugins (or ./data/mods) and restart the server, then " +
		"verify its version matches this server build; alternatively remove the dependent jar, or edit its " +
		"plugin.yml / mods.toml so it no longer requires an absent dependency."
	if len(names) > 0 {
		title = fmt.Sprintf("Missing plugin/mod dependency: %s", strings.Join(names, ", "))
		fix = fmt.Sprintf("install %s into ./data/plugins (or ./data/mods) and restart the server, then verify its "+
			"version matches this server build; alternatively remove the dependent jar, or edit its plugin.yml / "+
			"mods.toml so it no longer requires an absent dependency.", strings.Join(names, ", "))
	}

	return Diagnosis{
		Code:     CodeMissingDependency,
		Severity: SeverityWarning,
		Title:    title,
		Cause: "a plugin or mod declares a mandatory dependency that is not installed, so the loader refuses to " +
			"enable it: Paper/Bukkit disables the dependent plugin (the server keeps running but that plugin's " +
			"features are gone), while Forge/NeoForge aborts the boot entirely for a missing mandatory mod.",
		ActionableFix:  fix,
		Evidence:       appendEvidence(make([]string, 0, maxEvidence), s.dependencyLines),
		MissingPlugins: names,
	}
}

// missingPluginNames deduplicates the collected raw names case-insensitively,
// keeping the first spelling seen, and returns the result sorted.
func (s logScan) missingPluginNames() []string {
	seen := make(map[string]struct{}, len(s.missingPluginRaw))
	names := make([]string, 0, len(s.missingPluginRaw))
	for _, raw := range s.missingPluginRaw {
		name := sanitizePluginName(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// -----------------------------------------------------------------------------
// network / image pull failure
// -----------------------------------------------------------------------------

// buildNetworkDiagnosis assembles the registry/network diagnosis and calls out
// Docker Hub's pull rate limit when the log names it.
func buildNetworkDiagnosis(s logScan) Diagnosis {
	title := "Image pull or network failure"
	cause := "the container could not reach the Docker registry or a download host: DNS resolution failed, the " +
		"TLS connection timed out, or the registry refused the pull, so the container never started."
	fix := "check outbound DNS and HTTPS from the host, then configure a Docker registry mirror (acceleration " +
		"source): add {\"registry-mirrors\": [\"https://docker.mirrors.ustc.edu.cn\", " +
		"\"https://hub-mirror.c.163.com\"]} to /etc/docker/daemon.json, run `systemctl restart docker`, and retry " +
		"`docker compose pull`; on a host in mainland China a mirror is normally required because Docker Hub is " +
		"throttled or unreachable."
	if s.rateLimited {
		fix += " The log contains toomanyrequests, which is Docker Hub's pull rate limit: authenticate with " +
			"`docker login` (a free account raises the per-IP limit) or pull through the mirror above instead of " +
			"retrying anonymously."
	}

	return Diagnosis{
		Code:          CodeNetworkFailure,
		Severity:      SeverityCritical,
		Title:         title,
		Cause:         cause,
		ActionableFix: fix,
		Evidence:      appendEvidence(make([]string, 0, maxEvidence), s.networkLines),
	}
}

// -----------------------------------------------------------------------------
// image pull failure (the wizard's pre-start path)
// -----------------------------------------------------------------------------

// PullFailureOptions parameterises DiagnosePullFailure.
type PullFailureOptions struct {
	// Image is the reference that was being pulled, for example
	// "itzg/minecraft-server:latest". Empty means MinecraftImage.
	Image string
	// CNMirror reports whether mcbox was already configured to use a
	// mainland-China registry prefix. It changes the advice: when the mirror is
	// already on and the pull still times out, telling the operator to "configure
	// a mirror" is useless — the thing to try is a different prefix, or direct.
	CNMirror bool
}

// DiagnosePullFailure explains a failed `docker pull` / `docker compose pull`.
//
// It differs from Diagnose in three ways, all of which matter before the first
// deploy:
//
//  1. It never returns the "no known signature" fallback as an *unknown* code: a
//     pull that failed is a network or reference problem, and the operator needs
//     a next step, not a shrug.
//  2. For network failures it returns a bilingual (English + 简体中文) remediation
//     block. The daemon's own message is a bare `i/o timeout` or `TLS handshake
//     timeout`; that text is accurate and completely unactionable, and the person
//     seeing it is very often on a Chinese cloud host where Docker Hub is simply
//     unreachable and the answer is a registry mirror.
//  3. The advice is aware of whether CN mode is already on, because "configure a
//     mirror" is wrong advice for a host that already has one.
//
// The returned guide is empty when the failure is not network related (a bad tag,
// for instance), because pasting mirror instructions over "manifest unknown" would
// send the operator down the wrong path.
func DiagnosePullFailure(err error, opts PullFailureOptions) ([]Diagnosis, string) {
	if err == nil {
		// Nothing failed. Returning a diagnosis here would be inventing a problem,
		// and the caller that asked clearly has a bug.
		return nil, ""
	}

	image := strings.TrimSpace(opts.Image)
	if image == "" {
		image = MinecraftImage
	}

	diagnoses := Diagnose(CrashInput{Logs: err.Error()})

	// Ensure there is always exactly one actionable diagnosis. A pull failure
	// before the container exists has no exit code and usually one line of text,
	// so the rule engine can legitimately find nothing.
	if len(diagnoses) == 0 {
		diagnoses = []Diagnosis{{
			Code:     CodeUnknown,
			Severity: SeverityCritical,
			Title:    "Could not pull the server image",
			Cause:    "the image could not be downloaded, so no container was created.",
			ActionableFix: "check that the image reference is correct and that this host can reach its registry; " +
				"run `mcbox doctor` for a full preflight",
		}}
	}

	network := false
	for _, d := range diagnoses {
		if d.Code == CodeNetworkFailure {
			network = true
			break
		}
	}
	if !network {
		return diagnoses, ""
	}

	guide := MirrorAccelerationGuide(image, opts.CNMirror)
	// Attach the same guidance to the structured diagnosis so a caller that only
	// renders Diagnosis.ActionableFix (the doctor panel) still gets the full text.
	for i := range diagnoses {
		if diagnoses[i].Code == CodeNetworkFailure {
			diagnoses[i].ActionableFix = guide
		}
	}
	return diagnoses, guide
}

// MirrorAccelerationGuide returns the bilingual remediation block for a network
// failure while pulling a container image.
//
// It is exported so the installer-facing code and the doctor can reuse the exact
// same wording: two slightly different mirror instructions in one product is how
// an operator ends up unsure which one is current.
func MirrorAccelerationGuide(image string, cnMirror bool) string {
	if strings.TrimSpace(image) == "" {
		image = MinecraftImage
	}

	var b strings.Builder
	b.WriteString("镜像加速 / Mirror acceleration\n")

	if cnMirror {
		b.WriteString("\n原因 / Cause:\n")
		b.WriteString("  已启用国内镜像加速，但当前镜像前缀仍不可达。\n")
		b.WriteString("  CN mirror acceleration is on, but the configured registry prefix is unreachable.\n")
		b.WriteString("\n解决办法 / What to do:\n")
		b.WriteString("  1) 换一个镜像前缀重试 / Try a different registry prefix:\n")
		b.WriteString("       mcbox wizard --cn            # default prefix: " + DefaultCNImagePrefix + "\n")
		b.WriteString("       # or point CNImagePrefix at your VPC-internal mirror\n")
		b.WriteString("  2) 先直连 Docker Hub 验证镜像本身可用 / Verify the image against Docker Hub:\n")
		b.WriteString("       mcbox wizard --no-cn\n")
		b.WriteString("  3) 手工确认该镜像存在于所选镜像源 / Confirm the image exists on that mirror:\n")
		b.WriteString("       docker pull " + DefaultCNImagePrefix + "/" + image + "\n")
		return b.String()
	}

	b.WriteString("\n原因 / Cause:\n")
	b.WriteString("  宿主机无法通过 HTTPS 访问容器镜像仓库（Docker Hub）：连接超时、TLS 握手失败或 DNS 解析失败。\n")
	b.WriteString("  The host cannot reach the container registry over HTTPS: connection timeout,\n")
	b.WriteString("  TLS handshake failure or DNS resolution failure.\n")
	b.WriteString("\n解决办法 / What to do:\n")
	b.WriteString("  1) 配置 Docker 镜像加速器后重试 / Configure a registry mirror, then retry:\n")
	b.WriteString("       sudo mkdir -p /etc/docker\n")
	b.WriteString("       sudo tee /etc/docker/daemon.json >/dev/null <<'EOF'\n")
	b.WriteString("       { \"registry-mirrors\": [\"https://" + DefaultCNImagePrefix + "\"] }\n")
	b.WriteString("       EOF\n")
	b.WriteString("       sudo systemctl restart docker\n")
	b.WriteString("  2) 或者让 mcbox 直接使用国内镜像前缀 / Or let mcbox use a CN prefix for you:\n")
	b.WriteString("       mcbox wizard --cn\n")
	b.WriteString("  3) 确认镜像可拉取 / Confirm the image is pullable:\n")
	b.WriteString("       docker pull " + DefaultCNImagePrefix + "/" + image + "\n")
	return b.String()
}

// -----------------------------------------------------------------------------
// unknown
// -----------------------------------------------------------------------------

// buildUnknownDiagnosis is the fallback when no rule matched. A non-zero exit is
// a down server and therefore critical; a clean exit is informational only,
// because the caller may simply have passed a healthy log.
func buildUnknownDiagnosis(in CrashInput, scannedLines int) Diagnosis {
	if in.ExitCode == 0 {
		return Diagnosis{
			Code:     CodeUnknown,
			Severity: SeverityInfo,
			Title:    "No known crash signature in the supplied logs",
			Cause: "the container exited cleanly (exit code 0) and none of mcbox's signatures - OOM kill, Java " +
				"version mismatch, port conflict, missing dependency or network failure - appears in the supplied " +
				"log text.",
			ActionableFix: "nothing to fix from this input alone; if the server is misbehaving at runtime, pass a " +
				"longer log tail (`docker compose logs --tail=500`) or the text of the newest file in " +
				"/data/crash-reports/.",
			Evidence: []string{fmt.Sprintf("scanned %d log lines, container exit code 0 (clean)", scannedLines)},
		}
	}
	return Diagnosis{
		Code:     CodeUnknown,
		Severity: SeverityCritical,
		Title:    fmt.Sprintf("Container exited with code %d and no known crash signature", in.ExitCode),
		Cause: "mcbox matched none of its known signatures - OOM kill, Java version mismatch, port conflict, " +
			"missing dependency or network failure - in the log text it was given, and the exit code is not 0, " +
			"so the container failed for a reason that is not visible in this input.",
		ActionableFix: "capture more of the failure with `docker compose logs --tail=500` and read " +
			"/data/crash-reports/*.txt (the FIRST exception in the file is the root cause, later ones are " +
			"consequences); if the exit was deliberate (a stop, an upgrade, an image change), no fix is needed.",
		Evidence: []string{fmt.Sprintf("container exit code %d (0 would mean a clean exit)", in.ExitCode)},
	}
}

// -----------------------------------------------------------------------------
// detection patterns and helpers
// -----------------------------------------------------------------------------

var (
	// classFileVersionRe extracts the class-file major version a jar needs:
	// "class file version 65.0" -> 65.
	classFileVersionRe = regexp.MustCompile(`(?i)class file version\s+(\d{1,3})(?:\.\d+)?`)
	// recognizedClassFileRe extracts the highest class-file version the running
	// JVM understands, which yields the Java release the container currently has.
	recognizedClassFileRe = regexp.MustCompile(`(?i)only recognizes class file versions up to\s+(\d{1,3})`)

	// Port patterns, tried in order. Every one anchors on a real socket phrase or
	// address so a bare ":12" (a log timestamp) can never be read as a port.
	bindPortRe     = regexp.MustCompile(`(?i)failed to bind to port\s+(\d{1,5})|bind to port\s+(\d{1,5})`)
	bindAddrPortRe = regexp.MustCompile(`(?i)(?:\[[0-9A-Fa-f:.]*\]|\d{1,3}(?:\.\d{1,3}){3}):(\d{1,5}):\s*bind\b`)
	listenPortRe   = regexp.MustCompile(`(?i)\blisten\s+(?:tcp|udp)\d?\s+\S*?:(\d{1,5})\b`)
	ipv4PortRe     = regexp.MustCompile(`(?i)\d{1,3}(?:\.\d{1,3}){3}:(\d{1,5})\b`)
	spacedPortRe   = regexp.MustCompile(`(?i)\bport\s+(\d{1,5})\b`)

	// Plugin/mod name patterns. The first capture is always a candidate name.
	pluginQuotedRe   = regexp.MustCompile(`(?i)\bplugins?\s+'([^']{1,64})'`)
	couldNotLoadRe   = regexp.MustCompile(`(?i)\bcould not load\s+'([^']{1,64})'`)
	requiresPluginRe = regexp.MustCompile(`(?i)\brequires\s+plugins?\s+'?([A-Za-z0-9_.\-]{1,64})'?`)
	// missingDependencyTargetRe captures the dependency named AFTER a "missing a
	// dependency" phrase, which is the jar the operator actually has to install.
	missingDependencyTargetRe = regexp.MustCompile(
		`(?i)missing\s+an?\s+dependenc(?:y|ies)\s*:?\s+'?([A-Za-z0-9_.\-]{1,64})'?`)
	// dependencyEntryRe matches one entry of a "missing mandatory dependencies"
	// block: "Plugin: 'WorldEdit'", "Mod ID: 'patchouli'", "Plugin: WorldEdit".
	dependencyEntryRe = regexp.MustCompile(`(?i)\b(?:plugins?|mod(?:\s*id)?)\s*:\s*'?([A-Za-z0-9_.\-]{1,64})'?`)
	// bracketListRe matches Bukkit's list form: "[Vault, ProtocolLib]".
	bracketListRe = regexp.MustCompile(`(?i)(?:dependenc(?:y|ies)|plugins?)\s*:\s*\[([^\]]{1,300})\]`)
	// pluginNameRe validates an extracted name: Bukkit plugin names and jar
	// basenames are alphanumerics plus _ . - only.
	pluginNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,63}$`)
)

// networkFailureNeedles are the lowercase substrings that mean "the pull or the
// download never got through". They are deliberately specific to connection
// setup: a generic "error response from daemon" also matches port conflicts, and
// a player disconnect ("connection reset by peer") is not a registry problem.
var networkFailureNeedles = []string{
	"pull access denied",
	"manifest unknown",
	"no matching manifest",
	"tls handshake timeout",
	"dial tcp",
	"no such host",
	"connection refused",
	"i/o timeout",
	"temporary failure in name resolution",
	"context deadline exceeded",
	"failed to resolve reference",
	"toomanyrequests",
	"too many requests",
}

// pluginNameStopwords are lowercase words that a "requires plugin X" style
// sentence can capture but that are never plugin names.
var pluginNameStopwords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "to": {}, "be": {}, "is": {}, "are": {}, "and": {},
	"or": {}, "of": {}, "for": {}, "in": {}, "on": {}, "it": {}, "this": {}, "that": {},
	"which": {}, "was": {}, "will": {}, "must": {}, "should": {},
}

// isPortConflictLine reports whether an already-lowercased line describes a
// failed bind because the port is taken.
func isPortConflictLine(lower string) bool {
	switch {
	case strings.Contains(lower, "failed to bind to port"):
		return true
	case strings.Contains(lower, "address already in use"):
		return true
	case strings.Contains(lower, "java.net.bindexception"):
		return true
	case strings.Contains(lower, "port") && strings.Contains(lower, "already in use"):
		return true
	}
	// "[::]:25565: bind" / "0.0.0.0:25565: bind" style kernel and docker-proxy
	// messages.
	return bindAddrPortRe.MatchString(lower)
}

// extractPort pulls the first plausible TCP/UDP port out of a conflicting line.
// 0 means the line never names one.
func extractPort(line string) int {
	for _, re := range []*regexp.Regexp{bindPortRe, bindAddrPortRe, listenPortRe, ipv4PortRe, spacedPortRe} {
		for _, m := range re.FindAllStringSubmatch(line, -1) {
			for _, group := range m[1:] {
				if port := atoiOrZero(group); port >= 1 && port <= 65535 {
					return port
				}
			}
		}
	}
	return 0
}

// isMissingDependencyLine reports whether an already-lowercased line announces a
// missing mandatory dependency.
func isMissingDependencyLine(lower string) bool {
	switch {
	case strings.Contains(lower, "unknowndependencyexception"):
		return true
	case strings.Contains(lower, "missing or unsupported mandatory dependenc"):
		return true
	case strings.Contains(lower, "missing mandatory dependenc"):
		return true
	case strings.Contains(lower, "missing dependency"):
		return true
	case strings.Contains(lower, "missing a dependency"):
		return true
	case strings.Contains(lower, "requires plugin"):
		return true
	case strings.Contains(lower, "plugin") && strings.Contains(lower, "is required"):
		return true
	}
	return false
}

// extractPluginNames pulls every dependency name a single log line mentions.
//
// The "plugin X is missing a dependency" phrasing needs special care: X is the
// victim, not the missing dependency, so reporting X would send the operator
// after the wrong jar. Only an explicitly named dependency (after the phrase) is
// extracted, and when the line names none the result is empty - the honest
// answer, which keeps the diagnosis generic instead of wrong.
func extractPluginNames(line string) []string {
	lower := strings.ToLower(line)
	if strings.Contains(lower, "missing a dependency") || strings.Contains(lower, "missing an dependency") {
		var names []string
		for _, m := range missingDependencyTargetRe.FindAllStringSubmatch(line, -1) {
			names = append(names, m[1])
		}
		return names
	}

	var names []string
	for _, re := range []*regexp.Regexp{pluginQuotedRe, couldNotLoadRe, requiresPluginRe, dependencyEntryRe} {
		for _, m := range re.FindAllStringSubmatch(line, -1) {
			names = append(names, m[1])
		}
	}
	// Bukkit's list form, e.g. "Unknown/missing dependency plugins: [Vault]".
	for _, m := range bracketListRe.FindAllStringSubmatch(line, -1) {
		for _, part := range strings.Split(m[1], ",") {
			names = append(names, strings.Trim(strings.TrimSpace(part), `'"`))
		}
	}
	return names
}

// extractDependencyListEntry pulls the name out of one `Plugin: 'X'` /
// `Mod ID: 'X'` line inside a mandatory-dependency block.
func extractDependencyListEntry(line string) []string {
	var names []string
	for _, m := range dependencyEntryRe.FindAllStringSubmatch(line, -1) {
		names = append(names, m[1])
	}
	return names
}

// sanitizePluginName normalises a captured name and rejects anything that is not
// a plausible plugin/mod name: path prefixes and ".jar" suffixes are stripped,
// stopwords and empties are dropped. Returning "" means "not a name".
func sanitizePluginName(raw string) string {
	name := strings.TrimSpace(raw)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = strings.TrimSpace(name[i+1:])
	}
	name = strings.TrimSuffix(name, ".jar")
	name = strings.TrimSpace(name)
	if !pluginNameRe.MatchString(name) {
		return ""
	}
	if _, stop := pluginNameStopwords[strings.ToLower(name)]; stop {
		return ""
	}
	return name
}

// isNetworkFailureLine reports whether an already-lowercased line is a registry
// or outbound-network failure.
func isNetworkFailureLine(lower string) bool {
	for _, needle := range networkFailureNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// result helpers
// -----------------------------------------------------------------------------

// appendEvidence copies candidate lines into dst, keeping the original (trimmed)
// text, dropping blanks and duplicates, truncating each line and stopping at
// maxEvidence entries.
func appendEvidence(dst, candidates []string) []string {
	for _, candidate := range candidates {
		if len(dst) >= maxEvidence {
			break
		}
		line := truncateEvidence(strings.TrimSpace(candidate))
		if line == "" || containsString(dst, line) {
			continue
		}
		dst = append(dst, line)
	}
	return dst
}

// containsString reports whether list already holds want.
func containsString(list []string, want string) bool {
	for _, got := range list {
		if got == want {
			return true
		}
	}
	return false
}

// truncateEvidence cuts a line to maxEvidenceBytes on a rune boundary and marks
// the cut, so one pathological log line cannot blow up the TUI.
func truncateEvidence(line string) string {
	if len(line) <= maxEvidenceBytes {
		return line
	}
	cut := maxEvidenceBytes - len("...")
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

// sortDiagnoses orders by severity rank and then by code - exactly and only
// those two keys - so identical inputs always produce identical output.
func sortDiagnoses(list []Diagnosis) {
	sort.SliceStable(list, func(i, j int) bool {
		ri, rj := list[i].Severity.Rank(), list[j].Severity.Rank()
		if ri != rj {
			return ri < rj
		}
		return list[i].Code < list[j].Code
	})
}
