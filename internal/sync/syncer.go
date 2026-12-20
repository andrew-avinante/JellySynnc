package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/andrew-avinante/JellySynnc/internal/config"
	"github.com/andrew-avinante/JellySynnc/internal/db"
	"github.com/andrew-avinante/JellySynnc/internal/jellyfin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

type Syncer struct {
	mu      sync.Mutex
	cfg     *config.Config
	db      *sqlx.DB
	target  *jellyfin.Client
	remotes map[string]*jellyfin.Client
	debug   *debugCollector
}

// New constructs a Syncer from the given config and database handle, initialising
// one Jellyfin client per configured remote and one for the target server.
func New(cfg *config.Config, db *sqlx.DB) *Syncer {
	remotes := make(map[string]*jellyfin.Client, len(cfg.GetRemotes()))
	for _, r := range cfg.GetRemotes() {
		remotes[r.GetID()] = jellyfin.NewClient(r.GetAPIURL(), r.GetAPIKey())
	}
	return &Syncer{
		cfg:     cfg,
		db:      db,
		target:  jellyfin.NewClient(cfg.GetTarget().GetURL(), cfg.GetTarget().GetAPIKey()),
		remotes: remotes,
		debug:   newDebugCollector(cfg.GetDebugTitles()),
	}
}

// Run executes a full sync cycle: it builds coverage maps for the target server,
// fetches all items from every configured remote, writes missing .strm files, and
// removes .strm files whose source items have disappeared from their remote.
// A sync-run record is inserted at the start and finalised (with status and counts)
// on return, even when an error occurs.
func (s *Syncer) Run(ctx context.Context) error {
	return s.RunWithReport(ctx, nil)
}

// RunWithReport optionally writes the conflicts detected in the scanned inventory.
func (s *Syncer) RunWithReport(ctx context.Context, out io.Writer) (retErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.debug = newDebugCollector(s.cfg.GetDebugTitles())
	runID, err := s.startRun()
	if err != nil {
		return err
	}
	var itemsAdded, itemsRemoved int
	defer func() { s.finishRun(runID, itemsAdded, itemsRemoved, retErr) }()

	// Coverage of what already exists on the target server.
	targetIndex, err := s.buildTargetIndex(ctx)
	if err != nil {
		return fmt.Errorf("building target index: %w", err)
	}

	// Previously synced items, decoded once for the write and removal passes.
	syncedItems, err := db.GetAllSyncedItems(s.db)
	if err != nil {
		return fmt.Errorf("loading synced items: %w", err)
	}
	presence := make(remoteIndex)
	candidates, ordered, scanErr := s.buildCandidateMap(ctx, presence)
	if err := ctx.Err(); err != nil {
		return err
	}
	multiResolution := newMultiResolutionSet(candidates, targetIndex)
	groups := groupCandidates(ordered)
	state, err := s.reconcile(groups, syncedItems, presence)
	if err != nil {
		return errors.Join(scanErr, err)
	}
	itemsAdded, err = s.writeGroups(ctx, groups, targetIndex, multiResolution, state, scanErr == nil)
	retErr = errors.Join(scanErr, err, ctx.Err())
	if retErr == nil {
		itemsRemoved, retErr = s.removeMissing(syncedItems, state, presence)
	}

	if retErr == nil {
		report := state.report(groups)
		report.RowsConsolidated, err = db.ConsolidateSyncedItems(s.db)
		if err != nil {
			return fmt.Errorf("consolidating duplicate tracking rows: %w", err)
		}
		if err := report.write(out); err != nil {
			return fmt.Errorf("writing reconciliation report: %w", err)
		}
	}

	if err := s.debug.write(s.cfg.GetDebugOutputPath(), targetIndex, multiResolution); err != nil {
		slog.Warn("writing debug report", "err", err)
	}
	return retErr
}

// Verify reconciles the synced_items table against reality on the target. A synced
// row is stale when its .strm file is missing on disk OR the target server no
// longer indexes the item by provider key. Stale rows are always logged; when apply
// is true they are deleted from the database. The .strm files themselves are left
// untouched: a missing one is already gone, and a present-but-unindexed one is left
// for the next sync to re-evaluate.
func (s *Syncer) Verify(ctx context.Context, apply bool) error {
	targetIndex, err := s.buildTargetIndex(ctx)
	if err != nil {
		return fmt.Errorf("building target index: %w", err)
	}

	syncedItems, err := db.GetAllSyncedItems(s.db)
	if err != nil {
		return fmt.Errorf("loading synced items: %w", err)
	}

	stale := findStale(syncedItems, targetIndex)
	logStale(stale, apply)

	removed := 0
	if apply {
		removed = s.deleteStale(stale)
	}
	slog.Info("verify complete",
		"checked", len(syncedItems), "stale", len(stale), "removed", removed, "apply", apply)
	return nil
}

// startRun logs the start of a sync cycle and inserts a "running" sync-run record,
// returning its ID for later finalisation.
func (s *Syncer) startRun() (string, error) {
	slog.Info("sync started")
	runID := uuid.New().String()
	if err := db.InsertSyncRun(s.db, db.SyncRun{
		ID:        runID,
		StartedAt: time.Now(),
		Status:    "running",
	}); err != nil {
		return "", fmt.Errorf("inserting sync run: %w", err)
	}
	return runID, nil
}

