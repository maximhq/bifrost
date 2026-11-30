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
	"path"
	"path/filepath"
	"runtime/debug"
	"runtime/metrics"
	"slices"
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
// trying the limit of the process's cgroup first, then GOMEMLIMIT, then the host's total memory. It returns 0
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

// readCgroupV2Limit reads memory.max for the process's cgroup v2 group; "max" means unlimited.
func readCgroupV2Limit(root string) (int64, bool) {
	return cgroupLimit(root, "sys/fs/cgroup", "memory.max", cgroupPath(root, true), func(s string) (int64, bool) {
		if s == "" || s == "max" {
			return 0, false
		}
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil && v > 0
	})
}

// readCgroupV1Limit reads memory.limit_in_bytes for the process's cgroup v1 memory group.
func readCgroupV1Limit(root string) (int64, bool) {
	return cgroupLimit(root, "sys/fs/cgroup/memory", "memory.limit_in_bytes", cgroupPath(root, false), func(s string) (int64, bool) {
		v, err := strconv.ParseInt(s, 10, 64)
		return v, err == nil && v > 0 && v < cgroupV1Unlimited
	})
}

// cgroupLimit returns the smallest limit in file from the process's cgroup up to the mount root,
// since a limit at any level bounds every group below it: a systemd unit's MemoryMax sits below
// the root on a host. A level whose directory is missing is skipped, so a container that mounts
// only its own cgroup, under a path the host named, reads its limit at the mount root. parse
// reports whether a file's trimmed contents are a limit.
func cgroupLimit(root, mount, file, cgroup string, parse func(string) (int64, bool)) (int64, bool) {
	var limit int64
	found := false
	for dir := cgroup; ; dir = path.Dir(dir) {
		if raw, err := os.ReadFile(filepath.Join(root, mount, filepath.FromSlash(dir), file)); err == nil {
			if v, ok := parse(strings.TrimSpace(string(raw))); ok && (!found || v < limit) {
				limit, found = v, true
			}
		}
		if dir == "/" {
			return limit, found
		}
	}
}

// cgroupPath returns the process's cgroup from /proc/self/cgroup: the cgroup v2 entry when v2 is
// set, else the cgroup v1 entry holding the memory controller. The path is cleaned as an absolute
// path, so it never leaves the mount, and it is "/" when the file or entry is missing.
func cgroupPath(root string, v2 bool) string {
	raw, err := os.ReadFile(filepath.Join(root, "proc/self/cgroup"))
	if err != nil {
		return "/"
	}
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if v2 && parts[0] == "0" && parts[1] == "" {
			return path.Clean("/" + parts[2])
		}
		if !v2 && slices.Contains(strings.Split(parts[1], ","), "memory") {
			return path.Clean("/" + parts[2])
		}
	}
	return "/"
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
