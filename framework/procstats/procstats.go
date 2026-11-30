// Package procstats reads the running process's memory: resident memory, the Go heap in use and
// the memory limit the process runs under. It uses only the standard library, reads the runtime
// through runtime/metrics so it never stops the world, and takes a filesystem root for /proc and
// /sys/fs/cgroup so tests can point it at fixture files.
package procstats

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
)

// Memory limit sources, reported with each reading so a container limit can be told from a
// host-wide fallback.
const (
	LimitSourceCgroupV2    = "cgroup_v2"
	LimitSourceCgroupV1    = "cgroup_v1"
	LimitSourceGoMemLimit  = "gomemlimit"
	LimitSourceHost        = "host"
	LimitSourceUnsupported = "unsupported"
)

// cgroupV1Unlimited is the smallest value cgroup v1 reports for "no limit" (it reports a page
// aligned near-MaxInt64); anything at or above it is treated as unlimited.
const cgroupV1Unlimited = int64(1) << 62

// Memory is one reading of the process's memory.
type Memory struct {
	// RSSBytes is resident memory, or the Go runtime's total mapped memory where /proc is
	// unavailable.
	RSSBytes int64
	// HeapInuseBytes is the Go heap in use: live objects plus fragmentation.
	HeapInuseBytes int64
	// LimitBytes is the memory the process may use, 0 when unknown.
	LimitBytes int64
	// LimitSource names where LimitBytes came from, one of the LimitSource constants.
	LimitSource string
}

// ReadMemory reads the process's memory. root is the filesystem root ("/" in production). Where
// /proc is unavailable (macOS), the Go runtime's total mapped memory stands in for resident
// memory: it misses non-Go allocations but tracks a Go leak.
func ReadMemory(root string) Memory {
	limit, source := DetectMemoryLimit(root)
	samples := readRuntimeMetrics()
	rss, ok := readRSS(root)
	if !ok {
		rss = int64(metricUint(samples[3]))
	}
	return Memory{
		RSSBytes:       rss,
		HeapInuseBytes: int64(metricUint(samples[1]) + metricUint(samples[2])),
		LimitBytes:     limit,
		LimitSource:    source,
	}
}

// ReadRuntime returns the goroutine count and the Go heap in use.
func ReadRuntime() (goroutines int, heapInuseBytes int64) {
	samples := readRuntimeMetrics()
	return int(metricUint(samples[0])), int64(metricUint(samples[1]) + metricUint(samples[2]))
}

// DetectMemoryLimit returns the memory this process may use and where that figure came from,
// trying the container limit first, then GOMEMLIMIT, then the host's total memory. It returns 0
// and LimitSourceUnsupported when nothing is known.
func DetectMemoryLimit(root string) (int64, string) {
	if v, ok := readCgroupV2Limit(root); ok {
		return v, LimitSourceCgroupV2
	}
	if v, ok := readCgroupV1Limit(root); ok {
		return v, LimitSourceCgroupV1
	}
	if v := debug.SetMemoryLimit(-1); v > 0 && v != math.MaxInt64 {
		return v, LimitSourceGoMemLimit
	}
	if v, ok := readHostMemTotal(root); ok {
		return v, LimitSourceHost
	}
	return 0, LimitSourceUnsupported
}

// readCgroupV2Limit reads memory.max at the cgroup v2 mount; "max" means unlimited.
func readCgroupV2Limit(root string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "sys/fs/cgroup/memory.max"))
	if err != nil {
		return 0, false
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "max" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// readCgroupV1Limit reads memory.limit_in_bytes at the cgroup v1 memory controller.
func readCgroupV1Limit(root string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "sys/fs/cgroup/memory/memory.limit_in_bytes"))
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || v <= 0 || v >= cgroupV1Unlimited {
		return 0, false
	}
	return v, true
}

// readHostMemTotal reads MemTotal from /proc/meminfo, reported in kB.
func readHostMemTotal(root string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "proc/meminfo"))
	if err != nil {
		return 0, false
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, false
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || kb <= 0 {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}

// readRSS reads the resident set size from /proc/self/statm (second field, in pages).
func readRSS(root string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(root, "proc/self/statm"))
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages < 0 {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

// runtimeMetricNames are read with runtime/metrics, which unlike runtime.ReadMemStats does not
// stop the world. ReadMemory and ReadRuntime index the samples in this order.
var runtimeMetricNames = []string{
	"/sched/goroutines:goroutines",
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/unused:bytes",
	"/memory/classes/total:bytes",
}

// readRuntimeMetrics reads runtimeMetricNames in one call.
func readRuntimeMetrics() []metrics.Sample {
	samples := make([]metrics.Sample, len(runtimeMetricNames))
	for i, name := range runtimeMetricNames {
		samples[i].Name = name
	}
	metrics.Read(samples)
	return samples
}

// metricUint returns a runtime metric's value, or 0 when this Go version does not report it.
func metricUint(s metrics.Sample) uint64 {
	if s.Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s.Value.Uint64()
}
