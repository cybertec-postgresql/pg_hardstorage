package backup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var testSelf = procIdentity{Host: "db-host-1", PID: 4242, Start: 777, Boot: "3f6c1d2e-0000-4000-8000-0123456789ab", PidNS: 4026531836}

// fakeProbe answers stat() from a table: pids absent from it do not exist.
func fakeProbe(procs map[int]procStatus, statErr error) *holderProbe {
	return &holderProbe{
		self:   testSelf,
		selfOK: true,
		stat: func(pid int) (procStatus, error) {
			if statErr != nil {
				return procStatus{}, statErr
			}
			return procs[pid], nil
		},
	}
}

func holderOwner(mut func(*procIdentity)) string {
	id := testSelf
	id.PID, id.Start = 1001, 5000
	if mut != nil {
		mut(&id)
	}
	return id.ownerString()
}

func TestParseOwnerIdentity(t *testing.T) {
	id := procIdentity{Host: "h.example", PID: 12, Start: 34, Boot: "b-1", PidNS: 56}
	got, ok := parseOwnerIdentity(id.ownerString())
	if !ok || got != id {
		t.Fatalf("round trip: got %+v ok=%v", got, ok)
	}
	if !strings.HasPrefix(id.ownerString(), "h.example/pid-12/") {
		t.Fatalf("owner must keep the historical prefix: %q", id.ownerString())
	}
	for _, bad := range []string{
		"", "h/pid-12", "gameday-crashed-agent", "H",
		"h/pid-x/start-1/boot-b/pidns-1", "h/pid-0/start-1/boot-b/pidns-1",
		"h/pid-1/start-/boot-b/pidns-1", "h/pid-1/start-1/boot-/pidns-1",
		"h/pid-1/start-1/boot-b/pidns-0", "/pid-1/start-1/boot-b/pidns-1",
		"h/pid-1/start-1/boot-b/pidns-1/extra", "h/pid-1/begin-1/boot-b/pidns-1",
	} {
		if _, ok := parseOwnerIdentity(bad); ok {
			t.Errorf("parseOwnerIdentity(%q) accepted", bad)
		}
	}
}

func TestHolderGone_Decision(t *testing.T) {
	alive := map[int]procStatus{1001: {Exists: true, Start: 5000}}
	cases := []struct {
		name  string
		owner string
		probe *holderProbe
		want  bool
	}{
		{"alive same start", holderOwner(nil), fakeProbe(alive, nil), false},
		{"process gone", holderOwner(nil), fakeProbe(nil, nil), true},
		{"pid reused", holderOwner(nil), fakeProbe(map[int]procStatus{1001: {Exists: true, Start: 9999}}, nil), true},
		{"zombie", holderOwner(nil), fakeProbe(map[int]procStatus{1001: {Exists: true, Start: 5000, ZombieOnly: true}}, nil), true},
		{"stat error is not death", holderOwner(nil), fakeProbe(nil, errors.New("EACCES")), false},
		{"other host", holderOwner(func(i *procIdentity) { i.Host = "db-host-2" }), fakeProbe(nil, nil), false},
		{"same name, other machine", holderOwner(func(i *procIdentity) { i.Boot = "other-boot" }), fakeProbe(nil, nil), false},
		{"same host, other container", holderOwner(func(i *procIdentity) { i.PidNS = 4026532000 }), fakeProbe(nil, nil), false},
		{"ourselves", testSelf.ownerString(), fakeProbe(nil, nil), false},
		{"legacy owner", "db-host-1/pid-1001", fakeProbe(nil, nil), false},
		{"custom owner", "agent-7", fakeProbe(nil, nil), false},
		{"probe disabled", holderOwner(nil), &holderProbe{}, false},
	}
	for _, c := range cases {
		got, why := c.probe.holderGone(c.owner)
		if got != c.want {
			t.Errorf("%s: holderGone=%v (%q), want %v", c.name, got, why, c.want)
		}
		if got && why == "" {
			t.Errorf("%s: dead verdict without a reason", c.name)
		}
	}
}

// seedLease writes a live (unexpired) lease for owner, as a holder that
// then crashed would have left it.
func seedLease(t *testing.T, ctx context.Context, l *Lease, owner string, clk *fakeClock) leaseBody {
	t.Helper()
	b := l.freshBody(owner)
	if err := l.put(ctx, b, true); err != nil {
		t.Fatalf("seed lease: %v", err)
	}
	return b
}

