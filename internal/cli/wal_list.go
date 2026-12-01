// wal_list.go — CLI surface for listing archived WAL segments and repairing slot gaps.
package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jackc/pglogrepl"

	"github.com/cybertec-postgresql/pg_hardstorage/internal/output"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg/replication"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/pg/walsink"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/plugin/storage"
	"github.com/cybertec-postgresql/pg_hardstorage/internal/repo"
)

// newWalListCmd implements `pg_hardstorage wal list <deployment>`.
// Walks the repo's WAL prefix and summarises committed segments —
// timeline distribution, lowest/highest LSN, gap detection.
//
// This is the operator-facing companion to walsink's automated gap-
// detection: an explicit "what WAL do I have?" view that's safe to
// run against any storage backend.
func newWalListCmd() *cobra.Command {
	var (
		repoURL  string
		timeline uint32
		gapsOnly bool
		limit    int
	)
	c := &cobra.Command{
		Use:   "list <deployment>",
		Short: "List committed WAL segments in the repository",
		Long: `list shows the WAL segments committed to the repository for a
deployment, per timeline, with a gap report.

Only COMPLETE segments are listed. ` + "`" + `wal stream` + "`" + ` commits a segment once
PostgreSQL has finished writing it, so the segment PostgreSQL is
writing right now (the newest file in pg_wal) is never in this list:
pg_wal showing N segments and the repository N-1 is the expected steady
state, not a lag. The bytes of that open segment are not lost — the
replication slot holds them until they are committed — and
` + "`" + `wal stream -v` + "`" + ` reports how far into it the stream is.

On a quiet database a segment can stay open for a long time. To bound
how long WAL waits before it reaches the repository, set PostgreSQL's
archive_timeout (it forces a segment switch after that many seconds
with any activity, also without archive_mode) or call
pg_switch_wal().`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalList(cmd, args[0], repoURL, timeline, gapsOnly, limit)
		},
	}
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL (file://, s3://, ...) — must already exist (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().Uint32Var(&timeline, "timeline", 0,
		"only list segments on this timeline (0 = all timelines)")
	c.Flags().BoolVar(&gapsOnly, "gaps-only", false,
		"only print the gap report; suppress per-segment listing")
	c.Flags().IntVar(&limit, "limit", defaultWalListLimit,
		"list at most this many segments (0 = unlimited); gap and timeline summaries always cover every segment")
	return c
}

// defaultWalListLimit caps the per-segment rows `wal list` renders. A
// repo with years of WAL holds 100M+ segments; the summary and gap
// report always cover all of them, only the row dump is truncated.
const defaultWalListLimit = 100000

func runWalList(cmd *cobra.Command, deployment, repoURL string, tliFilter uint32, gapsOnly bool, limit int) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal list", deployment); err != nil {
		return err
	}
	_, sp, err := repo.Open(cmd.Context(), repoURL)
	if err != nil {
		return mapRepoOpenErr(repoURL, err)
	}
	defer sp.Close()

	segs, segSize, err := scanWALSegments(cmd.Context(), sp, deployment, tliFilter)
	if err != nil {
		return err
	}
	// Timeline-aware: a new timeline must be covered from its fork, which
	// segment numbers alone cannot tell (see findLineageGaps).
	gr := scanLineageGaps(segs, repoTimelineForks(cmd.Context(), sp, deployment, segs, segSize))
	body := walListBody{
		Deployment:    deployment,
		Timelines:     summariseTimelines(segs),
		GapCount:      gr.Count,
		GapsTruncated: gr.Truncated,
	}
	if !gapsOnly {
		n := len(segs)
		if limit > 0 && n > limit {
			n = limit
			body.SegmentsTruncated = true
			body.SegmentCount = len(segs)
		}
		body.Segments = walSegmentRows(segs[:n], segSize)
	}
	body.Gaps = gr.Gaps
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(body))
}

// walSegment is one row in the list. We deliberately keep it small;
// a dedicated `wal show <segment>` would parse the manifest body for
// chunk-level detail.
type walSegment struct {
	Timeline      uint32
	SegmentNumber uint64
}

