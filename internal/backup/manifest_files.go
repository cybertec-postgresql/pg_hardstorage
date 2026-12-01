package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
	"iter"
	"sort"
	"strings"
	"sync"
)

// ErrStreamedManifest is returned when a manifest read with ReadStreaming
// is asked to do something that needs its file list in memory
// (canonicalise, sign, marshal).
var ErrStreamedManifest = errors.New("backup: manifest was read with ReadStreaming and does not hold its file list; it is read-only")

// fileStream is how a streamed Manifest gets its entries back.
type fileStream struct {
	ms  *ManifestStore
	key string

	sha                     [32]byte
	files, bytes, chunkRefs int64
}

// Streaming reports whether m was read with ReadStreaming.
func (m *Manifest) Streaming() bool { return m.stream != nil }

// NumFiles is the number of file entries, whether held or streamed.
func (m *Manifest) NumFiles() int {
	if m.stream != nil {
		return int(m.stream.files)
	}
	return len(m.Files)
}

// TotalFileBytes is the summed Size of every file entry.
func (m *Manifest) TotalFileBytes() int64 {
	if m.stream != nil {
		return m.stream.bytes
	}
	var n int64
	for i := range m.Files {
		n += m.Files[i].Size
	}
	return n
}

// NumChunkRefs is the total number of chunk references (with repeats).
func (m *Manifest) NumChunkRefs() int64 {
	if m.stream != nil {
		return m.stream.chunkRefs
	}
	var n int64
	for i := range m.Files {
		n += int64(len(m.Files[i].Chunks))
	}
	return n
}

// CanonicalSHA256 is the SHA-256 of the manifest's canonical signing
// bytes (sha256 of Canonicalize()) whether m is held or streamed. A
// streamed manifest is hashed in one pass over the stored object with
// the canonical form spooled to disk, so memory stays independent of
// the file count; the pass fails if the object no longer hashes to what
// ReadStreaming verified.
func (m *Manifest) CanonicalSHA256(ctx context.Context) ([32]byte, error) {
	if m.stream == nil {
		b, err := m.Canonicalize()
		if err != nil {
			return [32]byte{}, err
		}
		return sha256.Sum256(b), nil
	}
	fs := m.stream
	rc, err := storage.GetResuming(ctx, fs.ms.sp, fs.key)
	if err != nil {
		return [32]byte{}, err
	}
	defer rc.Close()
	info, err := StreamManifest(rc, StreamOptions{CanonicalHash: true}, nil)
	if err != nil {
		return [32]byte{}, err
	}
	if info.RawSHA256 != fs.sha {
		return [32]byte{}, fmt.Errorf("backup: manifest %s changed after it was verified", fs.key)
	}
	return info.CanonicalSHA256, nil
}

// EachFile calls fn for every file entry in document order, from memory
// or from the store. For a streamed manifest the entry is only valid
// during the call, and each EachFile call is one pass over the stored
// object; the pass fails at its end if the object no longer hashes to
// what ReadStreaming verified. fn's own error stops the walk and is
// returned unchanged.
func (m *Manifest) EachFile(ctx context.Context, fn func(*FileEntry) error) error {
	if m.stream == nil {
		for i := range m.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := fn(&m.Files[i]); err != nil {
				return err
			}
		}
		return nil
	}
	fs := m.stream
	rc, err := storage.GetResuming(ctx, fs.ms.sp, fs.key)
	if err != nil {
		return err
	}
	defer rc.Close()
	var n int64
	info, err := StreamManifest(rc, StreamOptions{}, func(fe *FileEntry) error {
		if n&0x3ff == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		n++
		return fn(fe)
	})
	if err != nil {
		return err
	}
	if info.RawSHA256 != fs.sha {
		return fmt.Errorf("backup: manifest %s changed after it was verified; entries already delivered must be discarded", fs.key)
	}
	return nil
}

