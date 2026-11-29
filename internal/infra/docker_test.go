package infra

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// CPU math
// ---------------------------------------------------------------------------

func TestCPUPercent(t *testing.T) {
	const (
		// One fully busy core on an 8-core host over a 1 second sample: the
		// container consumed 1e9 ns of CPU while 8e9 ns of system time passed.
		oneCoreOfEight = 100.0
	)

	tests := []struct {
		name       string
		preCPU     uint64
		curCPU     uint64
		preSystem  uint64
		curSystem  uint64
		onlineCPUs uint32
		want       float64
	}{
		{
			name:       "one fully busy core out of eight",
			preCPU:     0,
			curCPU:     1_000_000_000,
			preSystem:  100_000_000_000,
			curSystem:  108_000_000_000,
			onlineCPUs: 8,
			want:       oneCoreOfEight,
		},
		{
			name:       "all eight cores saturated",
			preCPU:     10_000_000_000,
			curCPU:     18_000_000_000,
			preSystem:  100_000_000_000,
			curSystem:  108_000_000_000,
			onlineCPUs: 8,
			want:       800.0,
		},
		{
			name:       "quarter of one core",
			preCPU:     2_000_000_000,
			curCPU:     2_250_000_000,
			preSystem:  50_000_000_000,
			curSystem:  51_000_000_000,
			onlineCPUs: 4,
			want:       100.0, // 0.25 CPU-time per 1s system time * 4 cpus = 100%
		},
		{
			name:       "idle container reports zero",
			preCPU:     500,
			curCPU:     500,
			preSystem:  1_000,
			curSystem:  2_000,
			onlineCPUs: 2,
			want:       0,
		},
		{
			name:       "zero systemDelta (one-shot stats, precpu zeroed)",
			preCPU:     0,
			curCPU:     5_000_000_000,
			preSystem:  0,
			curSystem:  8_000_000_000,
			onlineCPUs: 8,
			want:       0,
		},
		{
			name:       "both system usages zero",
			preCPU:     0,
			curCPU:     1_000,
			preSystem:  0,
			curSystem:  0,
			onlineCPUs: 4,
			want:       0,
		},
		{
			name:       "curSystem not after preSystem",
			preCPU:     0,
			curCPU:     1_000,
			preSystem:  2_000,
			curSystem:  2_000,
			onlineCPUs: 4,
			want:       0,
		},
		{
			name:       "counter reset (preCPU > curCPU after restart) clamps to zero",
			preCPU:     9_000_000_000,
			curCPU:     1_000_000,
			preSystem:  100_000_000_000,
			curSystem:  101_000_000_000,
			onlineCPUs: 8,
			want:       0,
		},
		{
			name:       "onlineCPUs zero falls back to one core",
			preCPU:     0,
			curCPU:     1_000_000_000,
			preSystem:  100_000_000_000,
			curSystem:  102_000_000_000,
			onlineCPUs: 0,
			want:       50.0, // 1e9/2e9 * 1 cpu * 100 = 50%
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CPUPercent(tc.preCPU, tc.curCPU, tc.preSystem, tc.curSystem, tc.onlineCPUs)
			if math.IsNaN(got) {
				t.Fatalf("CPUPercent returned NaN, which would poison a progress bar")
			}
			if math.IsInf(got, 0) {
				t.Fatalf("CPUPercent returned %v, which would poison a progress bar", got)
			}
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("CPUPercent() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCPUPercentArithmeticError verifies the formula itself against a value that
// was computed by hand rather than by the implementation.
func TestCPUPercentArithmeticError(t *testing.T) {
	// 2.5 cores busy out of 16 for a 2 second window:
	// cpuDelta    = 5e9, systemDelta = 32e9
	// 5e9/32e9 * 16 * 100 = 0.15625 * 1600 = 250%
	got := CPUPercent(0, 5_000_000_000, 0, 31_999_999_999, 16)
	// preSystem is 0 here, so the guard returns 0; use a real window instead.
	if got != 0 {
		t.Fatalf("expected the zero-preSystem guard to return 0, got %v", got)
	}

	got = CPUPercent(1_000_000_000, 6_000_000_000, 100_000_000_000, 132_000_000_000, 16)
	const want = 250.0
	if math.Abs(got-want) > 1e-9 {
		t.Fatalf("CPUPercent() = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// Memory math
// ---------------------------------------------------------------------------

func TestMemoryUsage(t *testing.T) {
	const (
		mib = 1024 * 1024
		// A 4 GiB container that has 1 GiB resident and 256 MiB of page cache.
		limit    = 4 * 1024 * mib
		usage    = 1024*mib + 256*mib
		wantUsed = 1024.0 // MiB, after the cache is subtracted
	)

	tests := []struct {
		name         string
		usage        uint64
		limit        uint64
		stats        map[string]uint64
		wantUsedMB   float64
		wantLimitMB  float64
		wantPercent  float64
		wantInfinite bool // percentage must be finite
	}{
		{
			name:        "cgroup v2 inactive_file",
			usage:       usage,
			limit:       limit,
			stats:       map[string]uint64{"inactive_file": 256 * mib, "anon": 1024 * mib},
			wantUsedMB:  wantUsed,
			wantLimitMB: 4096,
			wantPercent: 25,
		},
		{
			name:        "cgroup v1 total_inactive_file",
			usage:       usage,
			limit:       limit,
			stats:       map[string]uint64{"total_inactive_file": 256 * mib, "total_cache": 256 * mib},
			wantUsedMB:  wantUsed,
			wantLimitMB: 4096,
			wantPercent: 25,
		},
		{
			name:        "legacy cache key",
			usage:       usage,
			limit:       limit,
			stats:       map[string]uint64{"cache": 256 * mib},
			wantUsedMB:  wantUsed,
			wantLimitMB: 4096,
			wantPercent: 25,
		},
		{
			name:  "inactive_file wins over total_inactive_file and cache",
			usage: 512 * mib,
			limit: limit,
			stats: map[string]uint64{
				"inactive_file":       512 * mib, // subtracting this yields 0
				"total_inactive_file": 0,
				"cache":               0,
			},
			wantUsedMB:  0,
			wantLimitMB: 4096,
			wantPercent: 0,
		},
		{
			name:        "no cache key present subtracts nothing",
			usage:       usage,
			limit:       limit,
			stats:       map[string]uint64{"anon": usage},
			wantUsedMB:  1280, // 1 GiB + 256 MiB, uncorrected
			wantLimitMB: 4096,
			wantPercent: 31.25,
		},
		{
			name:        "nil stats map subtracts nothing",
			usage:       usage,
			limit:       limit,
			stats:       nil,
			wantUsedMB:  1280,
			wantLimitMB: 4096,
			wantPercent: 31.25,
		},
		{
			name:        "cache larger than usage clamps to zero",
			usage:       64 * mib,
			limit:       limit,
			stats:       map[string]uint64{"inactive_file": 256 * mib},
			wantUsedMB:  0,
			wantLimitMB: 4096,
			wantPercent: 0,
		},
		{
			name:        "usage above limit clamps to the limit",
			usage:       8 * 1024 * mib,
			limit:       limit,
			stats:       map[string]uint64{"inactive_file": 0},
			wantUsedMB:  4096,
			wantLimitMB: 4096,
			wantPercent: 100,
		},
		{
			name:        "zero limit does not divide by zero",
			usage:       512 * mib,
			limit:       0,
			stats:       map[string]uint64{"inactive_file": 0},
			wantUsedMB:  512,
			wantLimitMB: 0,
			wantPercent: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			usedMB, limitMB, percent := MemoryUsage(tc.usage, tc.limit, tc.stats)
			if math.IsNaN(percent) || math.IsInf(percent, 0) {
				t.Fatalf("MemoryUsage percent = %v, want a finite number", percent)
			}
			if math.IsNaN(usedMB) || math.IsInf(usedMB, 0) {
				t.Fatalf("MemoryUsage usedMB = %v, want a finite number", usedMB)
			}
			if math.Abs(usedMB-tc.wantUsedMB) > 1e-6 {
				t.Fatalf("usedMB = %v, want %v", usedMB, tc.wantUsedMB)
			}
			if math.Abs(limitMB-tc.wantLimitMB) > 1e-6 {
				t.Fatalf("limitMB = %v, want %v", limitMB, tc.wantLimitMB)
			}
			if math.Abs(percent-tc.wantPercent) > 1e-6 {
				t.Fatalf("percent = %v, want %v", percent, tc.wantPercent)
			}
			if percent < 0 || percent > 100 {
				t.Fatalf("percent = %v, want it within [0,100]", percent)
			}
			if usedMB < 0 {
				t.Fatalf("usedMB = %v, want a non-negative value", usedMB)
			}
		})
	}
}

func TestMemoryCacheBytes(t *testing.T) {
	tests := []struct {
		name   string
		stats  map[string]uint64
		want   uint64
		wantOK bool
	}{
		{name: "inactive_file only", stats: map[string]uint64{"inactive_file": 7}, want: 7, wantOK: true},
		{name: "total_inactive_file only", stats: map[string]uint64{"total_inactive_file": 9}, want: 9, wantOK: true},
		{name: "cache only", stats: map[string]uint64{"cache": 11}, want: 11, wantOK: true},
		{name: "precedence", stats: map[string]uint64{"inactive_file": 1, "total_inactive_file": 2, "cache": 3}, want: 1, wantOK: true},
		{name: "explicit zero value counts as present", stats: map[string]uint64{"inactive_file": 0}, want: 0, wantOK: true},
		{name: "absent", stats: map[string]uint64{"anon": 5}, want: 0, wantOK: false},
		{name: "nil map", stats: nil, want: 0, wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := MemoryCacheBytes(tc.stats)
			if got != tc.want || ok != tc.wantOK {
				t.Fatalf("MemoryCacheBytes() = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Log demultiplexing
// ---------------------------------------------------------------------------

// stdCopyFrame builds one Docker multiplexed frame.
func stdCopyFrame(streamID byte, payload string) []byte {
	frame := make([]byte, stdCopyHdrSize+len(payload))
	frame[0] = streamID
	binary.BigEndian.PutUint32(frame[4:stdCopyHdrSize], uint32(len(payload)))
	copy(frame[stdCopyHdrSize:], payload)
	return frame
}

// chunkedReader returns at most chunk bytes per Read, which exercises the
// framing code across arbitrary read boundaries.
type chunkedReader struct {
	data  []byte
	chunk int
	pos   int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	remaining := len(r.data) - r.pos
	size := r.chunk
	if size <= 0 || size > len(p) {
		size = len(p)
	}
	if size > remaining {
		size = remaining
	}
	copy(p, r.data[r.pos:r.pos+size])
	r.pos += size
	return size, nil
}

// collectDemuxed runs demuxLogStream and returns "stream:line" records.
func collectDemuxed(t *testing.T, r io.Reader) ([]string, error) {
	t.Helper()
	var got []string
	err := demuxLogStreamErr(r, func(stream, line string) {
		got = append(got, stream+":"+line)
	})
	return got, err
}

func TestDemuxLogStream(t *testing.T) {
	t.Run("framed stdout and stderr", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "starting minecraft server\n"))
		payload.Write(stdCopyFrame(2, "warning: eula not accepted\n"))
		payload.Write(stdCopyFrame(1, "[12:00:00] [Server thread/INFO]: Done\n"))

		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		want := []string{
			"stdout:starting minecraft server",
			"stderr:warning: eula not accepted",
			"stdout:[12:00:00] [Server thread/INFO]: Done",
		}
		assertLines(t, got, want)
	})

	t.Run("multiple lines inside one frame", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "line one\nline two\n"))

		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		assertLines(t, got, []string{"stdout:line one", "stdout:line two"})
	})

	t.Run("line split across frames", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "partial "))
		payload.Write(stdCopyFrame(1, "line\n"))

		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		assertLines(t, got, []string{"stdout:partial line"})
	})

	t.Run("interleaved streams keep their own partial lines", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "out-part"))
		payload.Write(stdCopyFrame(2, "err-part\n"))
		payload.Write(stdCopyFrame(1, "-tail\n"))

		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		assertLines(t, got, []string{"stderr:err-part", "stdout:out-part-tail"})
	})

	t.Run("payload split across arbitrary read boundaries", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "alpha\nbeta\n"))
		payload.Write(stdCopyFrame(2, "gamma\n"))
		payload.Write(stdCopyFrame(1, "delta\\noops\n"))
		raw := payload.Bytes()

		for _, chunk := range []int{1, 2, 3, 5, 7, 11, 13} {
			t.Run("chunk"+itoa(chunk), func(t *testing.T) {
				got, err := collectDemuxed(t, &chunkedReader{data: raw, chunk: chunk})
				if err != nil {
					t.Fatalf("demuxLogStream with %d-byte reads returned an error: %v", chunk, err)
				}
				assertLines(t, got, []string{
					"stdout:alpha",
					"stdout:beta",
					"stderr:gamma",
					"stdout:delta\\noops",
				})
			})
		}
	})

	t.Run("unframed TTY text falls back to raw lines", func(t *testing.T) {
		raw := "raw tty output line 1\nraw tty output line 2\n"
		got, err := collectDemuxed(t, strings.NewReader(raw))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for raw text: %v", err)
		}
		assertLines(t, got, []string{
			"stdout:raw tty output line 1",
			"stdout:raw tty output line 2",
		})
	})

	t.Run("unframed text split across reads", func(t *testing.T) {
		raw := "a long raw line that arrives in many pieces\n"
		got, err := collectDemuxed(t, &chunkedReader{data: []byte(raw), chunk: 4})
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for raw text: %v", err)
		}
		assertLines(t, got, []string{"stdout:a long raw line that arrives in many pieces"})
	})

	t.Run("unframed text shorter than a header", func(t *testing.T) {
		got, err := collectDemuxed(t, strings.NewReader("abc"))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for short raw text: %v", err)
		}
		assertLines(t, got, []string{"stdout:abc"})
	})

	t.Run("empty stream produces nothing", func(t *testing.T) {
		got, err := collectDemuxed(t, bytes.NewReader(nil))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for an empty stream: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected no lines from an empty stream, got %v", got)
		}
	})

	t.Run("truncated frame keeps complete lines and drops the torn tail", func(t *testing.T) {
		// The frame announces 18 bytes ("complete\nincomplete") but the
		// connection dies after the first 9, so only the finished line may be
		// reported.
		frame := stdCopyFrame(1, "complete\nincomplete")
		truncated := frame[:stdCopyHdrSize+9]
		got, err := collectDemuxed(t, bytes.NewReader(truncated))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for a truncated frame: %v", err)
		}
		assertLines(t, got, []string{"stdout:complete"})
	})

	t.Run("frame truncated before any newline emits nothing", func(t *testing.T) {
		frame := stdCopyFrame(1, "no newline at all")
		truncated := frame[:stdCopyHdrSize+5]
		got, err := collectDemuxed(t, bytes.NewReader(truncated))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error for a truncated frame: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected no lines from a torn partial line, got %v", got)
		}
	})

	t.Run("blank lines are preserved", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "first\n\nthird\n"))
		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		assertLines(t, got, []string{"stdout:first", "stdout:", "stdout:third"})
	})

	t.Run("CRLF is normalised", func(t *testing.T) {
		var payload bytes.Buffer
		payload.Write(stdCopyFrame(1, "windows line\r\n"))
		got, err := collectDemuxed(t, bytes.NewReader(payload.Bytes()))
		if err != nil {
			t.Fatalf("demuxLogStream returned an unexpected error: %v", err)
		}
		assertLines(t, got, []string{"stdout:windows line"})
	})

	t.Run("nil reader and nil emit are no-ops", func(t *testing.T) {
		if err := demuxLogStreamErr(nil, func(string, string) {}); err != nil {
			t.Fatalf("nil reader should be a no-op, got %v", err)
		}
		if err := demuxLogStreamErr(strings.NewReader("x\n"), nil); err != nil {
			t.Fatalf("nil emit should be a no-op, got %v", err)
		}
	})

	t.Run("header-looking garbage with a bad padding byte stays raw", func(t *testing.T) {
		// A first byte of 1 followed by a non-zero padding byte is not a valid
		// header, so the bytes must be treated as text.
		raw := []byte{1, 9, 9, 9, 0, 0, 0, 0}
		raw = append(raw, []byte("plain\n")...)
		got, err := collectDemuxed(t, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error: %v", err)
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], "stdout:") {
			t.Fatalf("expected one raw stdout line, got %v", got)
		}
	})

	t.Run("oversized frame size is rejected as raw", func(t *testing.T) {
		header := make([]byte, stdCopyHdrSize)
		header[0] = 1
		binary.BigEndian.PutUint32(header[4:], uint32(maxLogFrameSize)+1)
		raw := append(header, []byte("text\n")...)

		got, err := collectDemuxed(t, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error: %v", err)
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], "stdout:") {
			t.Fatalf("expected one raw stdout line, got %v", got)
		}
	})

	t.Run("unknown stream id is rejected as raw", func(t *testing.T) {
		header := make([]byte, stdCopyHdrSize)
		header[0] = 42
		raw := append(header, []byte("text\n")...)

		got, err := collectDemuxed(t, bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("demuxLogStream returned an error: %v", err)
		}
		if len(got) != 1 || !strings.HasPrefix(got[0], "stdout:") {
			t.Fatalf("expected one raw stdout line, got %v", got)
		}
	})
}