// walSegmentRow is the rendered form of a walSegment. It is built only
// for the (capped) rows that are printed; the scan itself keeps the
// 16-byte walSegment so 100M+ archived segments fit in memory.
type walSegmentRow struct {
	Timeline      uint32 `json:"timeline"`
	SegmentNumber uint64 `json:"segment_number"`
	SegmentName   string `json:"segment_name"`
	StartLSN      string `json:"start_lsn"`
	EndLSN        string `json:"end_lsn"`
}

func walSegmentRows(segs []walSegment, segSize int64) []walSegmentRow {
	per := walsink.SegmentsPerLog(segSize)
	out := make([]walSegmentRow, 0, len(segs))
	for _, sg := range segs {
		startLSN := pglogrepl.LSN(sg.SegmentNumber * uint64(segSize))
		out = append(out, walSegmentRow{
			Timeline:      sg.Timeline,
			SegmentNumber: sg.SegmentNumber,
			SegmentName: fmt.Sprintf("%08X%08X%08X", sg.Timeline,
				uint32(sg.SegmentNumber/per), uint32(sg.SegmentNumber%per)),
			StartLSN: startLSN.String(),
			EndLSN:   (startLSN + pglogrepl.LSN(segSize)).String(),
		})
	}
	return out
}

// walGap is a contiguous range of missing segments on a single
// timeline.
type walGap struct {
	Timeline uint32 `json:"timeline"`
	// EndTimeline is set only when the hole straddles a timeline
	// change, i.e. when the next segment we hold is on a later
	// timeline than the last one before the hole. Omitted for the
	// ordinary same-timeline gap so the v1 result shape is unchanged
	// for everyone who was already reading it.
	EndTimeline  uint32 `json:"end_timeline,omitempty"`
	StartSegment uint64 `json:"start_segment"`
	EndSegment   uint64 `json:"end_segment"`
	MissingCount uint64 `json:"missing_count"`
}

// describe renders a gap for text mode. A gap that straddles a timeline
// change says so: that is a failover boundary, and it points at a
// different cause (a promotion that resumed past the old frontier) and
// a different remedy than a hole inside one timeline.
func (g walGap) describe() string {
	if g.EndTimeline != 0 && g.EndTimeline != g.Timeline {
		return fmt.Sprintf("TLI %d->%d: segments #%d..#%d (%d missing, across a timeline change)",
			g.Timeline, g.EndTimeline, g.StartSegment, g.EndSegment, g.MissingCount)
	}
	return fmt.Sprintf("TLI %d: segments #%d..#%d (%d missing)",
		g.Timeline, g.StartSegment, g.EndSegment, g.MissingCount)
}

