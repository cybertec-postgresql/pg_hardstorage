// Package memlimit sets the Go runtime's soft memory limit from the
// cgroup memory limit the process runs under.
//
// The Go runtime follows the cgroup CPU limit (GOMAXPROCS, Go 1.25+)
// but not the memory limit: without GOMEMLIMIT the garbage collector
// lets the heap grow to twice the live set before collecting, so a
// process in a tight container is OOM-killed while most of its heap is
// garbage. A backup of a 755 MB database peaks at 273 MiB RSS
// uncapped and is killed under a 128 MB limit; with the soft limit at
// 75 % of the cgroup limit it finishes at about 99 MiB.
//
// An explicit GOMEMLIMIT in the environment (including "off") always
// wins; this package then does nothing.
package memlimit

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// Fraction of the cgroup limit used as the soft limit. The rest is
// headroom for non-heap memory (goroutine stacks, cgo, page cache
// charged to the cgroup, runtime overhead).
const Fraction = 0.75

// Result describes what Apply did.
type Result struct {
	CgroupLimit int64  // bytes; 0 when no limit was found
	Set         int64  // soft limit applied in bytes; 0 when none
	Reason      string // "env", "no-limit", "applied"
}

// fs abstracts the files read, for tests.
type fs struct {
	root     string // prefix for /sys/fs/cgroup and /proc paths
	getenv   func(string) (string, bool)
	setLimit func(int64) int64
}

// Apply sets the soft memory limit from the cgroup limit unless
// GOMEMLIMIT is set. It never fails: any read error means "no limit".
func Apply() Result {
	return fs{root: "/", getenv: os.LookupEnv, setLimit: debug.SetMemoryLimit}.apply()
}

func (f fs) apply() Result {
	if _, ok := f.getenv("GOMEMLIMIT"); ok {
		return Result{Reason: "env"}
	}
	limit := f.cgroupLimit()
	if limit <= 0 {
		return Result{Reason: "no-limit"}
	}
	soft := int64(float64(limit) * Fraction)
	f.setLimit(soft)
	return Result{CgroupLimit: limit, Set: soft, Reason: "applied"}
}

// cgroupLimit returns the tightest memory limit on the process's cgroup
// path (v2: memory.max up the hierarchy; v1: memory.limit_in_bytes),
// or 0 when there is none.
func (f fs) cgroupLimit() int64 {
	var best int64
	consider := func(v int64) {
		if v > 0 && (best == 0 || v < best) {
			best = v
		}
	}
	v2, v1 := f.selfCgroups()
	base := filepath.Join(f.root, "sys/fs/cgroup")

	// cgroup v2. Inside a container with a private cgroup namespace the
	// process path is "/", and the limit sits at the mount root. On a
	// host (systemd unit with MemoryMax=) it sits on the unit's path or a
	// parent, so walk up to the root.
	if v2 != "" {
		for p := filepath.Clean("/" + v2); ; p = filepath.Dir(p) {
			consider(readLimit(filepath.Join(base, p, "memory.max")))
			if p == "/" {
				break
			}
		}
	}
	// cgroup v1 memory controller.
	if v1 != "" {
		for p := filepath.Clean("/" + v1); ; p = filepath.Dir(p) {
			consider(readLimit(filepath.Join(base, "memory", p, "memory.limit_in_bytes")))
			if p == "/" {
				break
			}
		}
	} else if v2 == "" {
		// /proc/self/cgroup unreadable: try the mount roots directly.
		consider(readLimit(filepath.Join(base, "memory.max")))
		consider(readLimit(filepath.Join(base, "memory", "memory.limit_in_bytes")))
	}
	return best
}

// selfCgroups returns the process's cgroup v2 path and cgroup v1
// memory-controller path from /proc/self/cgroup.
func (f fs) selfCgroups() (v2, v1 string) {
	fh, err := os.Open(filepath.Join(f.root, "proc/self/cgroup"))
	if err != nil {
		return "", ""
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		// hierarchy-ID:controller-list:cgroup-path
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2 = parts[2]
			continue
		}
		for _, c := range strings.Split(parts[1], ",") {
			if c == "memory" {
				v1 = parts[2]
			}
		}
	}
	return v2, v1
}

// readLimit parses a cgroup limit file. "max", absent files and the v1
// "unlimited" sentinel (a huge page-aligned number) all mean no limit.
func readLimit(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "" || s == "max" {
		return 0
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	// cgroup v1 reports "no limit" as PAGE_COUNTER_MAX * page size,
	// e.g. 9223372036854771712. Anything at or above 2^62 is not a real
	// limit.
	if v >= math.MaxInt64/2 {
		return 0
	}
	return v
}
