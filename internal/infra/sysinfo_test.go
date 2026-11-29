package infra

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTempFile writes content into a fresh file inside t.TempDir() and returns
// its path.
func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing fixture %s: %v", path, err)
	}
	return path
}

func TestReadMemInfoFromFile(t *testing.T) {
	tests := []struct {
		name            string
		content         string
		wantTotalMB     int
		wantAvailableMB int
	}{
		{
			// Realistic modern kernel: MemAvailable present, unrelated counters
			// that the parser must ignore.
			name: "modern kernel with MemAvailable",
			content: "MemTotal:       16384000 kB\n" +
				"MemFree:         2097152 kB\n" +
				"MemAvailable:    6291456 kB\n" +
				"Buffers:          131072 kB\n" +
				"Cached:          3145728 kB\n" +
				"SwapCached:            0 kB\n" +
				"Active:          4194304 kB\n" +
				"Inactive:        1048576 kB\n" +
				"SwapTotal:       2097148 kB\n" +
				"SwapFree:        2097148 kB\n" +
				"Dirty:               512 kB\n" +
				"Writeback:             0 kB\n" +
				"AnonPages:       2097152 kB\n" +
				"Mapped:           524288 kB\n" +
				"Shmem:            131072 kB\n" +
				"Slab:             327680 kB\n" +
				"HugePages_Total:       0\n" +
				"Hugepagesize:       2048 kB\n",
			wantTotalMB:     16000, // 16384000 kB / 1024
			wantAvailableMB: 6144,  // 6291456 kB / 1024
		},
		{
			// Old kernel without MemAvailable: fall back to MemFree+Buffers+Cached.
			name: "old kernel without MemAvailable",
			content: "MemTotal:        1015544 kB\n" +
				"MemFree:          204800 kB\n" +
				"Buffers:           51200 kB\n" +
				"Cached:           307200 kB\n" +
				"SwapTotal:             0 kB\n" +
				"SwapFree:              0 kB\n",
			wantTotalMB:     991, // 1015544/1024 = 991.74 -> floor 991
			wantAvailableMB: 550, // (204800+51200+307200)/1024 = 563200/1024 = 550
		},
		{
			// Rounding rule: always floor, never round to nearest.
			name: "rounding floors down",
			content: "MemTotal:        1048575 kB\n" +
				"MemAvailable:     1023 kB\n",
			wantTotalMB:     1023, // 1048575/1024 = 1023.999 -> 1023
			wantAvailableMB: 0,    // 1023/1024 = 0.999 -> 0
		},
		{
			// MemAvailable wins over the MemFree+Buffers+Cached approximation.
			name: "MemAvailable preferred over fallback fields",
			content: "MemTotal:        8388608 kB\n" +
				"MemFree:          102400 kB\n" +
				"Buffers:          102400 kB\n" +
				"Cached:           102400 kB\n" +
				"MemAvailable:    4194304 kB\n",
			wantTotalMB:     8192,
			wantAvailableMB: 4096,
		},
		{
			// Kernels under pressure may report MemAvailable above MemTotal; the
			// result must stay physically meaningful.
			name: "MemAvailable clamped to MemTotal",
			content: "MemTotal:        1048576 kB\n" +
				"MemAvailable:    2097152 kB\n",
			wantTotalMB:     1024,
			wantAvailableMB: 1024,
		},
		{
			// A tab instead of spaces and a missing unit must both parse: the
			// kernel's format is not guaranteed to keep a trailing "kB".
			name: "tabs and missing unit",
			content: "MemTotal:\t2097152\n" +
				"MemAvailable:\t1048576\n",
			wantTotalMB:     2048,
			wantAvailableMB: 1024,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeTempFile(t, "meminfo", test.content)
			totalMB, availableMB, err := ReadMemInfoFromFile(path)
			if err != nil {
				t.Fatalf("ReadMemInfoFromFile(%s) returned an unexpected error: %v", test.name, err)
			}
			if totalMB != test.wantTotalMB {
				t.Errorf("total memory = %d MiB, want %d MiB", totalMB, test.wantTotalMB)
			}
			if availableMB != test.wantAvailableMB {
				t.Errorf("available memory = %d MiB, want %d MiB", availableMB, test.wantAvailableMB)
			}
		})
	}
}