// scanWALSegments lists every segment manifest under wal/<dep>/ and
// returns them sorted by (timeline, segment_number).
func scanWALSegments(ctx context.Context, sp storage.StoragePlugin, deployment string, tliFilter uint32) ([]walSegment, int64, error) {
	prefix := "wal/" + deployment + "/"
	const wantSuffix = ".json"
	// Memory is O(segments) at 16 B each, not O(segments) x (key + name +
	// LSN strings): a repo with years of WAL holds 100M+ of them. Until
	// the cluster's segment size is known SegmentNumber temporarily holds
	// logID<<32|segInLog; it is rewritten in place below.
	var raws []walSegment
	var probeKeys []string // first few keys, for the segment-size probe
	for info, err := range sp.List(ctx, prefix) {
		if err != nil {
			return nil, 0, output.NewError("wal.list_failed",
				fmt.Sprintf("wal list: %v", err)).Wrap(err)
		}
		key := info.Key
		if !strings.HasSuffix(key, wantSuffix) {
			continue
		}
		if segmentKeyBasenameIsTemp(key) {
			continue
		}
		// Layout: wal/<dep>/<TLI-hex>/<24-char>.json. Guard the
		// slice — short keys (e.g. an accidental wal/<dep>/foo.json)
		// would index out-of-range without this.
		if len(key) < len(wantSuffix)+24 {
			continue
		}
		base := key[len(key)-len(wantSuffix)-24 : len(key)-len(wantSuffix)]
		tli, _, ok := parseSegmentNameForFetch(base)
		if !ok {
			continue
		}
		if tliFilter != 0 && tli != tliFilter {
			continue
		}
		logID, lerr := strconv.ParseUint(base[8:16], 16, 32)
		segLo, serr := strconv.ParseUint(base[16:24], 16, 32)
		if lerr != nil || serr != nil {
			continue
		}
		raws = append(raws, walSegment{Timeline: tli, SegmentNumber: logID<<32 | segLo})
		if len(probeKeys) < maxSegmentSizeProbes {
			probeKeys = append(probeKeys, key)
		}
	}

	// The segment_number and LSNs a name maps to depend on the cluster's
	// wal_segment_size (PG packs 4 GiB / size segments per log-id).
	// Read it from any one segment's manifest — it is cluster-wide and
	// constant — and compute every entry with it. Falls back to the
	// 16 MiB default when no manifest is readable.
	segSize, readAny := deploymentSegmentSize(ctx, sp, probeKeys)
	if len(raws) > 0 && !readAny {
		// Every candidate manifest was unreadable, so the cluster's
		// wal_segment_size is genuinely unknown. Do NOT proceed on the
		// 16 MiB default: segment NUMBERS are derived from it, so on a
		// cluster using any other supported size every number is wrong
		// and so is everything computed from them. See the error text.
		return nil, 0, output.NewError("wal.segment_size_unknown",
			fmt.Sprintf("wal: %d segment manifest(s) for %q are present but none of the first %d "+
				"could be fetched or parsed, so the cluster's wal_segment_size is unknown and "+
				"segment numbering cannot be computed",
				len(raws), deployment, maxSegmentSizeProbes)).
			WithSuggestion(&output.Suggestion{
				Human: "assuming the 16 MiB default here would produce confidently-wrong segment numbers on a cluster using any other size — fabricated gaps at every log-id boundary, or real gaps masked by colliding numbers. Check the backend is reachable and run `pg_hardstorage repo scrub` against the wal/ prefix.",
			})
	}

	per := walsink.SegmentsPerLog(segSize)
	for i := range raws {
		raws[i].SegmentNumber = (raws[i].SegmentNumber>>32)*per + raws[i].SegmentNumber&0xFFFFFFFF
	}
	slices.SortFunc(raws, func(a, b walSegment) int {
		if a.Timeline != b.Timeline {
			return cmp.Compare(a.Timeline, b.Timeline)
		}
		return cmp.Compare(a.SegmentNumber, b.SegmentNumber)
	})
	return raws, segSize, nil
}

// deploymentSegmentSize reads the wal_segment_size recorded on the
// segment manifest at anyKey. The size is cluster-wide and constant, so
// one manifest is representative. Returns the 16 MiB default when the
// key is empty, unreadable, or records an invalid size.
// maxSegmentSizeProbes bounds how many manifests deploymentSegmentSize
// will open looking for a readable one. The value is cluster-wide and
// constant, so the first readable manifest answers it; the retries
// exist so ONE unreadable object cannot decide the answer.
const maxSegmentSizeProbes = 8

