// Package verifybackup re-implements PostgreSQL's
// `pg_verifybackup` in pure Go.
//
// Why we don't shell out to the upstream binary
// ----------------------------------------------
// `pg_verifybackup` is a CLI tool that ships with the
// postgresql-client package (postgresql-N-server on RHEL).
// Shelling out works on hosts that have it installed, but
// soft-skipping on hosts that don't is exactly the gap that
// let issue #7 ship.  Re-implementing the same check in
// process means EVERY restore — laptop, CI without PG, edge
// node, container without postgresql-client — runs the same
// integrity gate, with no soft-skip path.
//
// Source format
// -------------
// pg_basebackup writes a `backup_manifest` JSON file whose
// schema is fixed and stable across PG 13–18.  Our backup
// path captures it verbatim into Manifest.PGBackupManifest;
// this package parses that blob and re-hashes every file on
// the restored datadir, comparing to the recorded
// per-file checksum.
//
// What it catches
// ---------------
//   - missing files                 (file in manifest, not on disk)
//   - truncated files               (size mismatch)
//   - silent corruption             (checksum mismatch)
//   - wrong restore order           (any file written incorrectly)
//
// What it does NOT catch
// ----------------------
//   - empty PG-required dirs missing (issue #7) — those don't
//     appear in PG's backup_manifest at all.  Caught by L1
//     (Manifest.Validate) + L3 (start-cluster smoke test).
//   - bad WAL replay leading to data loss — caught by L4
//     (pg_dump round-trip) and L3 (cluster startup).
//   - tablespace symlink issues — caught by L3.
//
// Usage:
//
//	err := verifybackup.Verify(ctx, m.PGBackupManifest, restoredDir)
package verifybackup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// pgManifestFile is one entry of the Files array of PG's backup_manifest
// JSON, the part of the document we consume. PG-versioned fields we don't
// read — WAL-Ranges, Manifest-Checksum, System-Identifier — are skipped, so
// adding new ones in PG 19+ doesn't break parsing.
type pgManifestFile struct {
	Path string `json:"Path"`
	// EncodedPath is PG's alternative to Path for filenames that
	// aren't valid UTF-8 (or contain characters PG chooses not to
	// emit literally): the path is hex-encoded and carried here
	// instead.  Exactly one of Path / Encoded-Path is present per
	// entry.  See resolvePath.
	EncodedPath       string `json:"Encoded-Path"`
	Size              int64  `json:"Size"`
	LastModified      string `json:"Last-Modified"`
	ChecksumAlgorithm string `json:"Checksum-Algorithm"`
	Checksum          string `json:"Checksum"`
}

// resolvePath returns the file's path relative to the data
// directory, decoding PG's hex-encoded "Encoded-Path" when the
// plain "Path" field is absent.
//
// Why this matters: pg_basebackup emits "Encoded-Path" (a hex
// string) instead of "Path" for filenames that are not valid
// UTF-8 or that contain control characters.  Without decoding
// it, Path stays "" and filepath.Join(dataDir, "") resolves to
// dataDir itself — a directory — so verifyOne false-fails every
// such entry with "expected regular file, got mode=…dir".
func (f *pgManifestFile) resolvePath() (string, error) {
	if f.Path != "" {
		return f.Path, nil
	}
	if f.EncodedPath == "" {
		return "", errors.New("manifest entry has neither Path nor Encoded-Path")
	}
	raw, err := hex.DecodeString(strings.TrimSpace(f.EncodedPath))
	if err != nil {
		return "", fmt.Errorf("Encoded-Path is not valid hex: %w", err)
	}
	return string(raw), nil
}

// ErrNoManifest signals that the backup didn't carry PG's
// own backup_manifest (older backups taken before
// PGBackupManifest was wired into our manifest).  Callers
// can elect to fail-soft on this — it's not data loss, just
// missing the verifybackup defence layer.
var ErrNoManifest = errors.New("verifybackup: no PG backup_manifest captured (pre-backup?)")