func TestReadMemInfoFromFileFallback(t *testing.T) {
	// Explicit companion to the table case above: the fallback must really use
	// the sum of the three legacy counters.
	content := "MemTotal:        4194304 kB\n" +
		"MemFree:          262144 kB\n" +
		"Buffers:           65536 kB\n" +
		"Cached:          1048576 kB\n"
	path := writeTempFile(t, "meminfo-no-available", content)

	totalMB, availableMB, err := ReadMemInfoFromFile(path)
	if err != nil {
		t.Fatalf("ReadMemInfoFromFile returned an unexpected error: %v", err)
	}
	if want := 4096; totalMB != want {
		t.Errorf("total memory = %d MiB, want %d MiB", totalMB, want)
	}
	if want := 1344; availableMB != want { // (262144+65536+1048576)/1024
		t.Errorf("available memory = %d MiB, want %d MiB", availableMB, want)
	}
}

func TestReadMemInfoFromFileErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantIn  string
	}{
		{
			name:    "empty file",
			content: "",
			wantIn:  "MemTotal",
		},
		{
			name: "only unrelated counters",
			content: "SwapTotal:       2097148 kB\n" +
				"SwapFree:        2097148 kB\n",
			wantIn: "MemTotal",
		},
		{
			name: "MemTotal value is not a number",
			content: "MemTotal:        lots of kB\n" +
				"MemAvailable:    1048576 kB\n",
			wantIn: "MemTotal",
		},
		{
			name: "MemTotal value is missing",
			content: "MemTotal:\n" +
				"MemAvailable:    1048576 kB\n",
			wantIn: "MemTotal",
		},
		{
			name: "unexpected unit",
			content: "MemTotal:        1048576 MB\n" +
				"MemAvailable:    1048576 kB\n",
			wantIn: "unit",
		},
		{
			name: "negative value",
			content: "MemTotal:        -1048576 kB\n" +
				"MemAvailable:    1048576 kB\n",
			wantIn: "negative",
		},
		{
			name: "available without any fallback field",
			content: "MemTotal:        1048576 kB\n" +
				"SwapTotal:       2097148 kB\n" +
				"SwapFree:        2097148 kB\n",
			wantIn: "MemAvailable",
		},
		{
			name: "absurdly large total",
			content: "MemTotal:        99999999999999 kB\n" +
				"MemAvailable:    1048576 kB\n",
			wantIn: "plausible",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := writeTempFile(t, "meminfo", test.content)
			totalMB, availableMB, err := ReadMemInfoFromFile(path)
			if err == nil {
				t.Fatalf("ReadMemInfoFromFile returned %d/%d MiB and no error, want an error", totalMB, availableMB)
			}
			if !strings.Contains(err.Error(), test.wantIn) {
				t.Errorf("error %q does not mention %q", err.Error(), test.wantIn)
			}
		})
	}
}

func TestReadMemInfoFromFileMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := ReadMemInfoFromFile(missing); err == nil {
		t.Fatal("ReadMemInfoFromFile on a missing file returned no error")
	}
}

func TestReadMemInfoFromFileEmptyPath(t *testing.T) {
	if _, _, err := ReadMemInfoFromFile(""); err == nil {
		t.Fatal("ReadMemInfoFromFile with an empty path returned no error")
	}
}

func TestReadHostInfo(t *testing.T) {
	info, err := ReadHostInfo()

	// The contract of ReadHostInfo is that the caller can always proceed: a
	// non-nil error only means "estimate, not measured". The test therefore must
	// not fail on an unknown platform, it only reports what happened.
	if err != nil {
		t.Logf("ReadHostInfo returned an estimate rather than a measurement: %v", err)
	}

	if info.TotalMemoryMB <= 0 {
		t.Errorf("TotalMemoryMB = %d, want a positive value even on an unknown platform", info.TotalMemoryMB)
	}
	if info.AvailableMemoryMB <= 0 {
		t.Errorf("AvailableMemoryMB = %d, want a positive value even on an unknown platform", info.AvailableMemoryMB)
	}
	if info.AvailableMemoryMB > info.TotalMemoryMB {
		t.Errorf("AvailableMemoryMB = %d exceeds TotalMemoryMB = %d", info.AvailableMemoryMB, info.TotalMemoryMB)
	}
	if info.CPUCores <= 0 {
		t.Errorf("CPUCores = %d, want a positive value", info.CPUCores)
	}
	t.Logf("host: total=%d MiB available=%d MiB cores=%d", info.TotalMemoryMB, info.AvailableMemoryMB, info.CPUCores)
}