// ReadStreaming is Read for manifests that must not be held in memory.
// It verifies the signature and every manifest invariant (one pass over
// the stored object), then returns the header with Files == nil;
// EachFile walks the entries on demand. Heap use is independent of the
// number of files. Tombstone gate, primary→replica fallback and replica
// identity check are Read's.
func (ms *ManifestStore) ReadStreaming(ctx context.Context, deployment, backupID string, verifier *Verifier) (*Manifest, error) {
	info, err := ms.StreamFiles(ctx, deployment, backupID, verifier, nil)
	if err != nil {
		return nil, err
	}
	m := info.Manifest
	m.stream = &fileStream{
		ms: ms, key: info.Key, sha: info.RawSHA256,
		files: info.Files, bytes: info.Bytes, chunkRefs: info.ChunkRefs,
	}
	return m, nil
}

// validate runs the full streaming Validate over the stored object and
// confirms it is still the object ReadStreaming verified.
func (fs *fileStream) validate() error {
	rc, err := storage.GetResuming(context.Background(), fs.ms.sp, fs.key)
	if err != nil {
		return err
	}
	defer rc.Close()
	info, err := StreamManifest(rc, StreamOptions{Validate: true}, nil)
	if err != nil {
		return err
	}
	if info.RawSHA256 != fs.sha {
		return fmt.Errorf("backup: manifest %s changed after it was verified", fs.key)
	}
	return nil
}

// manifestListing is one deployment's manifest keys, sorted, with their
// stored sizes and the backup IDs that carry a tombstone marker.
type manifestListing struct {
	prefix     string
	keys       []string
	sizes      map[string]int64
	tombstoned map[string]struct{}
}

// dead reports whether the manifest at key is tombstoned.
func (l *manifestListing) dead(key string) bool {
	rel := strings.TrimPrefix(key, l.prefix)
	if slash := strings.IndexByte(rel, '/'); slash > 0 {
		_, dead := l.tombstoned[rel[:slash]]
		return dead
	}
	return false
}

// listManifests enumerates manifests/<deployment>/backups/ once.
func (ms *ManifestStore) listManifests(ctx context.Context, deployment string) (*manifestListing, error) {
	if err := validateStorageID("deployment", deployment); err != nil {
		return nil, err
	}
	l := &manifestListing{
		prefix:     "manifests/" + deployment + "/backups/",
		sizes:      map[string]int64{},
		tombstoned: map[string]struct{}{},
	}
	const manifestSuffix = "/manifest.json"
	const tombstoneSuffix = "/manifest.json.tombstone"
	for info, err := range ms.sp.List(ctx, l.prefix) {
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasSuffix(info.Key, tombstoneSuffix):
			rel := strings.TrimPrefix(info.Key, l.prefix)
			if slash := strings.IndexByte(rel, '/'); slash > 0 {
				l.tombstoned[rel[:slash]] = struct{}{}
			}
		case strings.HasSuffix(info.Key, manifestSuffix):
			l.keys = append(l.keys, info.Key)
			l.sizes[info.Key] = info.Size
		}
	}
	sort.Strings(l.keys)
	return l, nil
}

func (ms *ManifestStore) listStreamingEntries(ctx context.Context, deployment string, opts StreamOptions, ok bool, includeTombstoned bool, auto bool) iter.Seq2[ManifestEntry, error] {
	return func(yield func(ManifestEntry, error) bool) {
		if !ok {
			yield(ManifestEntry{}, errors.New("backup: streaming list requires a verifier"))
			return
		}
		l, err := ms.listManifests(ctx, deployment)
		if err != nil {
			yield(ManifestEntry{}, err)
			return
		}
		for _, key := range l.keys {
			dead := l.dead(key)
			if dead && !includeTombstoned {
				continue
			}
			var (
				m   *Manifest
				err error
			)
			if auto && l.sizes[key] <= AutoStreamThreshold {
				m, err = ms.readHeld(ctx, key, opts)
			} else {
				m, err = ms.streamHeader(ctx, key, opts, nil)
			}
			if err != nil {
				if !yield(ManifestEntry{Key: key}, err) {
					return
				}
				continue
			}
			if !yield(ManifestEntry{Manifest: m, Tombstoned: dead, Key: key}, nil) {
				return
			}
		}
	}
}

