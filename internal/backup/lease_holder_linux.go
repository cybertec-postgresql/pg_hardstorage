//go:build linux

package backup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	selfIdentityOnce sync.Once
	selfIdentity     procIdentity
	selfIdentityOK   bool
)

// systemHolderProbe is the real /proc-backed probe. The acquirer's own
// identity is computed once per process.
func systemHolderProbe() holderProbe {
	selfIdentityOnce.Do(func() {
		selfIdentity, selfIdentityOK = readSelfIdentity()
	})
	return holderProbe{self: selfIdentity, selfOK: selfIdentityOK, stat: procStat}
}

func readSelfIdentity() (procIdentity, bool) {
	host := leaseHostname()
	if host == "unknown-host" {
		return procIdentity{}, false
	}
	pid := os.Getpid()
	// /proc/self must be OUR /proc: a /proc mounted from another PID
	// namespace would make every PID lookup meaningless.
	st, err := procStat(pid)
	if err != nil || !st.Exists {
		return procIdentity{}, false
	}
	if link, err := os.Readlink("/proc/self"); err != nil || link != strconv.Itoa(pid) {
		return procIdentity{}, false
	}
	ns, err := pidNamespaceInode("/proc/self/ns/pid")
	if err != nil {
		return procIdentity{}, false
	}
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return procIdentity{}, false
	}
	boot := strings.TrimSpace(string(raw))
	if boot == "" || strings.ContainsAny(boot, "/ ") {
		return procIdentity{}, false
	}
	return procIdentity{Host: host, PID: pid, Start: st.Start, Boot: boot, PidNS: ns}, true
}

// pidNamespaceInode parses the "pid:[4026531836]" link target.
func pidNamespaceInode(path string) (uint64, error) {
	link, err := os.Readlink(path)
	if err != nil {
		return 0, err
	}
	if !strings.HasPrefix(link, "pid:[") || !strings.HasSuffix(link, "]") {
		return 0, fmt.Errorf("unexpected pid namespace link %q", link)
	}
	return strconv.ParseUint(link[len("pid:["):len(link)-1], 10, 64)
}

// procStat reads /proc/<pid>/stat. Only ENOENT means "does not exist";
// every other failure is an error (= cannot tell).
func procStat(pid int) (procStatus, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return procStatus{Exists: false}, nil
		}
		return procStatus{}, err
	}
	return parseProcStat(pid, string(raw))
}

// parseProcStat extracts state and starttime. comm (field 2) may
// contain spaces and parentheses, so fields are counted from the LAST
// ')'. After it: field 3 (state) is index 0, field 22 (starttime) is
// index 19.
func parseProcStat(pid int, s string) (procStatus, error) {
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procStatus{}, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return procStatus{}, fmt.Errorf("short /proc/%d/stat", pid)
	}
	start, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return procStatus{}, fmt.Errorf("parse starttime in /proc/%d/stat: %w", pid, err)
	}
	st := procStatus{Exists: true, Start: start}
	if f[0] == "Z" || f[0] == "X" {
		// A zombie thread-group leader can still have live threads;
		// only call it inert when it is the last task standing.
		if tasks, terr := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid)); terr == nil && len(tasks) <= 1 {
			st.ZombieOnly = true
		}
	}
	return st, nil
}
