// Package infra implements the host, network, container and external API
// interactions that mcbox needs. It deliberately does not import any other
// package of this module, so it can be consumed from every layer without
// creating import cycles.
package infra

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultTotalMemoryMB is the total memory assumed when the host cannot be
	// inspected at all. It is intentionally in the range of a small VPS.
	defaultTotalMemoryMB = 4096

	// defaultAvailableMemoryMB is the available memory assumed when the host
	// cannot be inspected at all.
	defaultAvailableMemoryMB = 2048

	// maxPlausibleMemoryMB bounds the memory values accepted from an operating
	// system source. A value above it means the source is corrupted or is not
	// the source we expected, and answering with it would produce a dangerous
	// server memory allocation, so the parser reports an error instead.
	maxPlausibleMemoryMB = 1 << 25 // 32 TiB expressed in MiB

	// memInfoFilePath is the Linux kernel pseudo file that reports host memory.
	memInfoFilePath = "/proc/meminfo"

	// Command timeouts. The Windows WMI query normally answers in well under a
	// second; the PowerShell fallback needs a much larger budget because
	// instantiating the CIM provider can take several seconds on a cold start.
	wmicMemoryTimeout       = 5 * time.Second
	powershellMemoryTimeout = 20 * time.Second
	sysctlMemoryTimeout     = 5 * time.Second

	// kibibytesPerMiB is the divisor that converts the kB used by /proc/meminfo
	// into MiB.
	kibibytesPerMiB = 1024

	// bytesPerMiB is the divisor that converts bytes into MiB.
	bytesPerMiB = 1024 * 1024
)

// HostInfo describes the physical host resources available for a Minecraft
// server.
type HostInfo struct {
	TotalMemoryMB     int // total physical RAM, MiB
	AvailableMemoryMB int // currently available RAM, MiB
	CPUCores          int // logical cores
}

// ReadHostInfo detects total/available memory and CPU count of the host.
//
// The two memory figures come from the most accurate source the current
// platform offers: /proc/meminfo on Linux and the Win32_OperatingSystem
// counters on Windows. CPUCores always comes from runtime.NumCPU().
//
// Error contract, which the caller is expected to rely on:
//
//   - err == nil means every field was actually measured.
//   - err != nil means the returned HostInfo is still fully populated but at
//     least one memory figure is a conservative estimate, not a measurement.
//     The caller can and should continue with the returned values and merely
//     surface the error as a warning, because refusing to start a server just
//     because the platform is unknown would defeat the purpose of a
//     zero-config tool. TotalMemoryMB and AvailableMemoryMB are therefore never
//     zero, and AvailableMemoryMB is never larger than TotalMemoryMB.
//
// No cgo and no build tags are used; the platform decision is a runtime.GOOS
// switch, so a cross-compiled binary always contains every code path.
func ReadHostInfo() (HostInfo, error) {
	info := HostInfo{
		TotalMemoryMB:     defaultTotalMemoryMB,
		AvailableMemoryMB: defaultAvailableMemoryMB,
		CPUCores:          runtime.NumCPU(),
	}

	switch runtime.GOOS {
	case "linux":
		totalMB, availableMB, err := ReadMemInfoFromFile(memInfoFilePath)
		if err != nil {
			return info, fmt.Errorf("detecting host memory from %s: %w (falling back to a %d MiB estimate)", memInfoFilePath, err, defaultTotalMemoryMB)
		}
		totalMB, availableMB, err = normalizeMemory(totalMB, availableMB, memInfoFilePath)
		if err != nil {
			return info, fmt.Errorf("detecting host memory from %s: %w (falling back to a %d MiB estimate)", memInfoFilePath, err, defaultTotalMemoryMB)
		}
		info.TotalMemoryMB, info.AvailableMemoryMB = totalMB, availableMB
		return info, nil

	case "windows":
		totalMB, availableMB, err := readWindowsMemory()
		if err != nil {
			return info, fmt.Errorf("detecting Windows memory counters: %w (falling back to a %d MiB total / %d MiB available estimate, the deployment can still proceed)", err, defaultTotalMemoryMB, defaultAvailableMemoryMB)
		}
		info.TotalMemoryMB, info.AvailableMemoryMB = totalMB, availableMB
		return info, nil

	default:
		// darwin, the BSDs and anything else: total memory can be read through
		// sysctl where it exists, but there is no portable way to obtain the
		// available figure, so it is estimated from the total.
		totalMB, availableMB, err := readSysctlMemory()
		if err != nil {
			return info, fmt.Errorf("detecting host memory on %s: %w (falling back to a %d MiB total / %d MiB available estimate)", runtime.GOOS, err, defaultTotalMemoryMB, defaultAvailableMemoryMB)
		}
		info.TotalMemoryMB, info.AvailableMemoryMB = totalMB, availableMB
		return info, fmt.Errorf("available memory on %s is estimated as half of the total because no portable source exists: %w", runtime.GOOS, errMemoryEstimated)
	}
}