// deploymentSegmentSize reads the cluster's wal_segment_size from any
// readable segment manifest. The second return says whether ANY
// candidate manifest could be fetched and parsed at all — which is a
// different question from whether one carried a usable size.
//
// The distinction matters. A manifest that parses but records no
// segment_size (or an invalid one) is a LEGACY manifest, written before
// the field existed; the 16 MiB default is the right and historical
// assumption there, and refusing would break every old repo. A manifest
// that cannot be fetched or parsed at all tells us nothing, and
// assuming the default is a guess dressed as a fact.
//
// It probes several keys rather than one. The value is cluster-wide, so
// any readable manifest gives it — but the previous version tried
// exactly one key (whichever the backend happened to list first) and
// silently fell back to the 16 MiB default when that one Get, read or
// parse failed. A single transient 503 or one torn object therefore
// decided the segment size for the whole command.
//
// That fallback is not a small error, because segment NUMBERS are
// derived from the size (segNum = logID * 4GiB/size + segInLog):
//
//   - on a 64 MiB cluster, assuming 16 MiB spreads consecutive segments
//     across a 256-stride grid and `wal audit` reports a fabricated
//     192-segment gap at every log-id boundary — exiting 9 and writing
//     a wal.gap_detected event into the audit chain on every cron run;
//   - on a 1 MiB cluster the assumption COLLIDES distinct segments onto
//     the same number, which can mask a real gap. That direction is
//     worse, and it is silent.
//
// Callers must act on the bool rather than take the default on trust.
func deploymentSegmentSize(ctx context.Context, sp storage.StoragePlugin, keys []string) (size int64, readAny bool) {
	probes := 0
	for _, key := range keys {
		if key == "" {
			continue
		}
		if probes >= maxSegmentSizeProbes {
			break
		}
		probes++
		rc, err := sp.Get(ctx, key)
		if err != nil {
			continue
		}
		raw, rerr := storage.ReadAllLimited(rc, storage.MaxRecordBytes)
		_ = rc.Close()
		if rerr != nil {
			continue
		}
		m, perr := walsink.ParseSegmentManifest(raw)
		if perr != nil {
			continue
		}
		// Parsed. Whatever it says about the size, the backend is
		// readable and we are not guessing blind.
		readAny = true
		if walsink.ValidSegmentSize(m.SegmentSize) {
			return m.SegmentSize, true
		}
		// Legacy manifest with no recorded size: keep probing in case a
		// newer sibling carries one, but the default is already a
		// defensible answer.
	}
	return walsink.DefaultSegmentSize, readAny
}

// summariseTimelines counts segments per timeline. For the at-a-
// glance "what TLIs do I have?" line the list summary prints first.
type walTimelineSummary struct {
	Timeline       uint32 `json:"timeline"`
	SegmentCount   int    `json:"segment_count"`
	LowestSegment  uint64 `json:"lowest_segment"`
	HighestSegment uint64 `json:"highest_segment"`
}

func summariseTimelines(segs []walSegment) []walTimelineSummary {
	by := map[uint32]*walTimelineSummary{}
	for _, s := range segs {
		ts, ok := by[s.Timeline]
		if !ok {
			by[s.Timeline] = &walTimelineSummary{
				Timeline:       s.Timeline,
				SegmentCount:   1,
				LowestSegment:  s.SegmentNumber,
				HighestSegment: s.SegmentNumber,
			}
			continue
		}
		ts.SegmentCount++
		if s.SegmentNumber < ts.LowestSegment {
			ts.LowestSegment = s.SegmentNumber
		}
		if s.SegmentNumber > ts.HighestSegment {
			ts.HighestSegment = s.SegmentNumber
		}
	}
	out := make([]walTimelineSummary, 0, len(by))
	for _, v := range by {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timeline < out[j].Timeline })
	return out
}

type walListBody struct {
	Deployment string               `json:"deployment"`
	Timelines  []walTimelineSummary `json:"timelines"`
	GapCount   int                  `json:"gap_count"`
	Gaps       []walGap             `json:"gaps,omitempty"`
	// GapsTruncated is set when Gaps was cut at maxReportedGaps; GapCount
	// is still the true total.
	GapsTruncated bool            `json:"gaps_truncated,omitempty"`
	Segments      []walSegmentRow `json:"segments,omitempty"`
	// SegmentCount and SegmentsTruncated are set only when Segments was
	// cut at --limit; SegmentCount is then the true total.
	SegmentCount      int  `json:"segment_count,omitempty"`
	SegmentsTruncated bool `json:"segments_truncated,omitempty"`
}