// finishRun finalises the sync-run record with status and counts. A non-nil
// retErr marks the run as errored and stores its message.
func (s *Syncer) finishRun(runID string, itemsAdded, itemsRemoved int, retErr error) {
	status := "ok"
	var errMsg *string
	if retErr != nil {
		status = "error"
		msg := retErr.Error()
		errMsg = &msg
	}
	slog.Info("sync complete", "status", status, "added", itemsAdded, "removed", itemsRemoved)
	if err := db.FinalizeSyncRun(s.db, runID, status, itemsAdded, itemsRemoved, errMsg); err != nil {
		slog.Warn("finalizing sync run", "err", err)
	}
}

// deleteStale removes the database row for each stale item, returning how many were
// deleted. The .strm files are intentionally not touched. Failures are logged and
// skipped so one bad row doesn't abort the rest.
func (s *Syncer) deleteStale(stale []staleItem) int {
	removed := 0
	for _, item := range stale {
		if err := db.DeleteSyncedItem(s.db, item.Row.ID); err != nil {
			slog.Warn("deleting synced item", "id", item.Row.ID, "err", err)
			continue
		}
		removed++
	}
	return removed
}

// buildTargetIndex fetches every leaf item from every library on the target server
// and returns a TargetIndex for coverage lookups during the sync write and removal passes.
func (s *Syncer) buildTargetIndex(ctx context.Context) (*TargetIndex, error) {
	index := NewTargetIndex()

	libs, err := s.target.GetLibraries(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting target libraries: %w", err)
	}

	var mediaItems []jellyfin.MediaItem
	for _, lib := range libs {
		items, err := s.target.GetLeafItems(ctx, lib.ID)
		if err != nil {
			return nil, fmt.Errorf("target library %q: %w", lib.Name, err)
		}
		mediaItems = append(mediaItems, items...)
	}

	for _, item := range mediaItems {
		index.Add(item)
		s.debug.addTarget(item)
	}

	return index, nil
}

// buildCandidateMap fetches all leaf items from every configured remote and indexes
// them by (providerKey, resolution). Items without provider IDs are either skipped
// or assigned a synthetic "jellyfin_<remoteID>" ID when sync_unknown_provider_ids
// is enabled for the library mapping. Each map entry holds all remote candidates
// that share the same key so pickWinner can choose between them.
func (s *Syncer) buildCandidateMap(ctx context.Context, presence remoteIndex) (candidateMap, []candidate, error) {
	var ordered []candidate
	var problems []error
	out := newCandidateMap()

	for _, remote := range s.cfg.GetRemotes() {
		client := s.remotes[remote.GetID()]
		libs, err := client.GetLibraries(ctx)
		if err != nil {
			problems = append(problems, fmt.Errorf("remote %s: %w", remote.ID, err))
			continue
		}

		libIndex := buildLibraryIndex(libs)

		for _, mapping := range remote.GetLibraryMappings() {
			libID, ok := libIndex[strings.ToLower(strings.TrimSpace(mapping.GetRemoteName()))]
			if !ok {
				problems = append(problems, fmt.Errorf("remote %s missing library %q", remote.ID, mapping.RemoteName))
				continue
			}

			slog.Info("fetching items", "library", mapping.GetRemoteName(), "remote_id", remote.GetID())
			items, err := client.GetLeafItems(ctx, libID)
			if err != nil {
				problems = append(problems, fmt.Errorf("remote %s library %q: %w", remote.ID, mapping.RemoteName, err))
				continue
			}

			for _, item := range items {
				presence.observe(remote.ID, item)
				s.debug.addRemote(remote.GetID(), item)
				if c, ok := out.add(item, remote, mapping); ok {
					ordered = append(ordered, c)
				}
			}
		}
	}

	return out, ordered, errors.Join(problems...)
}

// pickWinner selects the preferred candidate from a slice that share the same
// provider key and resolution. Tie-breaker fields from the config are evaluated
// in order; the first candidate whose field value matches is returned. If no
// tie-breaker matches, the first candidate in the slice is used.
func (s *Syncer) pickWinner(candidates []candidate) candidate {
	for _, tb := range s.cfg.GetTieBreakerFields() {
		for _, c := range candidates {
			switch strings.ToLower(tb.GetField()) {
			case "encoding":
				if strings.EqualFold(c.Item.Encoding, tb.GetValue()) {
					return c
				}
			case "resolution":
				if strings.EqualFold(c.Item.Resolution, tb.GetValue()) {
					return c
				}
			}
		}
	}
	return candidates[0]
}

// findExistingLocalPath returns the directory of a previously synced strm for
// this item so multi-resolution variants land alongside existing files.
func findExistingLocalPath(pk string, itemProviderIDs map[string]string, providerKeyToDir map[string]string) string {
	if dir, ok := providerKeyToDir[pk]; ok {
		return dir
	}
	for k, v := range itemProviderIDs {
		if dir, ok := providerKeyToDir[providerKey(k, v)]; ok {
			return dir
		}
	}
	return ""
}

