package core

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// diagnoseCodes returns just the codes of a diagnosis list, in order, which is
// what ordering assertions care about.
func diagnoseCodes(list []Diagnosis) []DiagnosisCode {
	codes := make([]DiagnosisCode, 0, len(list))
	for _, d := range list {
		codes = append(codes, d.Code)
	}
	return codes
}

// findDiagnosis returns the diagnosis with the given code, or nil.
func findDiagnosis(list []Diagnosis, code DiagnosisCode) *Diagnosis {
	for i := range list {
		if list[i].Code == code {
			return &list[i]
		}
	}
	return nil
}

// assertWellFormed enforces the invariant the TUI relies on: no diagnosis is
// ever rendered with an empty headline, cause or fix, and no evidence entry is
// over-long or blank.
func assertWellFormed(t *testing.T, list []Diagnosis) {
	t.Helper()
	for _, d := range list {
		if strings.TrimSpace(d.Title) == "" {
			t.Errorf("%s: empty Title", d.Code)
		}
		if strings.TrimSpace(d.Cause) == "" {
			t.Errorf("%s: empty Cause", d.Code)
		}
		if strings.TrimSpace(d.ActionableFix) == "" {
			t.Errorf("%s: empty ActionableFix", d.Code)
		}
		if d.Severity == "" {
			t.Errorf("%s: empty Severity", d.Code)
		}
		if len(d.Evidence) > maxEvidence {
			t.Errorf("%s: %d evidence entries exceeds the cap %d", d.Code, len(d.Evidence), maxEvidence)
		}
		for _, ev := range d.Evidence {
			if strings.TrimSpace(ev) == "" {
				t.Errorf("%s: blank evidence entry", d.Code)
			}
			if len(ev) > maxEvidenceBytes {
				t.Errorf("%s: evidence entry is %d bytes, cap is %d", d.Code, len(ev), maxEvidenceBytes)
			}
		}
	}
}

// assertContainsAll checks that want substrings appear in got, case-insensitively
// so wording fixes cannot make the guardrail tests brittle.
func assertContainsAll(t *testing.T, label, got string, want []string) {
	t.Helper()
	lower := strings.ToLower(got)
	for _, sub := range want {
		if !strings.Contains(lower, strings.ToLower(sub)) {
			t.Errorf("%s does not mention %q\ngot: %s", label, sub, got)
		}
	}
}

// -----------------------------------------------------------------------------
// Empty and healthy inputs
// -----------------------------------------------------------------------------

// TestDiagnoseEmptyInput is the documented baseline: a clean exit with no logs is
// not a problem, so nothing is reported at all.
func TestDiagnoseEmptyInput(t *testing.T) {
	got := Diagnose(CrashInput{ExitCode: 0, Logs: ""})
	if len(got) != 0 {
		t.Fatalf("Diagnose(empty) = %d diagnoses (%v), want 0", len(got), diagnoseCodes(got))
	}

	// DiagnoseLogs must behave identically for the log-only path.
	if got := DiagnoseLogs(""); len(got) != 0 {
		t.Fatalf("DiagnoseLogs(\"\") = %d diagnoses, want 0", len(got))
	}
}

// TestDiagnoseCurrentLogNeverNil documents the "never nil for non-empty input"
// contract, and the clean-exit fallback's info severity.
func TestDiagnoseCleanExitWithQuietLog(t *testing.T) {
	logs := strings.Join([]string{
		"[12:00:00] [Server thread/INFO]: Starting minecraft server version 1.21.4",
		"[12:00:03] [Server thread/INFO]: Done (2.981s)! For help, type \"help\"",
		"[12:05:00] [Server thread/INFO]: Stopping server",
	}, "\n")

	got := Diagnose(CrashInput{ExitCode: 0, Logs: logs})
	if len(got) != 1 {
		t.Fatalf("got %d diagnoses (%v), want exactly 1", len(got), diagnoseCodes(got))
	}
	if got[0].Code != CodeUnknown || got[0].Severity != SeverityInfo {
		t.Errorf("got {code:%s severity:%s}, want {unknown info}", got[0].Code, got[0].Severity)
	}
	assertWellFormed(t, got)
}

// TestDiagnoseNonZeroExitUnknown makes sure a real failure with no recognisable
// signature is still surfaced, as critical, instead of being silently dropped.
func TestDiagnoseNonZeroExitUnknown(t *testing.T) {
	got := Diagnose(CrashInput{ExitCode: 1, Logs: "[12:00:00] [Server thread/ERROR]: Something odd happened"})
	if len(got) != 1 {
		t.Fatalf("got %d diagnoses (%v), want 1", len(got), diagnoseCodes(got))
	}
	if got[0].Code != CodeUnknown || got[0].Severity != SeverityCritical {
		t.Fatalf("got {code:%s severity:%s}, want {unknown critical}", got[0].Code, got[0].Severity)
	}
	assertWellFormed(t, got)
}