func TestLease_DeadHolderTakenOverBeforeExpiry(t *testing.T) {
	ctx := context.Background()
	sp := newLeaseSP(t)
	clk := newClock()
	seeder := &Lease{sp: sp, deployment: "db1", ttl: 15 * time.Minute, now: clk.now}
	victim := seedLease(t, ctx, seeder, holderOwner(nil), clk)
	clk.advance(time.Minute) // well inside the TTL

	l, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{
		now: clk.now, settle: time.Millisecond, probe: fakeProbe(nil, nil),
	})
	if err != nil {
		t.Fatalf("acquire over a dead holder's lease: %v", err)
	}
	rc := l.Reclaimed()
	if rc == nil || !rc.HolderDead || rc.PreviousOwner != victim.Owner || !rc.PreviousAcquiredAt.Equal(victim.AcquiredAt) {
		t.Fatalf("Reclaimed() = %+v, want HolderDead takeover of %q", rc, victim.Owner)
	}
	cur, err := readLeaseBody(ctx, sp, "db1")
	if err != nil || cur.Owner != testSelf.ownerString() {
		t.Fatalf("stored owner = %q (%v), want ours", cur.Owner, err)
	}
	// The break went through the grant-keyed claim like any other.
	if _, err := sp.Stat(ctx, breakClaimKey("db1", victim)); err != nil {
		t.Fatalf("break claim missing: %v", err)
	}
}

func TestLease_LiveOrUnprovableHolderNotTakenOver(t *testing.T) {
	cases := map[string]struct {
		owner string
		probe *holderProbe
	}{
		"alive":          {holderOwner(nil), fakeProbe(map[int]procStatus{1001: {Exists: true, Start: 5000}}, nil)},
		"other host":     {holderOwner(func(i *procIdentity) { i.Host = "elsewhere" }), fakeProbe(nil, nil)},
		"other boot":     {holderOwner(func(i *procIdentity) { i.Boot = "x" }), fakeProbe(nil, nil)},
		"other pidns":    {holderOwner(func(i *procIdentity) { i.PidNS = 1 }), fakeProbe(nil, nil)},
		"probe error":    {holderOwner(nil), fakeProbe(nil, errors.New("boom"))},
		"legacy owner":   {"db-host-1/pid-1001", fakeProbe(nil, nil)},
		"no self ident.": {holderOwner(nil), &holderProbe{}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sp := newLeaseSP(t)
			clk := newClock()
			seeder := &Lease{sp: sp, deployment: "db1", ttl: 15 * time.Minute, now: clk.now}
			seedLease(t, ctx, seeder, c.owner, clk)
			clk.advance(time.Minute)
			_, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{
				now: clk.now, settle: time.Millisecond, probe: c.probe,
			})
			if !errors.Is(err, ErrBackupInProgress) {
				t.Fatalf("got %v, want ErrBackupInProgress", err)
			}
			if !strings.Contains(err.Error(), backupLeaseKey("db1")) {
				t.Fatalf("error does not tell the operator which object to clear: %v", err)
			}
			cur, _ := readLeaseBody(ctx, sp, "db1")
			if cur.Owner != c.owner {
				t.Fatalf("lease was overwritten: owner %q", cur.Owner)
			}
			// Still reclaimable the old way once it expires.
			clk.advance(15 * time.Minute)
			l, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{
				now: clk.now, settle: time.Millisecond, probe: c.probe,
			})
			if err != nil {
				t.Fatalf("after expiry: %v", err)
			}
			if rc := l.Reclaimed(); rc == nil || rc.HolderDead {
				t.Fatalf("after expiry Reclaimed() = %+v, want expiry takeover", rc)
			}
		})
	}
}

func TestLease_ReleasedSuccessionNotReportedAsReclaim(t *testing.T) {
	ctx := context.Background()
	sp := newLeaseSP(t)
	clk := newClock()
	opts := LeaseOptions{now: clk.now, settle: time.Millisecond, probe: fakeProbe(nil, nil)}
	a, err := AcquireBackupLease(ctx, sp, "db1", opts)
	if err != nil {
		t.Fatal(err)
	}
	if a.Reclaimed() != nil {
		t.Fatalf("fresh acquire reported a reclaim")
	}
	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Second)
	b, err := AcquireBackupLease(ctx, sp, "db1", opts)
	if err != nil {
		t.Fatal(err)
	}
	if b.Reclaimed() != nil {
		t.Fatalf("succession after release reported as reclaim: %+v", b.Reclaimed())
	}
}

// Two acquirers that both see the same dead holder: exactly one wins.
func TestLease_DeadHolderTakeoverIsExclusive(t *testing.T) {
	for i := 0; i < 20; i++ {
		ctx := context.Background()
		sp := newLeaseSP(t)
		clk := newClock()
		seeder := &Lease{sp: sp, deployment: "db1", ttl: 15 * time.Minute, now: clk.now}
		seedLease(t, ctx, seeder, holderOwner(nil), clk)
		res := make(chan error, 2)
		for _, who := range []string{"A", "B"} {
			go func() {
				_, err := AcquireBackupLease(ctx, sp, "db1", LeaseOptions{
					Owner: who, now: clk.now, settle: 5 * time.Millisecond, probe: fakeProbe(nil, nil),
				})
				res <- err
			}()
		}
		won := 0
		for range 2 {
			err := <-res
			switch {
			case err == nil:
				won++
			case !errors.Is(err, ErrBackupInProgress):
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if won != 1 {
			t.Fatalf("iteration %d: %d winners, want exactly 1", i, won)
		}
	}
}