// errMemoryEstimated reports that the values handed back by ReadHostInfo are a
// conservative estimate instead of a measurement.
var errMemoryEstimated = errors.New("memory values are estimates, not measurements")

// ReadMemInfoFromFile parses a Linux-style /proc/meminfo file and returns the
// total and the currently available memory in MiB, rounded down.
//
// The parser is exported so that it can be pointed at a fixture on any platform,
// including Windows during development, and so that ReadHostInfo stays a thin
// wrapper around platform selection.
//
// MemAvailable is used when the kernel provides it. Kernels older than 3.14 do
// not, and there the traditional approximation MemFree+Buffers+Cached is used
// instead. Lines that are not about these fields are ignored so that the parser
// keeps working when the kernel grows new counters.
//
// An error is returned when the file cannot be read, when MemTotal is missing,
// when a relevant value is malformed, or when there is neither MemAvailable nor
// any of MemFree/Buffers/Cached to fall back on.
func ReadMemInfoFromFile(path string) (totalMB int, availableMB int, err error) {
	if strings.TrimSpace(path) == "" {
		return 0, 0, errors.New("reading meminfo: path is empty")
	}

	file, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("opening meminfo file %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("closing meminfo file %s: %w", path, closeErr)
		}
	}()

	var (
		totalKB     int64
		freeKB      int64
		availableKB int64
		buffersKB   int64
		cachedKB    int64
		sawTotal    bool
		sawAvail    bool
		sawFallback bool
		lineNumber  int
	)

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.Contains(line, ":") {
			continue
		}
		key, value, _ := strings.Cut(line, ":")
		key = strings.TrimSpace(key)

		var target *int64
		switch key {
		case "MemTotal":
			target = &totalKB
			sawTotal = true
		case "MemFree":
			target = &freeKB
			sawFallback = true
		case "MemAvailable":
			target = &availableKB
			sawAvail = true
		case "Buffers":
			target = &buffersKB
			sawFallback = true
		case "Cached":
			target = &cachedKB
			sawFallback = true
		default:
			// Not a field we care about; ignoring unknown counters keeps the
			// parser compatible with new kernels.
			continue
		}

		kb, parseErr := parseMemInfoKB(value)
		if parseErr != nil {
			return 0, 0, fmt.Errorf("parsing %s on line %d of %s: %w", key, lineNumber, path, parseErr)
		}
		*target = kb
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return 0, 0, fmt.Errorf("reading %s: %w", path, scanErr)
	}

	if !sawTotal {
		return 0, 0, fmt.Errorf("parsing %s: required field MemTotal is missing (is this really a Linux /proc/meminfo file?)", path)
	}
	if !sawAvail {
		if !sawFallback {
			return 0, 0, fmt.Errorf("parsing %s: neither MemAvailable nor MemFree/Buffers/Cached are present, so available memory cannot be determined", path)
		}
		availableKB = freeKB + buffersKB + cachedKB
	}

	totalMB, err = kibibytesToMiB(totalKB, "MemTotal", path)
	if err != nil {
		return 0, 0, err
	}
	availableMB, err = kibibytesToMiB(availableKB, "available memory", path)
	if err != nil {
		return 0, 0, err
	}
	if availableMB > totalMB {
		// A kernel under memory pressure can report a MemAvailable that slightly
		// exceeds MemTotal; clamping keeps the caller's arithmetic sane.
		availableMB = totalMB
	}
	return totalMB, availableMB, nil
}