// -----------------------------------------------------------------------------
// Rule 1: out of memory
// -----------------------------------------------------------------------------

// TestDiagnoseOOMExitCode137 is the headline rule: exit code 137 alone, with no
// log at all, is a SIGKILL and therefore an OOM kill.
func TestDiagnoseOOMExitCode137(t *testing.T) {
	got := Diagnose(CrashInput{ExitCode: 137})
	if len(got) != 1 {
		t.Fatalf("got %d diagnoses (%v), want 1", len(got), diagnoseCodes(got))
	}
	d := got[0]
	if d.Code != CodeOutOfMemory || d.Severity != SeverityCritical {
		t.Fatalf("got {code:%s severity:%s}, want {oom critical}", d.Code, d.Severity)
	}
	assertWellFormed(t, got)

	// The cause must explain 137 = 128 + 9 (SIGKILL) / cgroup OOM killer, and
	// the fix must cover BOTH shrinking the world and raising host memory.
	assertContainsAll(t, "Cause", d.Cause, []string{"137", "128 + 9", "sigkill", "cgroup", "oom"})
	assertContainsAll(t, "ActionableFix", d.ActionableFix,
		[]string{"view-distance", "simulation-distance", "host memory"})

	// The exit code itself must be preserved as evidence.
	if len(d.Evidence) == 0 || !strings.Contains(strings.Join(d.Evidence, "\n"), "137") {
		t.Errorf("Evidence does not record the exit code: %q", d.Evidence)
	}
}

// TestDiagnoseOOMVariants covers every OutOfMemoryError flavour. Each variant
// has a genuinely different fix, so the assertions target the distinguishing
// advice rather than just "the rule fired".
func TestDiagnoseOOMVariants(t *testing.T) {
	tests := []struct {
		name     string
		logs     string
		wantFix  []string
		wantGone []string
	}{
		{
			name:     "heap space raises MEMORY",
			logs:     "java.lang.OutOfMemoryError: Java heap space\n\tat net.minecraft.server.MinecraftServer.tick",
			wantFix:  []string{"memory", "view-distance", "simulation-distance"},
			wantGone: []string{"MaxMetaspaceSize", "ulimit"},
		},
		{
			name:     "gc overhead limit is a heap problem",
			logs:     "java.lang.OutOfMemoryError: GC overhead limit exceeded",
			wantFix:  []string{"memory", "view-distance", "simulation-distance"},
			wantGone: []string{"MaxMetaspaceSize"},
		},
		{
			name:     "metaspace raises the container limit, not the heap",
			logs:     "java.lang.OutOfMemoryError: Metaspace",
			wantFix:  []string{"mem_limit", "MaxMetaspaceSize", "plugins", "host memory"},
			wantGone: []string{"ulimit -u"},
		},
		{
			name:     "native thread raises ulimit and pids_limit",
			logs:     "java.lang.OutOfMemoryError: unable to create native thread: possibly out of memory or process/resource limits reached",
			wantFix:  []string{"ulimit", "pids_limit", "host memory"},
			wantGone: []string{"MaxMetaspaceSize"},
		},
		{
			name:     "unqualified OOM raises both budgets",
			logs:     "java.lang.OutOfMemoryError",
			wantFix:  []string{"memory", "mem_limit", "view-distance", "simulation-distance"},
			wantGone: []string{"MaxMetaspaceSize", "ulimit"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Diagnose(CrashInput{ExitCode: 1, Logs: tc.logs})
			d := findDiagnosis(got, CodeOutOfMemory)
			if d == nil {
				t.Fatalf("no OOM diagnosis for %q; got %v", tc.logs, diagnoseCodes(got))
			}
			if d.Severity != SeverityCritical {
				t.Errorf("severity = %s, want critical", d.Severity)
			}
			assertWellFormed(t, got)
			assertContainsAll(t, "ActionableFix", d.ActionableFix, tc.wantFix)
			lower := strings.ToLower(d.ActionableFix)
			for _, gone := range tc.wantGone {
				if strings.Contains(lower, strings.ToLower(gone)) {
					t.Errorf("ActionableFix mentions %q, which belongs to another OOM variant: %s", gone,
						d.ActionableFix)
				}
			}
		})
	}
}

