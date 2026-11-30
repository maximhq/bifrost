package procstats

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
)

// writeFile creates a file under root, making parent directories.
func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// withNoGoMemLimit clears GOMEMLIMIT for the test so the host fallback is reachable.
func withNoGoMemLimit(t *testing.T) {
	prev := debug.SetMemoryLimit(math.MaxInt64)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
}

// TestDetectMemoryLimitOrder checks each source in priority order.
func TestDetectMemoryLimitOrder(t *testing.T) {
	withNoGoMemLimit(t)

	root := t.TempDir()
	writeFile(t, root, "sys/fs/cgroup/memory.max", "2147483648\n")
	writeFile(t, root, "sys/fs/cgroup/memory/memory.limit_in_bytes", "1073741824\n")
	writeFile(t, root, "proc/meminfo", "MemTotal:       16384000 kB\nMemFree: 1 kB\n")
	if v, src := DetectMemoryLimit(root); v != 2147483648 || src != LimitSourceCgroupV2 {
		t.Fatalf("cgroup v2: got %d %s", v, src)
	}

	writeFile(t, root, "sys/fs/cgroup/memory.max", "max\n")
	if v, src := DetectMemoryLimit(root); v != 1073741824 || src != LimitSourceCgroupV1 {
		t.Fatalf("cgroup v1: got %d %s", v, src)
	}

	writeFile(t, root, "sys/fs/cgroup/memory/memory.limit_in_bytes", "9223372036854771712\n")
	if v, src := DetectMemoryLimit(root); v != 16384000*1024 || src != LimitSourceHost {
		t.Fatalf("host: got %d %s", v, src)
	}

	debug.SetMemoryLimit(512 << 20)
	if v, src := DetectMemoryLimit(root); v != 512<<20 || src != LimitSourceGoMemLimit {
		t.Fatalf("gomemlimit: got %d %s", v, src)
	}
}

// TestDetectMemoryLimitUnsupported checks that an empty root reports no limit.
func TestDetectMemoryLimitUnsupported(t *testing.T) {
	withNoGoMemLimit(t)
	if v, src := DetectMemoryLimit(t.TempDir()); v != 0 || src != LimitSourceUnsupported {
		t.Fatalf("got %d %s", v, src)
	}
}

// TestReadRSS checks the statm parse.
func TestReadRSS(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "proc/self/statm", "1000 250 30 4 0 50 0\n")
	v, ok := readRSS(root)
	if !ok || v != 250*int64(os.Getpagesize()) {
		t.Fatalf("got %d %v", v, ok)
	}
}

// TestReadMemoryFallsBackToRuntimeTotal checks that without /proc the reading still reports the
// memory the Go runtime has mapped, and the heap in use, rather than zero.
func TestReadMemoryFallsBackToRuntimeTotal(t *testing.T) {
	withNoGoMemLimit(t)
	root := t.TempDir()
	writeFile(t, root, "sys/fs/cgroup/memory.max", "4294967296\n")
	m := ReadMemory(root)
	if m.RSSBytes <= 0 || m.HeapInuseBytes <= 0 {
		t.Fatalf("got rss %d heap %d, want both above zero", m.RSSBytes, m.HeapInuseBytes)
	}
	if m.LimitBytes != 4294967296 || m.LimitSource != LimitSourceCgroupV2 {
		t.Fatalf("got limit %d %s", m.LimitBytes, m.LimitSource)
	}
}

// TestDetectMemoryLimitReadsTheProcessCgroup checks that the limit comes from the process's own
// cgroup, found through /proc/self/cgroup, and every level above it up to the mount root, the
// smallest winning: a limit set below the mount root, such as a systemd unit's MemoryMax on a
// host, bounds the process. A container whose cgroup path is not under the mount reads the mount
// root, as it mounts its own cgroup there.
func TestDetectMemoryLimitReadsTheProcessCgroup(t *testing.T) {
	t.Run("cgroup v2 limit on the process's own cgroup", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "proc/self/cgroup", "0::/system.slice/bifrost.service\n")
		writeFile(t, root, "sys/fs/cgroup/system.slice/memory.max", "max\n")
		writeFile(t, root, "sys/fs/cgroup/system.slice/bifrost.service/memory.max", "1073741824\n")
		if v, src := DetectMemoryLimit(root); v != 1073741824 || src != LimitSourceCgroupV2 {
			t.Fatalf("got %d %s, want 1073741824 %s", v, src, LimitSourceCgroupV2)
		}
	})
	t.Run("cgroup v2 smaller limit on a parent", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "proc/self/cgroup", "0::/system.slice/bifrost.service\n")
		writeFile(t, root, "sys/fs/cgroup/system.slice/memory.max", "536870912\n")
		writeFile(t, root, "sys/fs/cgroup/system.slice/bifrost.service/memory.max", "1073741824\n")
		if v, src := DetectMemoryLimit(root); v != 536870912 || src != LimitSourceCgroupV2 {
			t.Fatalf("got %d %s, want 536870912 %s", v, src, LimitSourceCgroupV2)
		}
	})
	t.Run("cgroup v1 limit on the process's memory cgroup", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "proc/self/cgroup", "12:cpu,cpuacct:/system.slice/bifrost.service\n11:memory:/system.slice/bifrost.service\n")
		writeFile(t, root, "sys/fs/cgroup/memory/memory.limit_in_bytes", "9223372036854771712\n")
		writeFile(t, root, "sys/fs/cgroup/memory/system.slice/bifrost.service/memory.limit_in_bytes", "268435456\n")
		if v, src := DetectMemoryLimit(root); v != 268435456 || src != LimitSourceCgroupV1 {
			t.Fatalf("got %d %s, want 268435456 %s", v, src, LimitSourceCgroupV1)
		}
	})
	t.Run("container path not under the mount reads the mount root", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "proc/self/cgroup", "0::/kubepods/burstable/pod1/abc\n")
		writeFile(t, root, "sys/fs/cgroup/memory.max", "2147483648\n")
		if v, src := DetectMemoryLimit(root); v != 2147483648 || src != LimitSourceCgroupV2 {
			t.Fatalf("got %d %s, want 2147483648 %s", v, src, LimitSourceCgroupV2)
		}
	})
}