// WriteText renders the WAL inventory — per-timeline counts plus any gap
// findings — as human-readable text to w.
func (b walListBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	fmt.Fprintf(bw, "WAL inventory for %s\n", b.Deployment)
	if len(b.Timelines) == 0 {
		fmt.Fprintln(bw, "  no segments committed")
		_, err := io.WriteString(w, bw.String())
		return err
	}
	for _, t := range b.Timelines {
		fmt.Fprintf(bw, "  TLI %d: %d segments (#%d..#%d)\n",
			t.Timeline, t.SegmentCount, t.LowestSegment, t.HighestSegment)
	}
	if b.GapCount == 0 {
		fmt.Fprintln(bw, "  ✓ no gaps detected")
	} else {
		fmt.Fprintf(bw, "  ✗ %d gap(s):\n", b.GapCount)
		for _, g := range b.Gaps {
			fmt.Fprintf(bw, "      TLI %d: segments #%d..#%d (%d missing)\n",
				g.Timeline, g.StartSegment, g.EndSegment, g.MissingCount)
		}
		if b.GapsTruncated {
			fmt.Fprintf(bw, "      ... %d more gap(s) not listed\n", b.GapCount-len(b.Gaps))
		}
	}
	if len(b.Segments) > 0 {
		fmt.Fprintln(bw, "")
		for _, s := range b.Segments {
			fmt.Fprintf(bw, "  %s  TLI %d  %s -> %s\n",
				s.SegmentName, s.Timeline, s.StartLSN, s.EndLSN)
		}
		if b.SegmentsTruncated {
			fmt.Fprintf(bw, "  ... %d of %d segments shown (raise --limit, or 0 for all)\n",
				len(b.Segments), b.SegmentCount)
		}
	}
	fmt.Fprintln(bw, "")
	fmt.Fprintln(bw, "  Only complete segments are listed: the one PostgreSQL is writing now is")
	fmt.Fprintln(bw, "  committed when it fills (see `wal list --help` for archive_timeout).")
	_, err := io.WriteString(w, bw.String())
	return err
}

// newWalRepairCmd implements `pg_hardstorage wal repair <deployment>`.
// Recreates a dropped replication slot and reports the gap (if any)
// between the slot's new restart_lsn and the LSN we last archived.
//
// This is the v0.1 minimum: confirm slot existence, create if absent
// (idempotent), report any gap. Future revisions add explicit
// "rebootstrap from last backup's stop_lsn" mechanics.
func newWalRepairCmd() *cobra.Command {
	var (
		pgConn   string
		repoURL  string
		slotName string
	)
	c := &cobra.Command{
		Use:          "repair <deployment>",
		Short:        "Recreate a missing replication slot; report any LSN gap",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWalRepair(cmd, args[0], pgConn, repoURL, slotName)
		},
	}
	c.Flags().StringVar(&pgConn, "pg-connection", "",
		"libpq connection string for the source PostgreSQL (required)")
	_ = c.MarkFlagRequired("pg-connection")
	c.Flags().StringVar(&repoURL, "repo", "",
		"repository URL — used to compute the gap from the highest archived segment (required)")
	_ = c.MarkFlagRequired("repo")
	c.Flags().StringVar(&slotName, "slot", "",
		"replication slot name (default: pg_hardstorage_<deployment>)")
	return c
}