// TestDiagnoseOOMVariantsAreDistinct pins down that the three specific variants
// really produce three different fixes - the point of distinguishing them.
func TestDiagnoseOOMVariantsAreDistinct(t *testing.T) {
	fixes := map[string]string{}
	for _, variant := range []struct{ name, logs string }{
		{"heap", "java.lang.OutOfMemoryError: Java heap space"},
		{"metaspace", "java.lang.OutOfMemoryError: Metaspace"},
		{"native", "java.lang.OutOfMemoryError: unable to create native thread"},
	} {
		got := Diagnose(CrashInput{ExitCode: 1, Logs: variant.logs})
		d := findDiagnosis(got, CodeOutOfMemory)
		if d == nil {
			t.Fatalf("%s: no OOM diagnosis", variant.name)
		}
		if _, dup := fixes[d.ActionableFix]; dup {
			t.Errorf("%s: ActionableFix is identical to another variant, variants must differ", variant.name)
		}
		fixes[d.ActionableFix] = variant.name
	}
}

// TestDiagnoseOOMOnCleanExit makes sure a caught OutOfMemoryError is still
// diagnosed even though the container itself exited with code 0.
func TestDiagnoseOOMOnCleanExit(t *testing.T) {
	logs := "[12:00:00] [Server thread/ERROR]: Encountered an unexpected exception\n" +
		"java.lang.OutOfMemoryError: Java heap space\n" +
		"[12:00:01] [Server thread/INFO]: Stopping server"

	got := Diagnose(CrashInput{ExitCode: 0, Logs: logs})
	d := findDiagnosis(got, CodeOutOfMemory)
	if d == nil {
		t.Fatalf("OOM on a clean exit was not diagnosed; got %v", diagnoseCodes(got))
	}
	if d.Severity != SeverityCritical {
		t.Errorf("severity = %s, want critical", d.Severity)
	}
	assertWellFormed(t, got)
}

// TestDiagnoseMemoryWordIsNotOOM is the false-positive guard: the word "memory"
// appears in completely ordinary log lines and must never trigger CodeOutOfMemory.
func TestDiagnoseMemoryWordIsNotOOM(t *testing.T) {
	logs := strings.Join([]string{
		"[12:00:00] [Server thread/INFO]: Using Aikar's flags for memory management",
		"[12:00:00] [Server thread/INFO]: Total memory: 6144 MB; free memory: 5900 MB",
		"[12:00:01] [Server thread/INFO]: Max Memory: 6144MB Heap Memory: 2048MB",
		"[12:00:02] [Server thread/INFO]: Loaded 214 recipes, using 12 MB of memory",
		"[12:00:03] [Server thread/INFO]: Starting remote console server on memory-safe port",
		"[12:00:04] [Server thread/WARN]: Low memory warning threshold reached (informational only)",
		"[12:05:00] [Server thread/INFO]: Stopping server",
	}, "\n")

	got := DiagnoseLogs(logs)
	if d := findDiagnosis(got, CodeOutOfMemory); d != nil {
		t.Fatalf("plain text mentioning memory triggered a false OOM diagnosis: %+v", *d)
	}

	// Same guard, but with a failing container: the fallback must be CodeUnknown,
	// never CodeOutOfMemory.
	got = Diagnose(CrashInput{ExitCode: 1, Logs: logs})
	if d := findDiagnosis(got, CodeOutOfMemory); d != nil {
		t.Fatalf("memory wording plus exit 1 triggered a false OOM diagnosis: %+v", *d)
	}
	if len(got) != 1 || got[0].Code != CodeUnknown {
		t.Fatalf("got %v, want a single unknown diagnosis", diagnoseCodes(got))
	}
}

// TestDiagnoseMemoryTextButExit137 confirms the inverse: a memory-heavy log with
// no OOM signature plus exit 137 is still an OOM (the kill is real).
func TestDiagnoseMemoryTextButExit137(t *testing.T) {
	logs := "[12:00:00] [Server thread/INFO]: Total memory: 4096 MB"
	got := Diagnose(CrashInput{ExitCode: 137, Logs: logs})
	if findDiagnosis(got, CodeOutOfMemory) == nil {
		t.Fatalf("exit 137 with a benign log did not produce an OOM diagnosis: %v", diagnoseCodes(got))
	}
}

// -----------------------------------------------------------------------------
// Rule 2: Java version mismatch
// -----------------------------------------------------------------------------

