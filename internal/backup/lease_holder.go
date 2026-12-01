// lease_holder.go — recognising a lease whose holder is provably dead.
//
// A backup that is SIGKILLed (OOM killer, `kill -9`, container
// eviction) never runs Release, so its lease used to block every later
// backup of the deployment for the full TTL (15 minutes) with
// "another backup is already in progress" — even though the acquirer
// was on the very same machine and could see the holder was gone.
//
// The fix needs no new lease field. The default Owner string is
// extended from "<host>/pid-<pid>" to
//
//	<host>/pid-<pid>/start-<ticks>/boot-<boot_id>/pidns-<inode>
//
// Owner has always been an opaque string to every reader (displayed,
// compared for equality as part of the fencing token, hashed into the
// break-claim key), so old binaries handle the longer form unchanged.
//
// An acquirer may treat such a lease as stale before its TTL only when
// ALL of these hold:
//
//   - the owner parses as the extended form (old-format or custom
//     owners never qualify — they fall back to TTL expiry);
//   - host name, kernel boot_id and PID namespace all equal the
//     acquirer's own — i.e. the holder's PID is meaningful in the
//     acquirer's /proc. boot_id distinguishes machines (and reboots)
//     that share a host name; the PID-namespace inode distinguishes
//     containers that share a host name and a kernel;
//   - /proc/<pid> is gone, or exists but with a different start time
//     (the PID was reused), or is a zombie with no live thread.
//
// Anything else — a different host, an unreadable /proc, a live
// process, an error of any kind — is "not provably dead" and the
// lease stays live until it expires, exactly as before. A false
// "dead" would let two backups run at once, so every doubt resolves
// to "alive".
//
// The takeover itself goes through the normal stale-break path
// (recheck → grant-keyed break claim → overwrite → settle-verify), so
// it is exactly as exclusive against concurrent reclaimers as a
// TTL-expiry takeover.
package backup

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// procIdentity pins one process instance on one kernel.
type procIdentity struct {
	Host  string
	PID   int
	Start uint64 // /proc/<pid>/stat field 22 (starttime, clock ticks since boot)
	Boot  string // /proc/sys/kernel/random/boot_id
	PidNS uint64 // inode of /proc/<pid>/ns/pid
}

// ownerString renders the extended owner form. It always begins with
// the historical "<host>/pid-<pid>" so a human reading an error or the
// repo sees what they always saw.
func (id procIdentity) ownerString() string {
	return fmt.Sprintf("%s/pid-%d/start-%d/boot-%s/pidns-%d", id.Host, id.PID, id.Start, id.Boot, id.PidNS)
}

// parseOwnerIdentity reverses ownerString. ok=false for anything that
// is not exactly the extended form (old "<host>/pid-<pid>", custom
// owners), which callers must treat as "cannot judge".
func parseOwnerIdentity(owner string) (procIdentity, bool) {
	parts := strings.Split(owner, "/")
	if len(parts) != 5 || parts[0] == "" {
		return procIdentity{}, false
	}
	field := func(s, prefix string) (string, bool) {
		if !strings.HasPrefix(s, prefix) || len(s) == len(prefix) {
			return "", false
		}
		return s[len(prefix):], true
	}
	pidS, ok1 := field(parts[1], "pid-")
	startS, ok2 := field(parts[2], "start-")
	boot, ok3 := field(parts[3], "boot-")
	nsS, ok4 := field(parts[4], "pidns-")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return procIdentity{}, false
	}
	pid, err := strconv.Atoi(pidS)
	if err != nil || pid <= 0 {
		return procIdentity{}, false
	}
	start, err := strconv.ParseUint(startS, 10, 64)
	if err != nil {
		return procIdentity{}, false
	}
	ns, err := strconv.ParseUint(nsS, 10, 64)
	if err != nil || ns == 0 {
		return procIdentity{}, false
	}
	return procIdentity{Host: parts[0], PID: pid, Start: start, Boot: boot, PidNS: ns}, true
}

// procStatus is what a probe learns about one PID.
type procStatus struct {
	Exists bool
	Start  uint64
	// ZombieOnly: the process is a zombie (state Z/X) and has no
	// thread left that could still execute — it can never write again.
	ZombieOnly bool
}

// holderProbe answers liveness questions about processes on THIS host.
type holderProbe struct {
	// self is the acquirer's own identity; ok=false disables takeover
	// entirely (non-Linux, /proc unreadable, foreign /proc mount ...).
	self   procIdentity
	selfOK bool
	// stat inspects pid in the acquirer's PID namespace. An error means
	// "could not tell" and must never be read as "dead".
	stat func(pid int) (procStatus, error)
}

// holderGone reports whether the lease holder named by owner is
// provably dead, and why. See the file comment for the rules; every
// uncertain case returns false.
func (p holderProbe) holderGone(owner string) (bool, string) {
	if !p.selfOK || p.stat == nil {
		return false, ""
	}
	h, ok := parseOwnerIdentity(owner)
	if !ok {
		return false, ""
	}
	if h.Host != p.self.Host || h.Boot != p.self.Boot || h.PidNS != p.self.PidNS {
		return false, "" // another machine, boot or container: its PIDs mean nothing here
	}
	if h.PID == p.self.PID && h.Start == p.self.Start {
		return false, "" // that is us — certainly alive
	}
	st, err := p.stat(h.PID)
	if err != nil {
		return false, ""
	}
	switch {
	case !st.Exists:
		return true, fmt.Sprintf("holder process %d no longer exists on this host", h.PID)
	case st.Start != h.Start:
		return true, fmt.Sprintf("holder process %d no longer exists on this host (PID reused by a newer process)", h.PID)
	case st.ZombieOnly:
		return true, fmt.Sprintf("holder process %d has exited (zombie) on this host", h.PID)
	}
	return false, ""
}

// defaultLeaseOwner is the owner recorded when LeaseOptions.Owner is
// empty: the extended, takeover-capable form when this process can
// identify itself, else the historical "<host>/pid-<pid>".
func defaultLeaseOwner() string { return systemHolderProbe().defaultOwner() }

func (p holderProbe) defaultOwner() string {
	if p.selfOK {
		return p.self.ownerString()
	}
	return fmt.Sprintf("%s/pid-%d", leaseHostname(), os.Getpid())
}

func leaseHostname() string {
	host, err := os.Hostname()
	if err != nil || host == "" || strings.Contains(host, "/") {
		return "unknown-host"
	}
	return host
}