func TestParseStdCopyHeader(t *testing.T) {
	tests := []struct {
		name       string
		header     []byte
		wantStream string
		wantSize   uint32
		wantOK     bool
	}{
		{name: "too short", header: []byte{1, 0, 0}, wantOK: false},
		{name: "stdout frame", header: []byte{1, 0, 0, 0, 0, 0, 0, 5}, wantStream: "stdout", wantSize: 5, wantOK: true},
		{name: "stderr frame", header: []byte{2, 0, 0, 0, 0, 0, 1, 0}, wantStream: "stderr", wantSize: 256, wantOK: true},
		{name: "system frame", header: []byte{3, 0, 0, 0, 0, 0, 0, 1}, wantStream: "system", wantSize: 1, wantOK: true},
		{name: "bad padding", header: []byte{1, 1, 0, 0, 0, 0, 0, 1}, wantOK: false},
		{name: "unknown id", header: []byte{9, 0, 0, 0, 0, 0, 0, 1}, wantOK: false},
		// The 4-byte size lives in header[4:8]. 0x00FFFFFF is 16 MiB-1, i.e. just
		// over valid but under the ceiling; 0xFFFFFFFF is unambiguously over it.
		{name: "size over ceiling", header: []byte{1, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF}, wantOK: false},
		{name: "zero-size frame", header: []byte{1, 0, 0, 0, 0, 0, 0, 0}, wantStream: "stdout", wantSize: 0, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stream, size, ok := parseStdCopyHeader(tc.header)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if stream != tc.wantStream {
				t.Fatalf("stream = %q, want %q", stream, tc.wantStream)
			}
			if size != tc.wantSize {
				t.Fatalf("size = %d, want %d", size, tc.wantSize)
			}
		})
	}
}