// ErrEmptyManifest signals a backup_manifest that parses and declares a
// version but lists no files.
//
// This is refused rather than passed, because passing it is the one
// outcome that must never happen here: Verify's whole loop is over
// m.Files, so a zero-file manifest returns FilesChecked=0 with no error
// and the caller emits "verifybackup_ok". A restore's only in-process
// integrity gate would report success having hashed nothing.
//
// No real cluster produces one — a PG datadir's manifest lists hundreds
// of files — so a manifest in this shape means whatever wrote it is
// broken. On the chain path that writer is the pg_combinebackup we just
// ran, and catching a merge that produced nonsense is exactly what the
// gate is for.
var ErrEmptyManifest = errors.New("verifybackup: backup_manifest lists no files; nothing to verify")

// Result summarises what was checked.  Returned even on
// error so callers can record progress in the audit log.
type Result struct {
	FilesChecked  int
	BytesHashed   int64
	Algorithm     string // "CRC32C", "SHA256", or mixed-set marker
	SkippedReason string // non-empty when Verify returns nil but skipped (e.g. NONE algorithm)
	// FilesSizeOnly counts files checked for presence and size only
	// (Options.SizeOnly), not hashed. Included in FilesChecked.
	FilesSizeOnly int
}

// Options tunes a verification run.
type Options struct {
	// SizeOnly, when non-nil, names files (by backup_manifest path)
	// whose content is known to differ from the manifest's checksum by
	// design — restore --db-exclude writes an excluded database's
	// relation files as zero-filled sparse files of the original size.
	// Such files are still required to exist with the recorded size;
	// only the checksum comparison is skipped.
	SizeOnly func(relPath string) bool
}

// Verify walks every entry in PG's backup_manifest JSON
// (manifestBytes) and asserts the matching file under
// dataDir has the declared size + checksum.  Any mismatch
// is a hard fail — the restored datadir is suspect.
//
// Returns ErrNoManifest when manifestBytes is empty.  The
// caller decides whether to escalate; restore.Restore today
// records a `verifybackup.skipped_no_manifest` event and
// continues, since older backups can't supply this data.
func Verify(ctx context.Context, manifestBytes []byte, dataDir string) (*Result, error) {
	return VerifyWithOptions(ctx, manifestBytes, dataDir, Options{})
}

// VerifyWithOptions is Verify with Options.
func VerifyWithOptions(ctx context.Context, manifestBytes []byte, dataDir string, opts Options) (*Result, error) {
	if len(manifestBytes) == 0 {
		return nil, ErrNoManifest
	}
	return VerifyReaderWithOptions(ctx, bytes.NewReader(manifestBytes), dataDir, opts)
}

// VerifyReader is Verify over a stream, so a backup_manifest that is
// itself tens of GB (100 TB cluster) never has to be held in memory.
// An empty stream returns ErrNoManifest.
func VerifyReader(ctx context.Context, r io.Reader, dataDir string) (*Result, error) {
	return VerifyReaderWithOptions(ctx, r, dataDir, Options{})
}

