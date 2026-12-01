//go:build linux

package backup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestParseProcStat(t *testing.T) {
	line := "1234 (we ird) (comm)) S 1 1234 1234 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 3 0 987654 1000 10 18446744073709551615"
	st, err := parseProcStat(1234, line)
	if err != nil || !st.Exists || st.Start != 987654 || st.ZombieOnly {
		t.Fatalf("got %+v, %v", st, err)
	}
	if _, err := parseProcStat(1, "garbage"); err == nil {
		t.Fatal("malformed stat accepted")
	}
}

func TestSystemHolderProbe_SelfIdentity(t *testing.T) {
	p := systemHolderProbe()
	if !p.selfOK {
		t.Skip("this environment cannot identify its own process (no usable /proc)")
	}
	if p.self.PID != os.Getpid() {
		t.Fatalf("self pid %d, want %d", p.self.PID, os.Getpid())
	}
	if got, ok := parseOwnerIdentity(defaultLeaseOwner()); !ok || got != p.self {
		t.Fatalf("defaultLeaseOwner() = %q does not round-trip to self %+v", defaultLeaseOwner(), p.self)
	}
	if dead, _ := p.holderGone(defaultLeaseOwner()); dead {
		t.Fatal("our own lease judged dead")
	}
}

// Real processes: a lease held by a running child is refused; after the
// child is SIGKILLed (and reaped), the next acquire takes it over at
// once, long before the TTL.
func TestLease_RealKilledHolderTakenOver(t *testing.T) {
	p := systemHolderProbe()
	if !p.selfOK {
		t.Skip("this environment cannot identify its own process (no usable /proc)")
	}
	child := exec.Command("sleep", "300")
	if err := child.Start(); err != nil {
		t.Skipf("cannot start child: %v", err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	st, err := procStat(child.Process.Pid)
	if err != nil || !st.Exists {
		t.Fatalf("stat child: %+v %v", st, err)
	}
	holder := p.self
	holder.PID, holder.Start = child.Process.Pid, st.Start

	ctx := context.Background()
	sp := newLeaseSP(t)
	if _, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{Owner: holder.ownerString(), settle: time.Millisecond}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{settle: time.Millisecond}); !errors.Is(err, ErrBackupInProgress) {
		t.Fatalf("live holder: got %v, want ErrBackupInProgress", err)
	}
	if err := child.Process.Signal(os.Kill); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	l, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{settle: time.Millisecond})
	if err != nil {
		t.Fatalf("after SIGKILL: %v", err)
	}
	if rc := l.Reclaimed(); rc == nil || !rc.HolderDead {
		t.Fatalf("Reclaimed() = %+v, want HolderDead", rc)
	}
}