// DefaultListWorkers is how many manifests ListHeadersVisit reads at
// once when the caller passes workers <= 0.
const DefaultListWorkers = 8

// ListHeadersVisit is ListHeaders (or ListIncludingTombstonedHeaders,
// with includeTombstoned) for callers that also need every file entry:
// each manifest is read ONCE, the verifying pass handing its entries to
// the callback visit(key) returned, where ListHeaders + EachFile read and
// parse each object twice. Up to workers manifests are read at once
// (<= 0: DefaultListWorkers); results are yielded in key order, as
// ListHeaders yields them.
//
// visit is called once per manifest, possibly concurrently, before the
// read. It returns the entry callback and a done func the reading worker
// calls right after the pass (to release per-manifest state such as a
// dedup set before the result waits for its turn); either may be nil,
// and visit itself may be nil. Entries reach the callback BEFORE the
// signature is checked (see StreamOptions.Verifier): the callback must
// only accumulate, and whatever it accumulated for a key yielded with an
// error must be discarded. A failed manifest is yielded with its Key set
// and Manifest nil.
func (ms *ManifestStore) ListHeadersVisit(ctx context.Context, deployment string, verifier *Verifier, includeTombstoned bool, workers int, visit func(key string) (fn func(*FileEntry) error, done func())) iter.Seq2[ManifestEntry, error] {
	return func(yield func(ManifestEntry, error) bool) {
		if verifier == nil {
			yield(ManifestEntry{}, errors.New("backup: streaming list requires a verifier"))
			return
		}
		l, err := ms.listManifests(ctx, deployment)
		if err != nil {
			yield(ManifestEntry{}, err)
			return
		}
		var keys []string
		for _, key := range l.keys {
			if includeTombstoned || !l.dead(key) {
				keys = append(keys, key)
			}
		}
		if workers <= 0 {
			workers = DefaultListWorkers
		}
		if workers > len(keys) {
			workers = len(keys)
		}

		type result struct {
			e   ManifestEntry
			err error
		}
		// One buffered slot per key: workers never block on a slow
		// consumer, and the consumer drains them in key order.
		slots := make([]chan result, len(keys))
		for i := range slots {
			slots[i] = make(chan result, 1)
		}
		// Deferred in this order so an early stop cancels the reads and
		// then waits for the workers: none outlives the iterator.
		var wg sync.WaitGroup
		defer wg.Wait()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		next := make(chan int)
		go func() {
			defer close(next)
			for i := range keys {
				select {
				case next <- i:
				case <-ctx.Done():
					return
				}
			}
		}()
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					key := keys[i]
					var (
						fn   func(*FileEntry) error
						done func()
					)
					if visit != nil {
						fn, done = visit(key)
					}
					m, err := ms.streamHeader(ctx, key, StreamOptions{Verifier: verifier}, fn)
					if done != nil {
						done()
					}
					if err != nil {
						slots[i] <- result{ManifestEntry{Key: key}, err}
						continue
					}
					slots[i] <- result{ManifestEntry{Manifest: m, Tombstoned: l.dead(key), Key: key}, nil}
				}
			}()
		}
		for i := range keys {
			var r result
			select {
			case r = <-slots[i]:
			case <-ctx.Done():
				yield(ManifestEntry{}, ctx.Err())
				return
			}
			if !yield(r.e, r.err) {
				return
			}
		}
	}
}