// VerifyReaderWithOptions is VerifyReader with Options.
func VerifyReaderWithOptions(ctx context.Context, r io.Reader, dataDir string, opts Options) (*Result, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	if _, err := br.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, ErrNoManifest
		}
		return nil, fmt.Errorf("verifybackup: read backup_manifest: %w", err)
	}
	// Stream-decode the document: the Files array of a 100 TB cluster's
	// manifest has millions of entries, and unmarshalling it whole would
	// hold every one of them (~250 B each) at once. Only one entry is live
	// at a time here; the checks and their order are otherwise unchanged.
	res := &Result{}
	algos := map[string]struct{}{}
	if err := streamPGManifest(ctx, br, dataDir, res, algos, opts); err != nil {
		return res, err
	}

	switch {
	case len(algos) == 0:
		res.Algorithm = "(none)"
	case len(algos) == 1:
		for k := range algos {
			res.Algorithm = k
		}
	default:
		// Mixed: rare in practice (operators rarely change
		// pg_basebackup's --manifest-checksums mid-run) but
		// possible.  Surface it.
		// Sorted: this string lands in the verify Result, which is
		// JSON output and part of a restore's recorded evidence.
		// Ranging the map made "mixed:CRC32C,SHA256" and
		// "mixed:SHA256,CRC32C" both valid renderings of the same
		// backup, so the same verification could not be diffed
		// against itself between runs.
		keys := make([]string, 0, len(algos))
		for k := range algos {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		res.Algorithm = "mixed:" + strings.Join(keys, ",")
	}
	return res, nil
}

// streamPGManifest walks PG's backup_manifest one Files entry at a time,
// verifying each against dataDir. Errors that json.Unmarshal used to raise
// up front (malformed JSON, missing version, no files) are raised here as
// soon as the stream reveals them.
func streamPGManifest(ctx context.Context, doc io.Reader, dataDir string, res *Result, algos map[string]struct{}, opts Options) error {
	parseErr := func(err error) error {
		return fmt.Errorf("verifybackup: parse PG backup_manifest JSON: %w", err)
	}
	dec := json.NewDecoder(doc)
	if tok, err := dec.Token(); err != nil {
		return parseErr(err)
	} else if d, ok := tok.(json.Delim); !ok || d != '{' {
		return parseErr(errors.New("top level is not a JSON object"))
	}
	version, nfiles := 0, 0
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return parseErr(err)
		}
		key, _ := kt.(string)
		switch {
		case strings.EqualFold(key, "PostgreSQL-Backup-Manifest-Version"):
			if err := dec.Decode(&version); err != nil {
				return parseErr(err)
			}
		case strings.EqualFold(key, "Files"):
			if version == 0 {
				return errors.New("verifybackup: backup_manifest has no PostgreSQL-Backup-Manifest-Version field")
			}
			open, err := dec.Token()
			if err != nil {
				return parseErr(err)
			}
			if open == nil { // "Files": null
				continue
			}
			if d, ok := open.(json.Delim); !ok || d != '[' {
				return parseErr(errors.New(`"Files" is not an array`))
			}
			for dec.More() {
				if err := ctx.Err(); err != nil {
					return err
				}
				var f pgManifestFile
				if err := dec.Decode(&f); err != nil {
					return parseErr(err)
				}
				i := nfiles
				nfiles++
				if err := verifyOne(dataDir, &f, res, opts); err != nil {
					// Prefer the resolved (possibly hex-decoded) path in the
					// error; fall back to whatever raw path field was set.
					name := f.Path
					if rp, rerr := f.resolvePath(); rerr == nil {
						name = rp
					}
					return fmt.Errorf("verifybackup: file[%d] %q: %w", i, name, err)
				}
				if alg := strings.ToUpper(f.ChecksumAlgorithm); alg != "" {
					algos[alg] = struct{}{}
				}
			}
			if _, err := dec.Token(); err != nil { // closing ']'
				return parseErr(err)
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return parseErr(err)
			}
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return parseErr(err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return parseErr(errors.New("trailing data after top-level object"))
	}
	if version == 0 {
		return errors.New("verifybackup: backup_manifest has no PostgreSQL-Backup-Manifest-Version field")
	}
	if nfiles == 0 {
		return ErrEmptyManifest
	}
	return nil
}