// TestDiagnoseJavaVersionMismatch covers the three log phrasings and the
// class-file-version -> Java-release mapping, including the version extracted
// from the log.
func TestDiagnoseJavaVersionMismatch(t *testing.T) {
	tests := []struct {
		name        string
		logs        string
		wantVersion string // the Java release the fix must name
	}{
		{
			name: "UnsupportedClassVersionError with class file 65",
			logs: "java.lang.UnsupportedClassVersionError: com/example/Plugin has been compiled by a more " +
				"recent version of the Java Runtime (class file version 65.0), this version of the Java " +
				"Runtime only recognizes class file versions up to 61.0",
			wantVersion: "java21",
		},
		{
			name:        "class file version 61 needs Java 17",
			logs:        "java.lang.UnsupportedClassVersionError: x (class file version 61.0)",
			wantVersion: "java17",
		},
		{
			name:        "class file version 55 needs Java 11",
			logs:        "Class file version 55.0 is not supported",
			wantVersion: "java11",
		},
		{
			name: "more recent version phrasing only",
			logs: "Plugin X has been compiled by a more recent version of the Java Runtime " +
				"(class file version 66.0)",
			wantVersion: "java22",
		},
		{
			name:        "no version in the log falls back to Java 21",
			logs:        "java.lang.UnsupportedClassVersionError: com/example/Plugin",
			wantVersion: "java21",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Diagnose(CrashInput{ExitCode: 1, Logs: tc.logs})
			d := findDiagnosis(got, CodeJavaVersionMismatch)
			if d == nil {
				t.Fatalf("no java mismatch diagnosis; got %v", diagnoseCodes(got))
			}
			if d.Severity != SeverityCritical {
				t.Errorf("severity = %s, want critical", d.Severity)
			}
			assertWellFormed(t, got)
			// The fix must steer the operator at the itzg image's Java selection.
			assertContainsAll(t, "ActionableFix", d.ActionableFix,
				[]string{tc.wantVersion, "JAVA_VERSION", "tag"})
		})
	}
}

// TestJavaVersionForClassFile pins the full extraction table the task specifies.
func TestJavaVersionForClassFile(t *testing.T) {
	want := map[int]int{
		52: 8, 53: 9, 54: 10, 55: 11, 56: 12, 57: 13, 58: 14, 59: 15, 60: 16,
		61: 17, 62: 18, 63: 19, 64: 20, 65: 21, 66: 22, 67: 23,
	}
	for major, wantJava := range want {
		if got := javaVersionForClassFile(major); got != wantJava {
			t.Errorf("javaVersionForClassFile(%d) = %d, want %d", major, got, wantJava)
		}
	}
	// Outside the documented window there is no mapping, and 0 means "unknown".
	for _, major := range []int{0, 1, 51, 68, 99} {
		if got := javaVersionForClassFile(major); got != 0 {
			t.Errorf("javaVersionForClassFile(%d) = %d, want 0 (unknown)", major, got)
		}
	}
}

// TestDiagnoseJavaMismatchCarriesBothVersions checks the cause names both the
// required and the running Java release when the log states both.
func TestDiagnoseJavaMismatchCarriesBothVersions(t *testing.T) {
	logs := "java.lang.UnsupportedClassVersionError: X (class file version 65.0), this version of the Java " +
		"Runtime only recognizes class file versions up to 61.0"
	got := DiagnoseLogs(logs)
	d := findDiagnosis(got, CodeJavaVersionMismatch)
	if d == nil {
		t.Fatalf("no java mismatch diagnosis; got %v", diagnoseCodes(got))
	}
	assertContainsAll(t, "Cause", d.Cause, []string{"java 21", "java 17"})
}

// -----------------------------------------------------------------------------
// Rule 3: port conflict
// -----------------------------------------------------------------------------

// TestDiagnosePortConflict covers every phrasing, and that a named port is both
// extracted and quoted in the fix.
func TestDiagnosePortConflict(t *testing.T) {
	tests := []struct {
		name     string
		logs     string
		wantPort string // "" means the fix must be generic
	}{
		{
			name:     "bukkit failed to bind to port",
			logs:     "[12:00:00] [Server thread/ERROR]: **** FAILED TO BIND TO PORT!",
			wantPort: "",
		},
		{
			name:     "bind to port with a number",
			logs:     "java.lang.IllegalStateException: Failed to bind to port 25565",
			wantPort: "25565",
		},
		{
			name:     "java.net.BindException",
			logs:     "java.net.BindException: Address already in use",
			wantPort: "",
		},
		{
			name:     "ipv6 bind message",
			logs:     "[::]:25565: bind: address already in use",
			wantPort: "25565",
		},
		{
			name:     "lowercase port phrasing",
			logs:     "error: the tcp port 25566 is already in use by another service",
			wantPort: "25566",
		},
		{
			name:     "docker proxy listen message",
			logs:     "Error starting userland proxy: listen tcp4 0.0.0.0:25565: bind: address already in use",
			wantPort: "25565",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Diagnose(CrashInput{ExitCode: 1, Logs: tc.logs})
			d := findDiagnosis(got, CodePortConflict)
			if d == nil {
				t.Fatalf("no port conflict diagnosis; got %v", diagnoseCodes(got))
			}
			if d.Severity != SeverityCritical {
				t.Errorf("severity = %s, want critical", d.Severity)
			}
			assertWellFormed(t, got)
			if tc.wantPort != "" && !strings.Contains(d.ActionableFix, tc.wantPort) {
				t.Errorf("ActionableFix does not name port %s: %s", tc.wantPort, d.ActionableFix)
			}
			if tc.wantPort != "" && !strings.Contains(d.Title, tc.wantPort) {
				t.Errorf("Title does not name port %s: %s", tc.wantPort, d.Title)
			}
		})
	}
}

