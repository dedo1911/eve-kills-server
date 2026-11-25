package config

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// MemoryLimitRatio is the share of the container memory limit given to the
// Go runtime. The rest covers what the runtime does not count: kernel
// socket buffers and other memory charged to the cgroup.
const MemoryLimitRatio = 0.85

// SetMemoryLimit gives the Go runtime a soft memory limit derived from the
// container's cgroup limit, unless GOMEMLIMIT is set (GOMEMLIMIT=off turns
// it off). Without a limit the garbage collector lets the heap grow to
// twice the live data and knows nothing of the container: a cache that
// fills half the container is then enough for an OOM kill.
//
// It returns the limit in effect and where it came from: "GOMEMLIMIT",
// "cgroup", or "" when there is none.
func SetMemoryLimit() (int64, string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return debug.SetMemoryLimit(-1), "GOMEMLIMIT"
	}
	limit, ok := cgroupMemoryLimit("/sys/fs/cgroup")
	if !ok {
		return 0, ""
	}
	l := int64(float64(limit) * MemoryLimitRatio)
	debug.SetMemoryLimit(l)
	return l, "cgroup"
}

// cgroupMemoryLimit reads the memory limit under a cgroup mount: memory.max
// for cgroup v2, memory/memory.limit_in_bytes for v1. ok is false when there
// is no limit or no cgroup.
func cgroupMemoryLimit(root string) (limit int64, ok bool) {
	for _, f := range []string{"memory.max", filepath.Join("memory", "memory.limit_in_bytes")} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue
		}
		v := strings.TrimSpace(string(b))
		if v == "max" {
			return 0, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		// cgroup v1 reports "no limit" as a huge page-aligned number.
		if err != nil || n <= 0 || n >= 1<<60 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}
