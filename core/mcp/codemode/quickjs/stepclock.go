//go:build !tinygo && !wasm

package quickjs

import (
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// wallClockID marks a threadClock that reads wall time.
const wallClockID = -1

// wallAllowance is the wall time one unit of budget allows without a per-thread CPU clock: wall
// time includes waiting for a CPU, so a budget of one second allows three seconds of it.
const wallAllowance = 3

// wallEpoch anchors wallTime's monotonic readings.
var wallEpoch = time.Now()

// wallClock returns the wall clock.
func wallClock() threadClock { return threadClock{id: wallClockID} }

// wallTime returns monotonic wall time since wallEpoch divided by wallAllowance.
func wallTime() time.Duration { return time.Since(wallEpoch) / wallAllowance }

// computeSlotsPerCPU scripts may compute at once per GOMAXPROCS CPU, at most maxComputeSlots, under common
// pod pid limits a process cannot read; past that, locked threads would grow without bound, so scripts queue.
const computeSlotsPerCPU, maxComputeSlots = 64, 1024

// computeSlots bounds the OS threads computing scripts hold where threads are locked (lockThread), sized once at package
// load: a script computes only while it holds a slot, so runs waiting on tools hold none and executions are never capped.
var computeSlots = make(chan struct{}, computeSlotCapacity(runtime.GOMAXPROCS(0), pidLimit(os.ReadFile)))

// computeSlotCapacity is computeSlotsPerCPU per CPU, at most maxComputeSlots and at most half of a
// cgroup pid limit (pidsMax, 0 when none) so locked threads cannot exhaust it, and at least one.
func computeSlotCapacity(cpus, pidsMax int) int {
	slots := min(maxComputeSlots, computeSlotsPerCPU*cpus)
	if pidsMax > 0 {
		slots = min(slots, pidsMax/2)
	}
	return max(1, slots)
}

// pidLimit returns the smallest finite pids.max on the process's own cgroup and its ancestors up to
// the mount root, for the v2 hierarchy and the v1 pids controller named in /proc/self/cgroup, read
// through read; 0 when none is set or readable. A limit above the cgroup namespace root is not visible.
func pidLimit(read func(string) ([]byte, error)) int {
	data, _ := read("/proc/self/cgroup")
	limit := 0
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 || (fields[1] != "" && !slices.Contains(strings.Split(fields[1], ","), "pids")) {
			continue
		}
		mount := "/sys/fs/cgroup"
		if fields[1] != "" {
			mount += "/pids"
		}
		for dir := path.Join(mount, fields[2]); strings.HasPrefix(dir+"/", mount+"/"); dir = path.Dir(dir) {
			text, _ := read(dir + "/pids.max")
			if n, err := strconv.Atoi(strings.TrimSpace(string(text))); err == nil && n > 0 && (limit == 0 || n < limit) {
				limit = n
			}
			if dir == mount {
				break
			}
		}
	}
	return limit
}