// TestExtractPortIgnoresTimestamps makes sure a log timestamp can never be
// mistaken for a conflicting port.
func TestExtractPortIgnoresTimestamps(t *testing.T) {
	lines := map[string]int{
		"[21:14:01] java.net.BindException: Address already in use": 0,
		"[::]:25565: bind: address already in use":                  25565,
		"Failed to bind to port 25565":                              25565,
		"listen tcp 0.0.0.0:19132: bind: address already in use":    19132,
		"port 70000 is already in use":                              0,
	}
	for line, want := range lines {
		if got := extractPort(line); got != want {
			t.Errorf("extractPort(%q) = %d, want %d", line, got, want)
		}
	}
}

// -----------------------------------------------------------------------------
// Rule 4: missing plugin/mod dependency
// -----------------------------------------------------------------------------

// TestDiagnoseMissingDependencyPhrasings asserts the EXACT extracted name slice
// for every documented phrasing.
func TestDiagnoseMissingDependencyPhrasings(t *testing.T) {
	tests := []struct {
		name string
		logs string
		want []string
	}{
		{
			name: "unknown dependency exception with is required",
			logs: "org.bukkit.plugin.UnknownDependencyException: Plugin 'ProtocolLib' is required",
			want: []string{"ProtocolLib"},
		},
		{
			name: "missing or unsupported mandatory dependencies block",
			logs: "Missing or unsupported mandatory dependencies:\n\tPlugin: 'WorldEdit'",
			want: []string{"WorldEdit"},
		},
		{
			name: "could not load",
			logs: "org.bukkit.plugin.UnknownDependencyException: Could not load 'Vault'",
			want: []string{"Vault"},
		},
		{
			// X is the plugin that is broken, NOT the dependency it needs: naming
			// X would send the operator after the wrong jar.
			name: "missing a dependency phrasing names the dependency",
			logs: "Plugin 'EssentialsX' is missing a dependency: 'Vault'",
			want: []string{"Vault"},
		},
		{
			// Without a named dependency the honest answer is "unknown", so the
			// diagnosis stays generic rather than blaming the wrong plugin.
			name: "missing a dependency without a named target",
			logs: "Plugin 'EssentialsX' is missing a dependency",
			want: []string{},
		},
		{
			name: "requires plugin phrasing",
			logs: "This plugin requires plugin ProtocolLib to work",
			want: []string{"ProtocolLib"},
		},
		{
			name: "multiple entries in a block are sorted",
			logs: "Missing or unsupported mandatory dependencies:\n\tPlugin: 'WorldEdit'\n\tPlugin: 'Vault'",
			want: []string{"Vault", "WorldEdit"},
		},
		{
			name: "duplicates are collapsed",
			logs: "Missing or unsupported mandatory dependencies:\n\tPlugin: 'Vault'\n" +
				"UnknownDependencyException: Plugin 'Vault' is required",
			want: []string{"Vault"},
		},
		{
			name: "bukkit list form",
			logs: "Unknown/missing dependency plugins: [Vault, ProtocolLib]",
			want: []string{"ProtocolLib", "Vault"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Diagnose(CrashInput{ExitCode: 1, Logs: tc.logs})
			d := findDiagnosis(got, CodeMissingDependency)
			if d == nil {
				t.Fatalf("no missing dependency diagnosis; got %v", diagnoseCodes(got))
			}
			assertWellFormed(t, got)
			if d.MissingPlugins == nil {
				t.Fatal("MissingPlugins is nil, want an empty non-nil slice or the names")
			}
			if !reflect.DeepEqual(d.MissingPlugins, tc.want) {
				t.Errorf("MissingPlugins = %q, want %q", d.MissingPlugins, tc.want)
			}
			if !sort.StringsAreSorted(d.MissingPlugins) {
				t.Errorf("MissingPlugins is not sorted: %q", d.MissingPlugins)
			}
			for _, name := range tc.want {
				if !strings.Contains(d.Title, name) {
					t.Errorf("Title does not name %q: %s", name, d.Title)
				}
				if !strings.Contains(d.ActionableFix, name) {
					t.Errorf("ActionableFix does not name %q: %s", name, d.ActionableFix)
				}
			}
		})
	}
}