// providerKey builds the canonical "type:id" string used to key items by provider ID.
func providerKey(k, v string) string {
	return strings.ToLower(strings.TrimSpace(k)) + ":" + strings.ToLower(strings.TrimSpace(v))
}

// isCollectionKey reports whether a provider-ID key identifies a collection
// (e.g. "tmdbcollection", "tvdbcollection") rather than a single item. Collection
// IDs are shared by every movie in a franchise, so keying coverage or candidates
// on them makes one synced movie falsely cover its still-missing siblings.
func isCollectionKey(k string) bool {
	return strings.HasSuffix(strings.ToLower(k), "collection")
}

// marshalProviderIDs serialises a provider-ID map to its JSON string representation
// for storage in the database.
func marshalProviderIDs(ids map[string]string) (string, error) {
	data, err := json.Marshal(ids)
	return string(data), err
}

// buildLibraryIndex returns a case-insensitive name-to-ID map for a set of libraries.
func buildLibraryIndex(libs []jellyfin.Library) map[string]string {
	index := make(map[string]string, len(libs))
	for _, lib := range libs {
		index[strings.ToLower(strings.TrimSpace(lib.Name))] = lib.ID
	}
	return index
}

// findStale returns the synced rows that are no longer backed by reality on the
// target, each paired with the reason it was flagged.
func findStale(rows []db.SyncedItem, target *TargetIndex) []staleItem {
	var stale []staleItem
	for _, row := range rows {
		if reason, ok := staleReason(row, target); ok {
			stale = append(stale, staleItem{Row: row, Reason: reason})
		}
	}
	return stale
}

// staleReason reports whether a synced row is stale and why. A row is stale when its
// .strm file is missing OR a conclusive target check finds no matching provider key.
// The target check is inconclusive (and so never flags "not on target") when the row
// has no real provider IDs to match — only synthetic "jellyfin_*" or collection keys,
// neither of which exist on the target. A row whose provider_ids JSON is corrupt
// can't be checked against the target at all: it's flagged stale only if its file is
// also missing, otherwise skipped (logged) to avoid deleting a row we can't verify.
func staleReason(row db.SyncedItem, target *TargetIndex) (string, bool) {
	fileMissing := strmFileMissing(row.StrmPath)

	pids, ok := decodeProviderIDs(row.ProviderIDs)
	if !ok {
		if fileMissing {
			return "strm file missing (provider_ids corrupt)", true
		}
		slog.Warn("corrupt provider_ids, skipping target check", "id", row.ID)
		return "", false
	}

	onTarget, checkable := targetCovers(pids, row.Resolution, target)
	notOnTarget := checkable && !onTarget
	switch {
	case fileMissing && notOnTarget:
		return "strm file missing and not on target", true
	case fileMissing:
		return "strm file missing", true
	case notOnTarget:
		return "not on target", true
	default:
		return "", false
	}
}

// logStale logs each stale row with its reason. dry_run is true when no deletion
// will follow, so the output makes clear whether rows are being removed or only
// reported.
func logStale(stale []staleItem, apply bool) {
	for _, item := range stale {
		slog.Info("stale synced item",
			"reason", item.Reason,
			"remote_id", item.Row.RemoteID,
			"resolution", item.Row.Resolution,
			"strm_path", item.Row.StrmPath,
			"id", item.Row.ID,
			"dry_run", !apply)
	}
}

// targetCovers reports whether any of the row's provider keys (at its resolution, or
// at any resolution) is present on the target. checkable is false when the row has no
// real provider IDs to test — only synthetic or collection keys are skipped — so the
// caller can distinguish "confirmed absent" from "couldn't check".
func targetCovers(pids map[string]string, resolution string, target *TargetIndex) (covered, checkable bool) {
	for k, v := range pids {
		if isCollectionKey(k) || isSyntheticKey(k) {
			continue
		}
		checkable = true
		pk := providerKey(k, v)
		if target.Has(candidateKey{ProviderKey: pk, Resolution: resolution}) || target.HasProviderKey(pk) {
			return true, true
		}
	}
	return false, checkable
}

// isSyntheticKey reports whether a provider-ID key is a synthetic "jellyfin_<remoteID>"
// identifier injected for items with no real provider IDs (sync_unknown_provider_ids).
// Such keys exist only in this DB, never on the target, so they can't confirm presence.
func isSyntheticKey(k string) bool {
	return strings.HasPrefix(k, "jellyfin_")
}

// strmFileMissing reports whether the file at path does not exist. A stat error other
// than "not found" (e.g. a permission error) returns false so an inconclusive check
// never flags the row for deletion.
func strmFileMissing(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return false
}

// decodeProviderIDs unmarshals the JSON provider-ID map stored on a synced row.
// ok is false when the JSON is corrupt.
func decodeProviderIDs(raw string) (map[string]string, bool) {
	var pids map[string]string
	if err := json.Unmarshal([]byte(raw), &pids); err != nil {
		return nil, false
	}
	return pids, true
}
