// purge_tombstoned.go — removes the manifests of soft-deleted backups
// whose tombstone has aged past the GC grace (issue #102).
package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
)

// PurgeTombstonedOptions tunes PurgeExpiredTombstones.
type PurgeTombstonedOptions struct {
	// Grace is the minimum tombstone age, judged by the marker object's
	// ModTime exactly as `repo gc` judges it: a younger tombstone (or
	// one whose age the backend does not report) is left alone, since
	// gc still counts that backup's chunks as live and `backup undelete`
	// can still bring it back. Zero or negative disables the grace,
	// matching repo.SweepOptions.TombstoneGrace.
	Grace time.Duration
	// Now overrides the clock (tests). Zero means time.Now().
	Now time.Time
	// DryRun reports what would be removed without deleting anything.
	DryRun bool
}

// PurgedBackup is one soft-deleted backup whose manifest objects were
// (or, in a dry run, would be) removed.
type PurgedBackup struct {
	Deployment string `json:"deployment"`
	BackupID   string `json:"backup_id"`
	// Objects is how many objects the purge removed (or would remove),
	// the replica copy and the tombstone marker included.
	Objects int `json:"objects"`
}

// PurgeTombstonedResult summarises one PurgeExpiredTombstones pass.
type PurgeTombstonedResult struct {
	Purged []PurgedBackup
	// SkippedHeld counts expired tombstones left in place because the
	// backup also carries a legal hold.
	SkippedHeld int
	// SkippedChain counts expired tombstones left in place because a
	// live incremental still names the backup as its ancestor.
	SkippedChain int
	// Failures holds one line per object that could not be deleted. The
	// backup stays tombstoned (the marker is deleted last), so the next
	// pass retries it.
	Failures []string
}

// purgeCandidate is one backup directory under manifests/<dep>/backups/.
type purgeCandidate struct {
	deployment, backupID string
	tombstone            *storage.ObjectInfo
	held                 bool
	others               []string // every other key in the directory
}

// PurgeExpiredTombstones deletes what a soft-deleted backup leaves in
// manifests/ once its tombstone is older than opts.Grace: the manifest,
// its replica under manifests/_replicas/, any other object in the
// backup's directory, and finally the tombstone itself.
//
// `repo gc` stops counting such a backup's chunks after the same grace
// and reclaims them, so past it the backup can no longer be restored or
// undeleted; without this pass its manifest stayed in the repository
// forever and kept showing up beside the live backups (#102).
//
// Order makes a crash at any point safe: the tombstone goes last, so a
// half-purged backup is still tombstoned and the next pass finishes it;
// the replica goes first, so no read can fall back to it while the
// primary is already gone.
//
// A backup is left alone when it is legally held, or when a live
// incremental descends from it (chain protection, as SoftDelete). A
// deployment whose live manifests cannot be read for that check is
// skipped entirely and reported in Failures.
func (ms *ManifestStore) PurgeExpiredTombstones(ctx context.Context, opts PurgeTombstonedOptions) (*PurgeTombstonedResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-opts.Grace)

	byDir := map[string]*purgeCandidate{}
	for info, err := range ms.sp.List(ctx, "manifests/") {
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// manifests/<dep>/backups/<id>/<object>
		parts := strings.SplitN(info.Key, "/", 5)
		if len(parts) != 5 || parts[2] != "backups" || parts[1] == "_replicas" ||
			parts[1] == "" || parts[3] == "" || parts[4] == "" {
			continue
		}
		dir := parts[1] + "/" + parts[3]
		c := byDir[dir]
		if c == nil {
			c = &purgeCandidate{deployment: parts[1], backupID: parts[3]}
			byDir[dir] = c
		}
		switch info.Key {
		case TombstonePath(c.deployment, c.backupID):
			ti := info
			c.tombstone = &ti
		case HoldPath(c.deployment, c.backupID):
			c.held = true
			c.others = append(c.others, info.Key)
		default:
			c.others = append(c.others, info.Key)
		}
	}

	res := &PurgeTombstonedResult{}
	due := map[string][]*purgeCandidate{} // deployment -> expired candidates
	for _, c := range byDir {
		t := c.tombstone
		if t == nil {
			continue
		}
		if opts.Grace > 0 && (t.ModTime.IsZero() || t.ModTime.After(cutoff)) {
			continue // young tombstone: undelete still possible, gc keeps its chunks
		}
		if c.held {
			res.SkippedHeld++
			continue
		}
		due[c.deployment] = append(due[c.deployment], c)
	}

	deployments := make([]string, 0, len(due))
	for d := range due {
		deployments = append(deployments, d)
	}
	sort.Strings(deployments)
	for _, dep := range deployments {
		cands := due[dep]
		sort.Slice(cands, func(i, j int) bool { return cands[i].backupID < cands[j].backupID })
		if err := ms.purgeDeployment(ctx, dep, cands, cutoff, opts, res); err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			res.Failures = append(res.Failures, fmt.Sprintf("%s: not purged: %v", dep, err))
		}
	}
	return res, nil
}