// TestMissingPluginsNeverJunk is the extraction guard: names must never come
// back as empty strings, punctuation or stopwords.
func TestMissingPluginsNeverJunk(t *testing.T) {
	// A block whose entries are all unusable must still yield a valid, empty
	// slice rather than a pile of junk.
	logs := "Missing or unsupported mandatory dependencies:\n\tPlugin: ''\n\tPlugin: '(unknown)'"
	got := Diagnose(CrashInput{ExitCode: 1, Logs: logs})
	d := findDiagnosis(got, CodeMissingDependency)
	if d == nil {
		t.Fatalf("no missing dependency diagnosis; got %v", diagnoseCodes(got))
	}
	if d.MissingPlugins == nil {
		t.Error("MissingPlugins is nil, want an empty non-nil slice")
	}
	if len(d.MissingPlugins) != 0 {
		t.Errorf("MissingPlugins = %q, want no junk entries", d.MissingPlugins)
	}

	for _, raw := range []string{"", "  ", "(unknown)", "the", "path/to/MyPlugin.jar", "a mod", "x"} {
		name := sanitizePluginName(raw)
		if name != "" && !pluginNameRe.MatchString(name) {
			t.Errorf("sanitizePluginName(%q) returned an unusable name %q", raw, name)
		}
	}
	if got := sanitizePluginName("path/to/MyPlugin.jar"); got != "MyPlugin" {
		t.Errorf("sanitizePluginName(stripped path) = %q, want MyPlugin", got)
	}
	if got := sanitizePluginName("the"); got != "" {
		t.Errorf("sanitizePluginName(stopword) = %q, want \"\"", got)
	}
}

// -----------------------------------------------------------------------------
// Rule 5: network / image pull failure
// -----------------------------------------------------------------------------

// TestDiagnoseNetworkFailure covers every documented phrasing, and requires the
// fix to point at a registry mirror.
func TestDiagnoseNetworkFailure(t *testing.T) {
	logs := []string{
		"Error response from daemon: pull access denied for itzg/minecraft-server",
		"Error response from daemon: manifest unknown",
		"net/http: TLS handshake timeout",
		"dial tcp 1.2.3.4:443: connect: connection refused",
		"dial tcp: lookup registry-1.docker.io: no such host",
		"net/http: request canceled (Client.Timeout exceeded while awaiting headers): i/o timeout",
		"Temporary failure in name resolution",
		"context deadline exceeded",
	}
	for _, log := range logs {
		t.Run(log, func(t *testing.T) {
			got := Diagnose(CrashInput{ExitCode: 1, Logs: log})
			d := findDiagnosis(got, CodeNetworkFailure)
			if d == nil {
				t.Fatalf("no network diagnosis for %q; got %v", log, diagnoseCodes(got))
			}
			assertWellFormed(t, got)
			assertContainsAll(t, "ActionableFix", d.ActionableFix,
				[]string{"registry-mirrors", "/etc/docker/daemon.json", "retry"})
		})
	}
}

// TestDiagnoseDockerHubRateLimit makes sure the pull rate limit is called out
// specifically when the log says toomanyrequests.
func TestDiagnoseDockerHubRateLimit(t *testing.T) {
	logs := "Error response from daemon: toomanyrequests: You have reached your pull rate limit."
	got := Diagnose(CrashInput{ExitCode: 1, Logs: logs})
	d := findDiagnosis(got, CodeNetworkFailure)
	if d == nil {
		t.Fatalf("no network diagnosis; got %v", diagnoseCodes(got))
	}
	assertContainsAll(t, "ActionableFix", d.ActionableFix, []string{"rate limit", "registry-mirrors"})
}

// -----------------------------------------------------------------------------
// Multiple problems, ordering and determinism
// -----------------------------------------------------------------------------

// multiProblemLog contains one instance of every rule at once.
func multiProblemLog() string {
	return strings.Join([]string{
		"[12:00:00] [Server thread/INFO]: Loading properties",
		"[12:00:01] [Server thread/ERROR]: **** FAILED TO BIND TO PORT!",
		"java.net.BindException: Address already in use: bind",
		"[12:00:02] [Server thread/WARN]: Plugin 'EssentialsX' is missing a dependency: 'Vault'",
		"[12:00:03] [Server thread/ERROR]: net/http: TLS handshake timeout while contacting the registry",
		"java.lang.OutOfMemoryError: Java heap space",
		"java.lang.UnsupportedClassVersionError: X (class file version 65.0)",
	}, "\n")
}