func runWalRepair(cmd *cobra.Command, deployment, pgConn, repoURL, slotName string) error {
	d := DispatcherFrom(cmd)
	if err := validateWALDeployment("wal repair", deployment); err != nil {
		return err
	}
	if slotName == "" {
		slotName = walStreamAppName(deployment)
	}

	// Probe IDENTIFY_SYSTEM up-front so a bad DSN is caught before
	// we touch the slot.
	idConn, err := pg.Connect(cmd.Context(), pgConn, pg.ModeReplication)
	if err != nil {
		return output.NewError("connect.replication",
			fmt.Sprintf("wal repair: %v", err)).Wrap(err)
	}
	identity, err := pg.IdentifySystem(cmd.Context(), idConn)
	_ = idConn.Close(cmd.Context())
	if err != nil {
		return output.NewError("pg.identify_failed",
			fmt.Sprintf("wal repair: IDENTIFY_SYSTEM: %v", err)).Wrap(err)
	}

	// Compute the highest archived LSN from the repo BEFORE
	// touching the slot. This is what we hand to EnsureSlot as
	// "lastConfirmedLSN": it's the operator's notion of "we have
	// WAL up to here on disk; tell me whether the slot has fallen
	// behind that".
	_, sp, err := repo.Open(cmd.Context(), repoURL)
	if err != nil {
		return mapRepoOpenErr(repoURL, err)
	}
	defer sp.Close()
	// Use the SAME frontier lookup the leader-follow coordinator uses
	// (archiveFrontierForLeader), not a raw HighestArchivedLSN — so the
	// two agree across a failover boundary. `wal repair` is what an
	// operator runs right after a promotion, on the freshly-promoted
	// timeline where NOTHING is archived yet: a raw HighestArchivedLSN
	// on the current TLI returns found=false → frontier 0, and the gap
	// analysis below would then report the whole slot restart_lsn as a
	// bogus gap starting at 0/0 (polluting the v1 monitoring contract on
	// the exact command run during a failover). archiveFrontierForLeader
	// falls back to the frontier of the timeline we branched from, which
	// is the true "we have WAL up to here on disk" position; it returns
	// 0 only on a genuine bootstrap (nothing archived on any timeline).
	highestEnd, listErr := archiveFrontierForLeader(cmd.Context(), sp,
		deployment, uint32(identity.Timeline))
	if listErr != nil {
		return output.NewError("repo.list_failed",
			fmt.Sprintf("wal repair: list segments: %v", listErr)).Wrap(listErr)
	}

	// EnsureSlot is the Mechanism 2 primitive: probes the
	// slot, recreates with RESERVE_WAL if missing, returns the gap
	// analysis. We open the two connections it needs (regular for
	// pg_replication_slots, replication for CREATE_REPLICATION_SLOT)
	// and close them once we have the result.
	regConn, err := pg.Connect(cmd.Context(), pgConn, pg.ModeRegular)
	if err != nil {
		return output.NewError("connect.regular",
			fmt.Sprintf("wal repair: %v", err)).Wrap(err)
	}
	defer regConn.Close(cmd.Context())
	slotConn, err := pg.Connect(cmd.Context(), pgConn, pg.ModeReplication)
	if err != nil {
		return output.NewError("connect.replication",
			fmt.Sprintf("wal repair: open replication conn: %v", err)).Wrap(err)
	}
	defer slotConn.Close(cmd.Context())

	cont, err := replication.EnsureSlot(cmd.Context(), regConn, slotConn, slotName, highestEnd)
	if err != nil {
		return output.NewError("wal.slot_repair_failed",
			fmt.Sprintf("wal repair: %v", err)).Wrap(err)
	}

	body := walRepairBody{
		Deployment:      deployment,
		Slot:            slotName,
		Timeline:        uint32(identity.Timeline),
		HighestArchived: highestEnd.String(),
		Outcome:         string(cont.Outcome),
		SlotPresent:     true, // EnsureSlot guarantees the slot exists post-call
	}
	if cont.Slot != nil {
		body.SlotRestartLSN = cont.Slot.RestartLSN
		body.SlotActive = cont.Slot.Active
	}

	// Gap interpretation:
	//   - cont.GapBytes > 0 → slot's restart_lsn is AHEAD of the
	//     highest archived LSN (we hand-rolled lastConfirmedLSN as
	//     highestEnd). That means PG advanced past the last byte
	//     we have on disk → archive missed those bytes → real gap.
	//     SlotMinusArchivedBytes is positive (slot ahead of archive).
	//   - cont.GapBytes == 0 → either SlotFound, OR SlotRecreated
	//     where lastConfirmedLSN >= restart_lsn (we're past PG's
	//     position; no gap in the archive's favor). The signed
	//     SlotMinusArchivedBytes preserves the legacy
	//     "slot is N bytes behind archive" diagnostic for the
	//     latter case.
	if cont.Slot != nil && cont.Slot.RestartLSN != "" {
		slotLSN, parseErr := pglogrepl.ParseLSN(cont.Slot.RestartLSN)
		if parseErr == nil {
			body.SlotMinusArchivedBytes = int64(slotLSN) - int64(highestEnd)
			if cont.HasGap() {
				body.GapDetected = true
				body.GapBytes = cont.GapBytes
				body.GapStartLSN = cont.GapStartLSN.String()
				body.GapEndLSN = cont.GapEndLSN.String()
			}
		}
	}
	return d.Result(output.NewResult(cmd.CommandPath()).WithBody(body))
}