// parseMemInfoKB parses the value half of a meminfo line, for example
// "  16384000 kB", and returns it in kilobytes.
func parseMemInfoKB(value string) (int64, error) {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return 0, errors.New("value is empty")
	}
	kb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("value %q is not an integer number of kilobytes: %w", fields[0], err)
	}
	if kb < 0 {
		return 0, fmt.Errorf("value %q is negative", fields[0])
	}
	if len(fields) > 1 {
		if unit := strings.ToLower(fields[1]); unit != "kb" {
			return 0, fmt.Errorf("unexpected unit %q, expected kB", fields[1])
		}
	}
	return kb, nil
}

// kibibytesToMiB converts kilobytes into whole MiB, rounding down, and rejects
// values that cannot be a real memory size.
func kibibytesToMiB(kb int64, field, source string) (int, error) {
	if kb < 0 {
		return 0, fmt.Errorf("parsing %s: %s is negative (%d kB)", source, field, kb)
	}
	mb := kb / kibibytesPerMiB
	if mb > maxPlausibleMemoryMB {
		return 0, fmt.Errorf("parsing %s: %s (%d kB) exceeds the maximum plausible memory of %d MiB", source, field, kb, maxPlausibleMemoryMB)
	}
	return int(mb), nil
}

// normalizeMemory validates a measured pair of memory figures and clamps the
// available figure to the total.
func normalizeMemory(totalMB, availableMB int, source string) (int, int, error) {
	if totalMB <= 0 {
		return 0, 0, fmt.Errorf("%s reported an unusable total memory of %d MiB", source, totalMB)
	}
	if availableMB < 0 {
		return 0, 0, fmt.Errorf("%s reported an unusable available memory of %d MiB", source, availableMB)
	}
	if availableMB > totalMB {
		availableMB = totalMB
	}
	return totalMB, availableMB, nil
}

// readWindowsMemory obtains total and free physical memory on Windows without
// cgo, trying the cheapest reliable source first.
func readWindowsMemory() (totalMB int, availableMB int, err error) {
	totalMB, availableMB, wmicErr := readWindowsMemoryFromWMIC()
	if wmicErr == nil {
		return totalMB, availableMB, nil
	}
	totalMB, availableMB, powershellErr := readWindowsMemoryFromPowerShell()
	if powershellErr == nil {
		return totalMB, availableMB, nil
	}
	return 0, 0, fmt.Errorf("both Windows memory sources failed: wmic: %v; powershell: %w", wmicErr, powershellErr)
}

// readWindowsMemoryFromWMIC queries Win32_OperatingSystem through wmic, which
// answers in a few hundred milliseconds and does not depend on PowerShell being
// installed. wmic is deprecated on recent Windows builds, hence the fallback.
//
// FreePhysicalMemory is the closest wmic analogue of MemAvailable. It is usually
// lower than the "available" figure Task Manager shows, which errs on the safe
// side: mcbox will reserve at least as much memory for the operating system as
// it should.
func readWindowsMemoryFromWMIC() (int, int, error) {
	out, err := runHostCommand(wmicMemoryTimeout, "wmic", "OS", "get", "FreePhysicalMemory,TotalVisibleMemorySize", "/format:list")
	if err != nil {
		return 0, 0, err
	}
	values, err := parseKeyValueIntegers(string(out))
	if err != nil {
		return 0, 0, fmt.Errorf("parsing wmic output: %w", err)
	}
	totalKB, totalOK := values["totalvisiblememorysize"]
	freeKB, freeOK := values["freephysicalmemory"]
	if !totalOK || !freeOK {
		return 0, 0, fmt.Errorf("wmic output %q is missing TotalVisibleMemorySize or FreePhysicalMemory", truncateForError(string(out)))
	}
	totalMB, err := kibibytesToMiB(totalKB, "TotalVisibleMemorySize", "wmic")
	if err != nil {
		return 0, 0, err
	}
	availableMB, err := kibibytesToMiB(freeKB, "FreePhysicalMemory", "wmic")
	if err != nil {
		return 0, 0, err
	}
	return normalizeMemory(totalMB, availableMB, "wmic")
}