// TestDiagnoseMultipleProblems checks that independent problems are all reported
// and sorted critical-first.
func TestDiagnoseMultipleProblems(t *testing.T) {
	got := Diagnose(CrashInput{ExitCode: 137, Logs: multiProblemLog()})
	if len(got) != 5 {
		t.Fatalf("got %d diagnoses (%v), want 5", len(got), diagnoseCodes(got))
	}
	assertWellFormed(t, got)

	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1].Severity.Rank(), got[i].Severity.Rank()
		if prev > cur {
			t.Fatalf("diagnoses are not sorted by severity: %v", diagnoseCodes(got))
		}
		if prev == cur && got[i-1].Code > got[i].Code {
			t.Fatalf("equal severities are not sorted by code: %v", diagnoseCodes(got))
		}
	}

	want := []DiagnosisCode{
		CodeJavaVersionMismatch, // critical, alphabetical among critical
		CodeNetworkFailure,
		CodeOutOfMemory,
		CodePortConflict,
		CodeMissingDependency, // warning, so last
	}
	if !reflect.DeepEqual(diagnoseCodes(got), want) {
		t.Errorf("order = %v, want %v", diagnoseCodes(got), want)
	}
}

// TestDiagnoseIsDeterministic calls Diagnose repeatedly and requires identical
// results, including evidence slice contents.
func TestDiagnoseIsDeterministic(t *testing.T) {
	in := CrashInput{ExitCode: 137, Logs: multiProblemLog()}
	first := Diagnose(in)
	for i := 0; i < 5; i++ {
		again := Diagnose(in)
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("call %d differs from the first call:\nfirst: %+v\nagain: %+v", i+2, first, again)
		}
	}
}

// TestSeverityRank pins the ordering weights, since ordering depends on them.
func TestSeverityRank(t *testing.T) {
	if !(SeverityCritical.Rank() < SeverityWarning.Rank() &&
		SeverityWarning.Rank() < SeverityInfo.Rank()) {
		t.Fatalf("severities are not ranked critical < warning < info: %d %d %d",
			SeverityCritical.Rank(), SeverityWarning.Rank(), SeverityInfo.Rank())
	}
	if got := Severity("bogus").Rank(); got <= SeverityInfo.Rank() {
		t.Errorf("unknown severity rank = %d, want it to sort after info", got)
	}
}

// -----------------------------------------------------------------------------
// Evidence rules
// -----------------------------------------------------------------------------

// TestEvidenceIsCappedAndTrimmed checks the render contract: at most 5 entries,
// each trimmed, no duplicates, and every entry under the byte cap.
func TestEvidenceIsCappedAndTrimmed(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "   java.lang.OutOfMemoryError: Java heap space (attempt %d)   \n", i)
	}
	got := DiagnoseLogs(b.String())
	d := findDiagnosis(got, CodeOutOfMemory)
	if d == nil {
		t.Fatalf("no OOM diagnosis; got %v", diagnoseCodes(got))
	}
	if len(d.Evidence) != maxEvidence {
		t.Fatalf("Evidence has %d entries, want exactly the cap %d", len(d.Evidence), maxEvidence)
	}
	for _, ev := range d.Evidence {
		if ev != strings.TrimSpace(ev) {
			t.Errorf("evidence entry is not trimmed: %q", ev)
		}
	}
	// The original casing must survive even though matching is case-insensitive.
	if !strings.Contains(strings.Join(d.Evidence, "\n"), "OutOfMemoryError") {
		t.Errorf("evidence lost the original casing: %q", d.Evidence)
	}
}

// TestEvidenceTruncatesLongLines makes sure one giant log line cannot be handed
// to the TUI at full length, and that truncation respects rune boundaries.
func TestEvidenceTruncatesLongLines(t *testing.T) {
	exact := strings.Repeat("a", maxEvidenceBytes)
	if got := truncateEvidence(exact); got != exact {
		t.Errorf("truncateEvidence cut a line that exactly fits (%d bytes)", len(got))
	}

	long := strings.Repeat("界", 400) // 3 bytes per rune, far past the cap
	got := truncateEvidence(long)
	if len(got) > maxEvidenceBytes {
		t.Errorf("truncateEvidence = %d bytes, cap is %d", len(got), maxEvidenceBytes)
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("truncated evidence does not end with \"...\": %q", got)
	}
	if !strings.HasPrefix(long, strings.TrimSuffix(got, "...")) {
		t.Error("truncated evidence is not a prefix of the original")
	}

	// End to end: a single enormous OOM line must still be truncated in Evidence.
	logs := "java.lang.OutOfMemoryError: Java heap space " + strings.Repeat("x", 5000)
	d := findDiagnosis(DiagnoseLogs(logs), CodeOutOfMemory)
	if d == nil {
		t.Fatal("no OOM diagnosis for the long line")
	}
	if len(d.Evidence) == 0 || len(d.Evidence[0]) > maxEvidenceBytes {
		t.Errorf("Evidence[0] length = %d, want <= %d", len(d.Evidence[0]), maxEvidenceBytes)
	}
}