type walRepairBody struct {
	Deployment      string `json:"deployment"`
	Slot            string `json:"slot"`
	Timeline        uint32 `json:"timeline"`
	HighestArchived string `json:"highest_archived_lsn"`

	// Outcome is the Mechanism 2 strategy outcome:
	//   "found"     — slot existed (Strategy A/B), no recreation
	//   "recreated" — slot was missing, recreated with RESERVE_WAL
	// The string value is part of the v1 contract; renaming it
	// would break monitoring scripts that pivot on it.
	Outcome string `json:"outcome,omitempty"`

	// Existing v0.1 fields — kept for back-compat. SlotPresent is
	// now always true post-EnsureSlot (EnsureSlot guarantees the
	// slot exists when it returns nil error).
	SlotPresent            bool   `json:"slot_present"`
	SlotActive             bool   `json:"slot_active"`
	SlotRestartLSN         string `json:"slot_restart_lsn,omitempty"`
	SlotMinusArchivedBytes int64  `json:"slot_minus_archived_bytes"`
	GapDetected            bool   `json:"gap_detected"`

	// Newer fields giving the gap structurally. GapBytes is
	// unsigned (a real gap is always non-negative — it's the slot
	// AHEAD of the archive). GapStartLSN / GapEndLSN are the
	// archive's last-known and the slot's current restart_lsn
	// respectively, in PG LSN string form.
	GapBytes    uint64 `json:"gap_bytes,omitempty"`
	GapStartLSN string `json:"gap_start_lsn,omitempty"`
	GapEndLSN   string `json:"gap_end_lsn,omitempty"`
}

// WriteText renders the WAL repair outcome — slot state and any structural
// gap detail — as human-readable text to w.
func (b walRepairBody) WriteText(w io.Writer) error {
	bw := &strings.Builder{}
	fmt.Fprintln(bw, "✓ wal repair complete")
	fmt.Fprintf(bw, "  Deployment:        %s\n", b.Deployment)
	fmt.Fprintf(bw, "  Slot:              %s\n", b.Slot)
	if b.Outcome != "" {
		fmt.Fprintf(bw, "  Outcome:           %s\n", b.Outcome)
	}
	fmt.Fprintf(bw, "  Slot present:      %t\n", b.SlotPresent)
	fmt.Fprintf(bw, "  Slot active:       %t\n", b.SlotActive)
	if b.SlotRestartLSN != "" {
		fmt.Fprintf(bw, "  Slot restart_lsn:  %s\n", b.SlotRestartLSN)
	}
	fmt.Fprintf(bw, "  Highest archived:  %s\n", b.HighestArchived)
	if b.GapDetected {
		fmt.Fprintf(bw, "  ✗ GAP detected: slot advanced %d bytes past archive (%s → %s)\n",
			b.GapBytes, b.GapStartLSN, b.GapEndLSN)
	} else {
		fmt.Fprintf(bw, "  ✓ no gap (slot %d bytes %s archive)\n",
			absI64(b.SlotMinusArchivedBytes),
			gapDirection(b.SlotMinusArchivedBytes))
	}
	_, err := io.WriteString(w, strings.TrimRight(bw.String(), "\n"))
	return err
}

func absI64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func gapDirection(n int64) string {
	switch {
	case n > 0:
		return "ahead of"
	case n < 0:
		return "behind"
	}
	return "even with"
}