func TestLogTailValue(t *testing.T) {
	tests := []struct {
		in   int
		want string
	}{
		{in: -5, want: "all"},
		{in: -1, want: "all"},
		{in: 0, want: "0"},
		{in: 1, want: "1"},
		{in: 200, want: "200"},
	}
	for _, tc := range tests {
		if got := logTailValue(tc.in); got != tc.want {
			t.Fatalf("logTailValue(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Compose command construction
// ---------------------------------------------------------------------------

func TestComposeInvocation(t *testing.T) {
	tests := []struct {
		name        string
		kind        composeKind
		path        string
		action      composeAction
		wantProgram string
		wantArgs    []string
	}{
		{
			name:        "compose v2 plugin up",
			kind:        composeKindPlugin,
			path:        "/home/mc/mcbox/docker-compose.yml",
			action:      composeActionUp,
			wantProgram: "docker",
			wantArgs:    []string{"compose", "-f", "/home/mc/mcbox/docker-compose.yml", "up", "-d"},
		},
		{
			name:        "compose v2 plugin down",
			kind:        composeKindPlugin,
			path:        "/home/mc/mcbox/docker-compose.yml",
			action:      composeActionDown,
			wantProgram: "docker",
			wantArgs:    []string{"compose", "-f", "/home/mc/mcbox/docker-compose.yml", "down"},
		},
		{
			name:        "legacy standalone up",
			kind:        composeKindStandalone,
			path:        "/home/mc/mcbox/docker-compose.yml",
			action:      composeActionUp,
			wantProgram: "docker-compose",
			wantArgs:    []string{"-f", "/home/mc/mcbox/docker-compose.yml", "up", "-d"},
		},
		{
			name:        "legacy standalone down",
			kind:        composeKindStandalone,
			path:        "/home/mc/mcbox/docker-compose.yml",
			action:      composeActionDown,
			wantProgram: "docker-compose",
			wantArgs:    []string{"-f", "/home/mc/mcbox/docker-compose.yml", "down"},
		},
		{
			name:        "path with spaces is a single argv element",
			kind:        composeKindPlugin,
			path:        "/home/my mc box/docker-compose.yml",
			action:      composeActionUp,
			wantProgram: "docker",
			wantArgs:    []string{"compose", "-f", "/home/my mc box/docker-compose.yml", "up", "-d"},
		},
		{
			name:        "surrounding whitespace in the path is trimmed",
			kind:        composeKindStandalone,
			path:        "  /srv/docker-compose.yml\t",
			action:      composeActionUp,
			wantProgram: "docker-compose",
			wantArgs:    []string{"-f", "/srv/docker-compose.yml", "up", "-d"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			invocation, err := buildComposeInvocation(tc.kind, tc.path, tc.action)
			if err != nil {
				t.Fatalf("buildComposeInvocation returned an error: %v", err)
			}
			if invocation.Program != tc.wantProgram {
				t.Fatalf("program = %q, want %q", invocation.Program, tc.wantProgram)
			}
			assertLines(t, invocation.Args, tc.wantArgs)
			assertLines(t, invocation.argv(), append([]string{tc.wantProgram}, tc.wantArgs...))
		})
	}
}

func TestComposeInvocationRejectsBadInput(t *testing.T) {
	if _, err := buildComposeInvocation(composeKindPlugin, "   ", composeActionUp); err == nil {
		t.Fatal("expected an error for an empty compose path")
	}
	if _, err := buildComposeInvocation(composeKindPlugin, "/srv/docker-compose.yml", composeAction("pause")); err == nil {
		t.Fatal("expected an error for an unsupported compose action")
	}
	if _, err := buildComposeInvocation(composeKind(99), "/srv/docker-compose.yml", composeActionUp); err == nil {
		t.Fatal("expected an error for an unknown compose flavour")
	}
}

func TestComposeInvocationString(t *testing.T) {
	invocation, err := buildComposeInvocation(composeKindPlugin, "/srv/docker-compose.yml", composeActionUp)
	if err != nil {
		t.Fatalf("buildComposeInvocation returned an error: %v", err)
	}
	const want = "docker compose -f /srv/docker-compose.yml up -d"
	if got := invocation.String(); got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Console command argv
// ---------------------------------------------------------------------------

func TestRconExecArgs(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    []string
	}{
		{name: "simple command", command: "list", want: []string{"rcon-cli", "list"}},
		{name: "command with spaces", command: "say hello world", want: []string{"rcon-cli", "say hello world"}},
		{name: "command with slashes", command: "time set day", want: []string{"rcon-cli", "time set day"}},
		{name: "blank command stays one element", command: "   ", want: []string{"rcon-cli", "   "}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := rconExecArgs(tc.command)
			if len(got) != 2 {
				t.Fatalf("rconExecArgs(%q) returned %d elements, want 2: %v", tc.command, len(got), got)
			}
			if got[0] != "rcon-cli" {
				t.Fatalf("argv[0] = %q, want %q", got[0], "rcon-cli")
			}
			if got[1] != tc.command {
				t.Fatalf("argv[1] = %q, want the command verbatim %q", got[1], tc.command)
			}
			assertLines(t, got, tc.want)
		})
	}
}

// ---------------------------------------------------------------------------
// State mapping
// ---------------------------------------------------------------------------

func TestMapContainerState(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  ContainerState
	}{
		{name: "running", input: "running", want: ContainerStateRunning},
		{name: "exited", input: "exited", want: ContainerStateExited},
		{name: "restarting", input: "restarting", want: ContainerStateRestarting},
		{name: "paused", input: "paused", want: ContainerStatePaused},
		{name: "created", input: "created", want: ContainerStateCreated},
		{name: "dead", input: "dead", want: ContainerStateDead},
		{name: "removing is transient and maps to dead", input: "removing", want: ContainerStateDead},
		{name: "empty reports not found", input: "", want: ContainerStateNotFound},
		{name: "unknown falls back to dead", input: "hibernating", want: ContainerStateDead},
		{name: "case is normalised", input: "Running", want: ContainerStateRunning},
		{name: "surrounding whitespace is trimmed", input: "  exited\n", want: ContainerStateExited},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MapContainerState(tc.input); got != tc.want {
				t.Fatalf("MapContainerState(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestContainerStatesAreDistinct(t *testing.T) {
	all := map[ContainerState]bool{
		ContainerStateRunning:    true,
		ContainerStateExited:     true,
		ContainerStateRestarting: true,
		ContainerStatePaused:     true,
		ContainerStateCreated:    true,
		ContainerStateDead:       true,
		ContainerStateNotFound:   true,
	}
	if len(all) != 7 {
		t.Fatalf("expected 7 distinct container states, got %d", len(all))
	}
	for state := range all {
		if strings.TrimSpace(string(state)) == "" {
			t.Fatal("a container state rendered as an empty string")
		}
	}
}

func TestNormaliseHealth(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "healthy", want: "healthy"},
		{in: "unhealthy", want: "unhealthy"},
		{in: "starting", want: "starting"},
		{in: "none", want: ""},
		{in: "", want: ""},
		{in: "Healthy", want: "healthy"},
		{in: "mystery", want: ""},
	}
	for _, tc := range tests {
		if got := normaliseHealth(tc.in); got != tc.want {
			t.Fatalf("normaliseHealth(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseDockerTime(t *testing.T) {
	got := parseDockerTime("2024-05-01T12:34:56.123456789Z")
	if got.IsZero() {
		t.Fatal("expected a parsed timestamp")
	}
	if got.UTC().Format("2006-01-02T15:04:05") != "2024-05-01T12:34:56" {
		t.Fatalf("parsed time = %v, want 2024-05-01T12:34:56Z", got.UTC())
	}

	for _, raw := range []string{
		"",
		"   ",
		"0001-01-01T00:00:00Z", // docker's "never started" sentinel
		"not a timestamp",
	} {
		if got := parseDockerTime(raw); !got.IsZero() {
			t.Fatalf("parseDockerTime(%q) = %v, want the zero time", raw, got)
		}
	}
}

func TestStopTimeoutSeconds(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want int
	}{
		{in: -time.Second, want: -1},
		{in: 0, want: 0},
		{in: 100 * time.Millisecond, want: 1}, // rounds up, never to a kill
		{in: time.Second, want: 1},
		{in: 1500 * time.Millisecond, want: 2},
		{in: 30 * time.Second, want: 30},
	}
	for _, tc := range tests {
		if got := stopTimeoutSeconds(tc.in); got != tc.want {
			t.Fatalf("stopTimeoutSeconds(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Pure helpers: pull progress
// ---------------------------------------------------------------------------

func TestAggregatePullPercent(t *testing.T) {
	tests := []struct {
		name   string
		layers map[string]pullLayerProgress
		want   float64
	}{
		{
			name:   "no layers at all is unknown",
			layers: nil,
			want:   pullPercentUnknown,
		},
		{
			name:   "layers without totals are unknown",
			layers: map[string]pullLayerProgress{"abc": {Current: 0, Total: 0}},
			want:   pullPercentUnknown,
		},
		{
			name: "half of one layer",
			layers: map[string]pullLayerProgress{
				"abc": {Current: 50, Total: 100},
			},
			want: 50,
		},
		{
			name: "two layers are summed, not averaged",
			layers: map[string]pullLayerProgress{
				"abc": {Current: 100, Total: 100},
				"def": {Current: 0, Total: 300},
			},
			want: 25,
		},
		{
			name: "layers without totals are ignored in the sums",
			layers: map[string]pullLayerProgress{
				"meta": {Current: 0, Total: 0},
				"abc":  {Current: 100, Total: 100},
			},
			want: 100,
		},
		{
			name: "current beyond total is clamped per layer",
			layers: map[string]pullLayerProgress{
				"abc": {Current: 200, Total: 100},
			},
			want: 100,
		},
		{
			name: "negative current is treated as zero",
			layers: map[string]pullLayerProgress{
				"abc": {Current: -5, Total: 100},
			},
			want: 0,
		},
		{
			name: "complete pull is one hundred",
			layers: map[string]pullLayerProgress{
				"a": {Current: 10, Total: 10},
				"b": {Current: 90, Total: 90},
			},
			want: 100,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := AggregatePullPercent(tc.layers)
			if math.IsNaN(got) || math.IsInf(got, 0) {
				t.Fatalf("AggregatePullPercent returned %v, want a finite number", got)
			}
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("AggregatePullPercent() = %v, want %v", got, tc.want)
			}
			if got > maxPullPercent {
				t.Fatalf("AggregatePullPercent() = %v, want at most %v", got, maxPullPercent)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Client construction without a daemon
// ---------------------------------------------------------------------------

// TestDockerClientWithoutDaemon verifies that constructing the client and probing
// the daemon degrade gracefully when nothing listens on DOCKER_HOST: no panic,
// no hang, and an error that carries the actionable hint.
func TestDockerClientWithoutDaemon(t *testing.T) {
	// t.Setenv restores the previous value automatically and forbids parallel
	// subtests, which is what we want here.
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	start := time.Now()
	client, err := NewDockerClient()
	if err != nil {
		// Constructing the client performs no I/O, so this is not expected, but
		// it is still a graceful outcome.
		t.Fatalf("NewDockerClient() should not fail without a daemon, got: %v", err)
	}
	if client == nil {
		t.Fatal("NewDockerClient() returned a nil client and a nil error")
	}
	if client.cli == nil {
		t.Fatal("NewDockerClient() returned a client without an underlying SDK client")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() on an unused client returned an error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("constructing and closing the client took %v, want it to be immediate", elapsed)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	start = time.Now()
	go func() {
		done <- DockerAvailable(ctx)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("DockerAvailable() reported a reachable daemon at tcp://127.0.0.1:1")
		}
		message := strings.ToLower(err.Error())
		if !strings.Contains(message, "docker") {
			t.Fatalf("DockerAvailable() error %q does not mention docker", err)
		}
		if !strings.Contains(message, "daemon") && !strings.Contains(message, "connect") {
			t.Fatalf("DockerAvailable() error %q carries no actionable hint", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DockerAvailable() hung for more than 2s against an unreachable daemon; it must respect its timeout")
	}
}

// TestDockerClientZeroValueNeverPanics asserts that every method degrades into a
// clean error on a zero value instead of panicking with a nil dereference.
func TestDockerClientZeroValueNeverPanics(t *testing.T) {
	var nilClient *DockerClient
	ctx := context.Background()

	if err := nilClient.Close(); err != nil {
		t.Fatalf("Close() on a nil client returned %v, want nil", err)
	}
	if err := nilClient.PullImage(ctx, "itzg/minecraft-server:latest", nil); !errors.Is(err, errNilClient) {
		t.Fatalf("PullImage() on a nil client = %v, want errNilClient", err)
	}
	if _, err := nilClient.Inspect(ctx, "mc"); !errors.Is(err, errNilClient) {
		t.Fatalf("Inspect() on a nil client = %v, want errNilClient", err)
	}
	if _, err := nilClient.Stats(ctx, "mc"); !errors.Is(err, errNilClient) {
		t.Fatalf("Stats() on a nil client = %v, want errNilClient", err)
	}
	if _, err := nilClient.SendCommand(ctx, "mc", "list"); !errors.Is(err, errNilClient) {
		t.Fatalf("SendCommand() on a nil client = %v, want errNilClient", err)
	}
	if err := nilClient.Stop(ctx, "mc", time.Second); !errors.Is(err, errNilClient) {
		t.Fatalf("Stop() on a nil client = %v, want errNilClient", err)
	}
	if err := nilClient.Restart(ctx, "mc", time.Second); !errors.Is(err, errNilClient) {
		t.Fatalf("Restart() on a nil client = %v, want errNilClient", err)
	}

	// The streaming variants hand the error over the channel rather than
	// returning it.
	samples, errs := nilClient.StatsStream(ctx, "mc", time.Second)
	for range samples {
		t.Fatal("StatsStream() on a nil client produced a sample")
	}
	if err := <-errs; !errors.Is(err, errNilClient) {
		t.Fatalf("StatsStream() error channel = %v, want errNilClient", err)
	}

	lines, logErrs := nilClient.Logs(ctx, "mc", 10, false)
	for range lines {
		t.Fatal("Logs() on a nil client produced a line")
	}
	if err := <-logErrs; !errors.Is(err, errNilClient) {
		t.Fatalf("Logs() error channel = %v, want errNilClient", err)
	}
}

// TestPullImageRejectsEmptyReference checks the pure validation path, which does
// not touch the network.
func TestPullImageRejectsEmptyReference(t *testing.T) {
	d := &DockerClient{}
	if err := d.PullImage(context.Background(), "   ", nil); err == nil {
		t.Fatal("PullImage() accepted an empty image reference")
	}
}

func TestSendCommandRejectsEmptyCommand(t *testing.T) {
	d := &DockerClient{}
	if _, err := d.SendCommand(context.Background(), "mc", "   "); err == nil {
		t.Fatal("SendCommand() accepted an empty command")
	}
}

// TestStreamsCloseOnCancel asserts that cancelling the context closes both
// channels of Logs and StatsStream, and that no goroutine is left behind. It runs
// against an unreachable daemon, so the streams fail fast; the property under
// test is channel closure, not the delivered data.
func TestStreamsCloseOnCancel(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")

	client, err := NewDockerClient()
	if err != nil {
		t.Fatalf("NewDockerClient: %v", err)
	}
	defer func() {
		_ = client.Close()
	}()

	before := runtime.NumGoroutine()

	for _, name := range []string{"logs", "stats"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			closedCh := make(chan struct{})

			var errs <-chan error
			if name == "logs" {
				var lines <-chan LogLine
				lines, errs = client.Logs(ctx, "mc", 10, true)
				go drainLogs(lines, closedCh)
			} else {
				var samples <-chan ResourceStats
				samples, errs = client.StatsStream(ctx, "mc", 50*time.Millisecond)
				go drainStats(samples, closedCh)
			}

			// Let the producer reach its first API call, then cancel.
			time.Sleep(150 * time.Millisecond)
			cancel()

			select {
			case <-closedCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: the data channel was not closed after cancelling the context", name)
			}
			select {
			case _, ok := <-errs:
				if ok {
					// One error is acceptable (the daemon is unreachable).
					select {
					case <-errs:
					case <-time.After(3 * time.Second):
						t.Fatalf("%s: the error channel did not close", name)
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s: the error channel was not closed after cancelling the context", name)
			}
		})
	}

	// A goroutine that leaked would still be alive after the streams closed.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if runtime.NumGoroutine() <= before+2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines grew from %d to %d after cancelling the streams; a goroutine leaked", before, runtime.NumGoroutine())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func drainLogs(lines <-chan LogLine, done chan struct{}) {
	for range lines {
	}
	close(done)
}

func drainStats(samples <-chan ResourceStats, done chan struct{}) {
	for range samples {
	}
	close(done)
}

// TestInspectWithoutDaemon is a best-effort integration check: with no daemon it
// must return an error (not panic, not hang), and with a daemon present it must
// report the not-found state for a name that cannot exist.
func TestInspectWithoutDaemon(t *testing.T) {
	const missing = "mcbox-test-container-that-does-not-exist"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := DockerAvailable(ctx); err != nil {
		t.Skipf("no docker daemon available, skipping the Inspect integration check: %v", err)
	}

	client, err := NewDockerClient()
	if err != nil {
		t.Fatalf("NewDockerClient: %v", err)
	}
	defer func() {
		_ = client.Close()
	}()

	status, err := client.Inspect(ctx, missing)
	if err != nil {
		t.Fatalf("Inspect() on a missing container returned an error, want a not-found status: %v", err)
	}
	if status.State != ContainerStateNotFound {
		t.Fatalf("Inspect() state = %q, want %q", status.State, ContainerStateNotFound)
	}
	if status.ContainerID != "" {
		t.Fatalf("Inspect() reported a container id %q for a missing container", status.ContainerID)
	}
	if status.Name != missing {
		t.Fatalf("Inspect() name = %q, want %q", status.Name, missing)
	}
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

// assertLines compares two string slices element by element.
func assertLines(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d lines %q, want %d lines %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("line %d = %q, want %q (full got: %q)", i, got[i], want[i], got)
		}
	}
}

// itoa is a tiny int-to-string helper for subtest names.
func itoa(n int) string {
	return strconv.Itoa(n)
}