// verifyOne stats + hashes one file, comparing against the
// manifest entry.  Updates res counters in-place.
func verifyOne(dataDir string, f *pgManifestFile, res *Result, opts Options) error {
	relPath, err := f.resolvePath()
	if err != nil {
		return err
	}
	full := filepath.Join(dataDir, relPath)
	st, err := os.Lstat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return errors.New("file missing from restored datadir")
		}
		return fmt.Errorf("stat: %w", err)
	}
	// PG's manifest only lists regular files — no dir / symlink
	// entries — so any non-regular result is a structural
	// surprise worth surfacing rather than tolerating.
	if !st.Mode().IsRegular() {
		return fmt.Errorf("expected regular file, got mode=%v", st.Mode())
	}
	if st.Size() != f.Size {
		return fmt.Errorf("size mismatch: on-disk %d, manifest %d", st.Size(), f.Size)
	}
	res.FilesChecked++
	if opts.SizeOnly != nil && opts.SizeOnly(relPath) {
		res.FilesSizeOnly++
		return nil
	}
	res.BytesHashed += st.Size()

	alg := strings.ToUpper(strings.TrimSpace(f.ChecksumAlgorithm))
	if alg == "NONE" || alg == "" {
		// PG_BASEBACKUP can be invoked with
		// --manifest-checksums=NONE; the manifest still
		// records every file but skips checksums.  Size +
		// presence are still validated above.
		return nil
	}
	hasher, err := newHasher(alg)
	if err != nil {
		return err
	}
	fh, err := os.Open(full)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer fh.Close()
	if _, err := io.Copy(hasher, fh); err != nil {
		return fmt.Errorf("hash: %w", err)
	}
	got := hasher.Sum(nil)
	want, err := hex.DecodeString(strings.TrimSpace(f.Checksum))
	if err != nil {
		return fmt.Errorf("manifest checksum is not hex: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%s checksum mismatch: on-disk %s, manifest %s",
			alg, hex.EncodeToString(got), hex.EncodeToString(want))
	}
	return nil
}

// newHasher maps PG's manifest algorithm names to Go hashers.
// The set covers everything PG documents (NONE, CRC32C,
// SHA224, SHA256, SHA384, SHA512); NONE is handled by the
// caller.  Unknown algorithms hard-fail rather than treating
// them as opaque-ok.
func newHasher(alg string) (hash.Hash, error) {
	switch alg {
	case "CRC32C":
		return castagnoliHash{crc32.New(crc32.MakeTable(crc32.Castagnoli))}, nil
	case "SHA224":
		return sha256.New224(), nil
	case "SHA256":
		return sha256.New(), nil
	case "SHA384":
		return sha512.New384(), nil
	case "SHA512":
		return sha512.New(), nil
	}
	return nil, fmt.Errorf("unsupported checksum algorithm %q", alg)
}

// castagnoliHash adapts crc32.Hash32 (32-bit checksum)
// to hash.Hash so the verifier code can treat all
// algorithms uniformly.  Sum() returns 4 bytes
// LITTLE-ENDIAN — matching the byte order PG's
// backup_manifest serialises CRC32C in.
//
// Endianness regression: an earlier version of this code
// emitted big-endian, which produced byte-reversed hex like
// "f1c7ab58" when the manifest claimed "58abc7f1".  Every
// CRC32C-checksummed file would fail verification with a
// false positive.  The fix is one byte order; the test
// helper must match.
type castagnoliHash struct{ h hash.Hash32 }

// Write forwards p to the wrapped 32-bit CRC.
func (c castagnoliHash) Write(p []byte) (int, error) { return c.h.Write(p) }

// Sum appends the current CRC32C as four little-endian bytes to b,
// matching the byte order PG's backup_manifest serialises CRC32C in.
func (c castagnoliHash) Sum(b []byte) []byte {
	v := c.h.Sum32()
	return append(b,
		byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
}

// Reset clears the wrapped CRC state.
func (c castagnoliHash) Reset() { c.h.Reset() }

// Size returns 4 — the byte length of a CRC32C digest.
func (c castagnoliHash) Size() int { return 4 }

// BlockSize returns 1 — CRC32C has no preferred block boundary.
func (c castagnoliHash) BlockSize() int { return 1 }