// streamHeader reads one object into a streamed Manifest.
// fn, when non-nil, receives every file entry during the same pass (see
// StreamManifest for the signature-ordering caveat).
func (ms *ManifestStore) streamHeader(ctx context.Context, key string, opts StreamOptions, fn func(*FileEntry) error) (*Manifest, error) {
	rc, err := storage.GetResuming(ctx, ms.sp, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	info, err := StreamManifest(rc, opts, fn)
	if err != nil {
		return nil, err
	}
	m := info.Manifest
	m.stream = &fileStream{
		ms: ms, key: key, sha: info.RawSHA256,
		files: info.Files, bytes: info.Bytes, chunkRefs: info.ChunkRefs,
	}
	return m, nil
}

// ReadStreamingAttestationless is ReadStreaming without signature
// verification, for read-only inspection (ReadAttestationless' posture).
func (ms *ManifestStore) ReadStreamingAttestationless(ctx context.Context, deployment, backupID string) (*Manifest, error) {
	info, err := ms.StreamFilesAttestationless(ctx, deployment, backupID, nil)
	if err != nil {
		return nil, err
	}
	m := info.Manifest
	m.stream = &fileStream{
		ms: ms, key: info.Key, sha: info.RawSHA256,
		files: info.Files, bytes: info.Bytes, chunkRefs: info.ChunkRefs,
	}
	return m, nil
}

// AutoStreamThreshold is the stored-manifest size above which the *Auto
// readers hand back a streamed manifest (Files == nil, entries via
// EachFile) instead of a held one. Below it they behave exactly like
// Read/List: one read, Files populated. 64 MiB is ~550K chunk
// references, ~35 GB of database at the default chunk size — far under
// the 1 GiB cap those readers enforce, so nothing that fits today
// changes behaviour.
var AutoStreamThreshold int64 = 64 << 20

// ReadAuto is Read for callers that handle both shapes: it returns a held
// manifest when the primary object is at most AutoStreamThreshold and a
// streamed one otherwise. Callers must reach the files only through
// EachFile/NumFiles/TotalFileBytes/NumChunkRefs (which work on both).
func (ms *ManifestStore) ReadAuto(ctx context.Context, deployment, backupID string, verifier *Verifier) (*Manifest, error) {
	if ms.bigPrimary(ctx, deployment, backupID) {
		return ms.ReadStreaming(ctx, deployment, backupID, verifier)
	}
	return ms.Read(ctx, deployment, backupID, verifier)
}

// ReadAttestationlessAuto is ReadAuto for ReadAttestationless'
// trust posture.
func (ms *ManifestStore) ReadAttestationlessAuto(ctx context.Context, deployment, backupID string) (*Manifest, error) {
	if ms.bigPrimary(ctx, deployment, backupID) {
		return ms.ReadStreamingAttestationless(ctx, deployment, backupID)
	}
	return ms.ReadAttestationless(ctx, deployment, backupID)
}

// ReadIncludingTombstonedAuto is ReadAuto for ReadIncludingTombstoned.
func (ms *ManifestStore) ReadIncludingTombstonedAuto(ctx context.Context, deployment, backupID string, verifier *Verifier) (*Manifest, bool, error) {
	if !ms.bigPrimary(ctx, deployment, backupID) {
		return ms.ReadIncludingTombstoned(ctx, deployment, backupID, verifier)
	}
	if verifier == nil {
		return nil, false, errors.New("backup: ReadIncludingTombstonedAuto requires a verifier")
	}
	dead, err := ms.IsTombstoned(ctx, deployment, backupID)
	if err != nil {
		return nil, false, fmt.Errorf("backup: tombstone check %s: %w", backupID, err)
	}
	info, err := ms.streamFilesT(ctx, deployment, backupID, StreamOptions{Verifier: verifier}, true, nil, true)
	if err != nil {
		return nil, false, err
	}
	m := info.Manifest
	m.stream = &fileStream{
		ms: ms, key: info.Key, sha: info.RawSHA256,
		files: info.Files, bytes: info.Bytes, chunkRefs: info.ChunkRefs,
	}
	return m, dead, nil
}

// bigPrimary reports whether the primary manifest object is over the
// threshold. Any Stat failure answers false: the held reader then
// produces the real error (or its replica fallback).
func (ms *ManifestStore) bigPrimary(ctx context.Context, deployment, backupID string) bool {
	st, err := ms.sp.Stat(ctx, PrimaryPath(deployment, backupID))
	if err != nil {
		// The held reader would fall back to the replica; if that is
		// the oversized copy (primary lost), it must be streamed too.
		rst, rerr := ms.sp.Stat(ctx, ReplicaPath(backupID))
		return rerr == nil && rst.Size > AutoStreamThreshold
	}
	return st.Size > AutoStreamThreshold
}

// ListAuto is List with per-manifest shape selection (see ReadAuto).
func (ms *ManifestStore) ListAuto(ctx context.Context, deployment string, verifier *Verifier) iter.Seq2[*Manifest, error] {
	return func(yield func(*Manifest, error) bool) {
		for e, err := range ms.listStreamingEntries(ctx, deployment, StreamOptions{Verifier: verifier}, verifier != nil, false, true) {
			if !yield(e.Manifest, err) {
				return
			}
		}
	}
}

// ListHeaders is List for callers that need only each manifest's header
// fields (ID, type, parent, timestamps, encryption...), such as retention:
// every manifest is verified as a stream and yielded header-only
// (Files == nil, entries reachable through EachFile), however small. A
// caller that collects the result holds N headers, not N manifests: List
// and ListAuto keep every manifest up to AutoStreamThreshold (64 MiB) whole.
func (ms *ManifestStore) ListHeaders(ctx context.Context, deployment string, verifier *Verifier) iter.Seq2[*Manifest, error] {
	return func(yield func(*Manifest, error) bool) {
		for e, err := range ms.listStreamingEntries(ctx, deployment, StreamOptions{Verifier: verifier}, verifier != nil, false, false) {
			if !yield(e.Manifest, err) {
				return
			}
		}
	}
}

// ListIncludingTombstonedHeaders is ListHeaders that also yields the
// soft-deleted manifests, flagged: header-only readers (status, the gap
// janitor) that must see the tombstoned set too.
func (ms *ManifestStore) ListIncludingTombstonedHeaders(ctx context.Context, deployment string, verifier *Verifier) iter.Seq2[ManifestEntry, error] {
	return ms.listStreamingEntries(ctx, deployment, StreamOptions{Verifier: verifier}, verifier != nil, true, false)
}

// ListAttestationlessHeaders is ListHeaders without signature
// verification, for read-only inspection that needs header fields only.
func (ms *ManifestStore) ListAttestationlessHeaders(ctx context.Context, deployment string) iter.Seq2[*Manifest, error] {
	return func(yield func(*Manifest, error) bool) {
		for e, err := range ms.listStreamingEntries(ctx, deployment, StreamOptions{}, true, false, false) {
			if !yield(e.Manifest, err) {
				return
			}
		}
	}
}

// ListAttestationlessIncludingTombstonedHeaders is
// ListAttestationlessHeaders that also yields soft-deleted manifests,
// flagged.
func (ms *ManifestStore) ListAttestationlessIncludingTombstonedHeaders(ctx context.Context, deployment string) iter.Seq2[ManifestEntry, error] {
	return ms.listStreamingEntries(ctx, deployment, StreamOptions{}, true, true, false)
}

// ListAttestationlessAuto is ListAuto without signature verification.
func (ms *ManifestStore) ListAttestationlessAuto(ctx context.Context, deployment string) iter.Seq2[*Manifest, error] {
	return func(yield func(*Manifest, error) bool) {
		for e, err := range ms.listStreamingEntries(ctx, deployment, StreamOptions{}, true, false, true) {
			if !yield(e.Manifest, err) {
				return
			}
		}
	}
}

// ListIncludingTombstonedAuto is ListAuto that also yields soft-deleted
// manifests, flagged.
func (ms *ManifestStore) ListIncludingTombstonedAuto(ctx context.Context, deployment string, verifier *Verifier) iter.Seq2[ManifestEntry, error] {
	return ms.listStreamingEntries(ctx, deployment, StreamOptions{Verifier: verifier}, verifier != nil, true, true)
}

// readHeld reads one small object into a held manifest, verifying per
// opts (the same parse List/ListAttestationless use).
func (ms *ManifestStore) readHeld(ctx context.Context, key string, opts StreamOptions) (*Manifest, error) {
	if opts.Verifier != nil {
		return ms.readVerified(ctx, key, opts.Verifier)
	}
	rc, err := ms.sp.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	body, err := ReadAllLimited(rc, MaxManifestBytes)
	if err != nil {
		return nil, err
	}
	return ParseAttestationless(body)
}