// A single repository-backed lease serializes undelete and manifest purge
// across processes. Dry runs can inspect a snapshot without taking a lease.
func (ms *ManifestStore) acquireManifestMutation(ctx context.Context, deployment string) (context.Context, func(), error) {
	lease, err := acquireLease(ctx, ms.sp, deployment, deployment+"/manifest-mutations", LeaseOptions{})
	if err != nil {
		return ctx, nil, fmt.Errorf("backup: manifest mutation for %q: %w", deployment, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		lease.Maintain(ctx, func(error) { cancel() })
	}()
	return ctx, func() {
		cancel()
		<-done
		releaseCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		// A transient read or write failure during release must not leave
		// the deployment locked until the lease expires.
		if err := lease.Release(releaseCtx); err != nil {
			_ = lease.Release(releaseCtx)
		}
	}, nil
}

// A live backup needs no writes. A tombstoned backup is rechecked
// after taking the same lease used by manifest cleanup.
func (ms *ManifestStore) lockTombstonedManifest(ctx context.Context, deployment, backupID string) (context.Context, func(), bool, error) {
	dead, err := ms.IsTombstoned(ctx, deployment, backupID)
	if err != nil || !dead || !ms.sp.Capabilities().ConditionalPut {
		return ctx, nil, dead, err
	}
	ctx, release, err := ms.acquireManifestMutation(ctx, deployment)
	if err != nil {
		return ctx, nil, false, err
	}
	dead, err = ms.IsTombstoned(ctx, deployment, backupID)
	return ctx, release, dead, err
}

func (ms *ManifestStore) purgeDeployment(ctx context.Context, dep string, cands []*purgeCandidate, cutoff time.Time, opts PurgeTombstonedOptions, res *PurgeTombstonedResult) error {
	if !opts.DryRun {
		leasedCtx, release, err := ms.acquireManifestMutation(ctx, dep)
		if err != nil {
			return err
		}
		defer release()
		ctx = leasedCtx
	}
	cs, err := ms.loadChainSnapshot(ctx, dep)
	if err != nil {
		return err
	}
	for _, c := range cands {
		if len(cs.descendants(c.backupID)) > 0 {
			res.SkippedChain++
			continue
		}
		// The initial list can predate our lease. Recheck the marker and
		// age in case the backup was resurrected or deleted again.
		t, err := ms.sp.Stat(ctx, c.tombstone.Key)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if opts.Grace > 0 && (t.ModTime.IsZero() || t.ModTime.After(cutoff)) {
			continue
		}
		_, err = ms.sp.Stat(ctx, HoldPath(dep, c.backupID))
		if err == nil {
			res.SkippedHeld++
			continue
		}
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return err
		}
		n, ok := ms.purgeOne(ctx, c, opts.DryRun, &res.Failures)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ok {
			res.Purged = append(res.Purged, PurgedBackup{Deployment: dep, BackupID: c.backupID, Objects: n})
		}
	}
	return nil
}

// purgeOne removes one candidate: replica, directory contents, tombstone.
// It reports how many objects went and whether the backup is fully gone.
func (ms *ManifestStore) purgeOne(ctx context.Context, c *purgeCandidate, dryRun bool, failures *[]string) (int, bool) {
	replica := ReplicaPath(c.backupID)
	replicaOurs := ms.replicaBelongsTo(ctx, replica, c.deployment)
	if dryRun {
		n := len(c.others) + 1
		if replicaOurs {
			n++
		}
		return n, true
	}
	fail := func(key string, err error) {
		*failures = append(*failures, fmt.Sprintf("%s/%s: delete %s: %v", c.deployment, c.backupID, key, err))
	}
	n := 0
	if replicaOurs {
		if err := ms.sp.Delete(ctx, replica); err != nil && !errors.Is(err, storage.ErrNotFound) {
			fail(replica, err)
			return n, false
		}
		n++
	}
	for _, key := range c.others {
		if err := ms.sp.Delete(ctx, key); err != nil && !errors.Is(err, storage.ErrNotFound) {
			fail(key, err)
			return n, false
		}
		n++
	}
	tomb := c.tombstone.Key
	if err := ms.sp.Delete(ctx, tomb); err != nil && !errors.Is(err, storage.ErrNotFound) {
		fail(tomb, err)
		return n, false
	}
	n++
	// Hierarchical backends keep the emptied directory otherwise.
	_, _ = storage.PruneEmptyDirsOf(ctx, ms.sp, "manifests/"+c.deployment+"/backups/"+c.backupID+"/", true)
	return n, true
}

// replicaBelongsTo reports whether the replica object exists and records
// deployment. Replica keys carry the backup ID only, so a replica is
// deleted only when its own header says it is this deployment's.
func (ms *ManifestStore) replicaBelongsTo(ctx context.Context, key, deployment string) bool {
	rc, err := ms.sp.Get(ctx, key)
	if err != nil {
		return false
	}
	defer rc.Close()
	fields, err := scanTopLevelStrings(rc, "deployment")
	if err != nil {
		return false
	}
	return fields["deployment"] == deployment
}