// readWindowsMemoryFromPowerShell queries the same counters through PowerShell,
// covering Windows builds where wmic has been removed.
func readWindowsMemoryFromPowerShell() (int, int, error) {
	const script = `$os = Get-CimInstance -ClassName Win32_OperatingSystem; Write-Output ("TOTAL=" + $os.TotalVisibleMemorySize); Write-Output ("AVAIL=" + $os.FreePhysicalMemory)`
	out, err := runHostCommand(powershellMemoryTimeout, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script)
	if err != nil {
		return 0, 0, err
	}
	values, err := parseKeyValueIntegers(string(out))
	if err != nil {
		return 0, 0, fmt.Errorf("parsing PowerShell output: %w", err)
	}
	totalKB, totalOK := values["total"]
	freeKB, freeOK := values["avail"]
	if !totalOK || !freeOK {
		return 0, 0, fmt.Errorf("PowerShell output %q is missing TOTAL or AVAIL", truncateForError(string(out)))
	}
	totalMB, err := kibibytesToMiB(totalKB, "TOTAL", "powershell")
	if err != nil {
		return 0, 0, err
	}
	availableMB, err := kibibytesToMiB(freeKB, "AVAIL", "powershell")
	if err != nil {
		return 0, 0, err
	}
	return normalizeMemory(totalMB, availableMB, "powershell")
}

// readSysctlMemory reads total memory through sysctl, which exists on darwin and
// the BSDs. Available memory has no portable source there and is estimated as
// half of the total.
func readSysctlMemory() (totalMB int, availableMB int, err error) {
	out, err := runHostCommand(sysctlMemoryTimeout, "sysctl", "-n", "hw.memsize")
	if err != nil {
		return 0, 0, err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, 0, fmt.Errorf("sysctl hw.memsize returned no value")
	}
	bytes, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parsing sysctl hw.memsize output %q: %w", truncateForError(string(out)), err)
	}
	if bytes <= 0 {
		return 0, 0, fmt.Errorf("sysctl hw.memsize returned a non-positive size of %d bytes", bytes)
	}
	totalMB = int(bytes / bytesPerMiB)
	if totalMB > maxPlausibleMemoryMB {
		return 0, 0, fmt.Errorf("sysctl hw.memsize returned %d bytes, which exceeds the maximum plausible memory of %d MiB", bytes, maxPlausibleMemoryMB)
	}
	if totalMB <= 0 {
		return 0, 0, fmt.Errorf("sysctl hw.memsize returned %d bytes, which is less than one MiB", bytes)
	}
	return totalMB, totalMB / 2, nil
}

// runHostCommand runs an external inspection command with a timeout and returns
// its standard output. It is only used for best-effort platform probes; every
// caller has a pure-Go fallback.
func runHostCommand(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	command := exec.CommandContext(ctx, name, args...)
	out, err := command.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("running %s %s timed out after %s: %w", name, strings.Join(args, " "), timeout, ctxErr)
		}
		return nil, fmt.Errorf("running %s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}

// parseKeyValueIntegers parses "key=value" lines into a lower-cased map, as
// emitted by the wmic list format and by our own PowerShell script. Lines that
// are blank or whose value is not an integer are skipped, because external tools
// may prepend banners; the caller reports an error when no key it needs is
// present.
func parseKeyValueIntegers(text string) (map[string]int64, error) {
	values := make(map[string]int64)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, "=") {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		number, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		values[key] = number
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("no key=value integer pairs found in output %q", truncateForError(text))
	}
	return values, nil
}

// truncateForError shortens external command output so that error messages stay
// readable.
func truncateForError(text string) string {
	const limit = 200
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "..."
}