// TestEvidenceIsDeduplicated checks repeated identical lines are recorded once.
func TestEvidenceIsDeduplicated(t *testing.T) {
	logs := strings.Repeat("java.lang.OutOfMemoryError: Metaspace\n", 10)
	d := findDiagnosis(DiagnoseLogs(logs), CodeOutOfMemory)
	if d == nil {
		t.Fatal("no OOM diagnosis")
	}
	if len(d.Evidence) != 1 {
		t.Errorf("Evidence = %q, want the duplicate collapsed to one entry", d.Evidence)
	}
}

// -----------------------------------------------------------------------------
// Performance sanity
// -----------------------------------------------------------------------------

// TestDiagnoseLargeLogIsFast is a sanity check that a 5 MB log completes and is
// still diagnosed correctly. It asserts no timing threshold - CI machines vary -
// only that the work terminates and stays accurate.
func TestDiagnoseLargeLogIsFast(t *testing.T) {
	const targetBytes = 5 << 20 // 5 MiB

	var b strings.Builder
	b.Grow(targetBytes + 4096)

	// Mostly benign filler with a handful of real signals sprinkled in, which is
	// what a real server log looks like.
	benign := "[12:00:00] [Server thread/INFO]: Time elapsed: 25 ms, loaded chunk data\n"
	i := 0
	for b.Len() < targetBytes {
		switch i {
		case 20000:
			b.WriteString("java.lang.OutOfMemoryError: Java heap space\n")
		case 40000:
			b.WriteString("[::]:25565: bind: address already in use\n")
		case 60000:
			b.WriteString("Missing or unsupported mandatory dependencies:\n\tPlugin: 'WorldEdit'\n")
		default:
			b.WriteString(benign)
		}
		i++
	}
	logs := b.String()
	if len(logs) < targetBytes {
		t.Fatalf("synthetic log is only %d bytes, want at least %d", len(logs), targetBytes)
	}

	got := Diagnose(CrashInput{ExitCode: 137, Logs: logs})
	assertWellFormed(t, got)
	for _, code := range []DiagnosisCode{CodeOutOfMemory, CodePortConflict, CodeMissingDependency} {
		if findDiagnosis(got, code) == nil {
			t.Errorf("5 MB log: %s was not detected", code)
		}
	}
	if d := findDiagnosis(got, CodeMissingDependency); d != nil {
		if want := []string{"WorldEdit"}; !reflect.DeepEqual(d.MissingPlugins, want) {
			t.Errorf("5 MB log: MissingPlugins = %q, want %q", d.MissingPlugins, want)
		}
	}
	// And it must stay deterministic at this size too.
	if again := Diagnose(CrashInput{ExitCode: 137, Logs: logs}); !reflect.DeepEqual(got, again) {
		t.Error("5 MB log produced different results on a second call")
	}
}

// TestDiagnoseHandlesOddLineEndings checks CRLF input (a Windows-authored
// crash-report) is parsed the same way as LF input.
func TestDiagnoseHandlesOddLineEndings(t *testing.T) {
	logs := "java.lang.OutOfMemoryError: Metaspace\r\n[::]:25565: bind: address already in use\r\n"
	got := DiagnoseLogs(logs)
	if findDiagnosis(got, CodeOutOfMemory) == nil {
		t.Errorf("CRLF log: OOM not detected; got %v", diagnoseCodes(got))
	}
	if d := findDiagnosis(got, CodePortConflict); d == nil {
		t.Errorf("CRLF log: port conflict not detected; got %v", diagnoseCodes(got))
	} else if !strings.Contains(d.ActionableFix, "25565") {
		t.Errorf("CRLF log: port not extracted: %s", d.ActionableFix)
	}
	for _, d := range got {
		for _, ev := range d.Evidence {
			if strings.ContainsAny(ev, "\r\n") {
				t.Errorf("evidence entry still contains a line break: %q", ev)
			}
		}
	}
}

// TestDiagnoseLogsMatchesDiagnose pins that the convenience wrapper is exactly
// the ExitCode-0 form of Diagnose.
func TestDiagnoseLogsMatchesDiagnose(t *testing.T) {
	logs := multiProblemLog()
	if want, got := Diagnose(CrashInput{ExitCode: 0, Logs: logs}), DiagnoseLogs(logs); !reflect.DeepEqual(want, got) {
		t.Errorf("DiagnoseLogs() = %v, want Diagnose(CrashInput{Logs: logs}) = %v", got, want)
	}
}
