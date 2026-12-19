package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/andrew-avinante/JellySynnc/internal/db"
	"github.com/andrew-avinante/JellySynnc/internal/strm"
	"github.com/google/uuid"
)

type inventory struct {
	byGroup  map[int]db.SyncedItem
	used     stringSet
	blocked  map[int]bool
	renamed  map[int]string
	verified map[int]string
	problems []error
	// A tracked path must still belong to a configured output directory.
	roots map[string]string
}

func digest(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content))) }

type sourceKey struct{ remote, id, res string }

func (s *Syncer) reconcile(groups [][]candidate, rows []db.SyncedItem) (*inventory, error) {
	state := &inventory{renamed: map[int]string{}, byGroup: map[int]db.SyncedItem{}, used: newStringSet(), blocked: map[int]bool{}, roots: map[string]string{}, verified: map[int]string{}}
	paths := map[string]db.SyncedItem{}
	sources := map[sourceKey]int{}
	aliases := map[candidateKey]int{}
	urls := map[string]map[string]int{}
	for _, r := range s.cfg.Remotes {
		for _, m := range r.LibraryMappings {
			if m.LocalPath == "" {
				return nil, fmt.Errorf("empty local_path for %s", m.RemoteName)
			}
			urls[filepath.Clean(m.LocalPath)] = map[string]int{}
		}
	}
	for i, group := range groups {
		for _, c := range group {
			sources[sourceKey{c.Remote.ID, c.Item.JellyfinID, c.Item.Resolution}] = i
			for _, pk := range identityKeys(c.Item.ProviderIDs) {
				aliases[candidateKey{typedProviderKey(c.Item.Type, pk), c.Item.Resolution}] = i
			}
			url, err := strm.BuildURL(c.Item.FilePath, c.Remote)
			if err != nil {
				continue
			}
			index := urls[filepath.Clean(c.LibraryMapping.LocalPath)]
			if other, ok := index[url]; ok && other != i {
				index[url] = -1
			} else {
				index[url] = i
			}
		}
	}
	for _, row := range rows {
		path := filepath.Clean(row.StrmPath)
		if _, exists := paths[path]; exists {
			return nil, fmt.Errorf("multiple rows claim %s", path)
		}
		paths[path] = row
		for _, remote := range s.cfg.Remotes {
			if remote.ID != row.RemoteID {
				continue
			}
			for _, m := range remote.LibraryMappings {
				root := filepath.Clean(m.LocalPath)
				rel, err := filepath.Rel(root, path)
				if err == nil && filepath.IsLocal(rel) && filepath.Ext(path) == ".strm" {
					state.roots[row.ID] = root
				}
			}
		}
	}
	// Scan even when Jellyfin already indexes these streams. A rebuilt DB
	// needs ownership records before the target coverage check can skip them.
	for root, index := range urls {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root && errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() || !d.Type().IsRegular() || filepath.Ext(path) != ".strm" {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Size() > 65536 {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			content := strings.TrimSpace(string(data))
			i, matched := index[content]
			row, tracked := paths[path]
			if tracked {
				if state.roots[row.ID] != root {
					return nil
				}
				if row.ContentHash != "" && row.ContentHash != digest(content) {
					state.problems = append(state.problems, fmt.Errorf("tracked stream changed externally: %s", path))
					return nil
				}
				if row.ContentHash == "" && !matched {
					return nil
				}
			} else if !matched || i < 0 {
				return nil
			}
			if matched && i >= 0 {
				if tracked {
					state.used.add(row.ID)
				}
				if existing, ok := state.byGroup[i]; ok && existing.StrmPath != path {
					state.blocked[i] = true
					slog.Warn("multiple existing streams for one item; leaving untouched", "path", path)
					return nil
				}
				state.verified[i] = digest(content)
				row.StrmPath = path
				state.byGroup[i] = row
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("scanning streams: %w", err)
		}
	}
	// A moved source or missing file may no longer have a matching URL.
	for _, row := range rows {
		if state.used.has(row.ID) || state.roots[row.ID] == "" {
			continue
		}
		i, ok := sources[sourceKey{row.RemoteID, row.JellyfinItemID, row.Resolution}]
		if !ok && row.MediaType != "" {
			ids, _ := decodeProviderIDs(row.ProviderIDs)
			for _, pk := range identityKeys(ids) {
				i, ok = aliases[candidateKey{typedProviderKey(row.MediaType, pk), row.Resolution}]
				if ok {
					break
				}
			}
		}
		if !ok {
			continue
		}
		if existing, found := state.byGroup[i]; found {
			// Reuse the original row when a verified pointer was renamed on disk.
			if existing.ID == "" && state.verified[i] == row.ContentHash && row.ContentHash != "" && strmFileMissing(row.StrmPath) {
				state.renamed[i] = existing.StrmPath
				state.byGroup[i] = row
			}
			continue
		}
		if row.ContentHash == "" && !strmFileMissing(row.StrmPath) {
			continue
		}
		state.byGroup[i] = row
	}
	return state, nil
}

func (s *Syncer) writeGroups(ctx context.Context, groups [][]candidate, target *TargetIndex, multi multiResolutionSet, state *inventory, complete bool) (int, error) {
	problems := state.problems
	added := 0
	for i, group := range groups {
		if err := ctx.Err(); err != nil {
			return added, err
		}
		if state.blocked[i] {
			continue
		}
		row, exists := state.byGroup[i]
		if exists && row.ID != "" {
			state.used.add(row.ID)
		}
		if exists && !complete {
			continue
		}
		var valid []candidate
		covered, variant := false, false
		for _, c := range group {
			for _, pk := range identityKeys(c.Item.ProviderIDs) {
				key := candidateKey{pk, c.Item.Resolution}
				covered = covered || target.covers(key, c.Item, multi)
				variant = variant || multi[pk]
			}
			if _, err := strm.BuildURL(c.Item.FilePath, c.Remote); err == nil {
				valid = append(valid, c)
			}
		}
		if !exists && covered {
			continue
		}
		if len(valid) == 0 {
			problems = append(problems, fmt.Errorf("no usable path for %q; check root_start", group[0].Item.Name))
			continue
		}
		// Keep existing files in their configured root even when mappings differ.
		if exists {
			local := valid[:0]
			for _, c := range valid {
				rel, err := filepath.Rel(c.LibraryMapping.LocalPath, row.StrmPath)
				if err == nil && filepath.IsLocal(rel) {
					local = append(local, c)
				}
			}
			if len(local) == 0 {
				problems = append(problems, fmt.Errorf("existing stream outside available mappings: %s", row.StrmPath))
				continue
			}
			valid = local
		}
		winner := s.pickWinner(valid)
		// During adoption preserve the exact live URL, even when another
		// source is preferred. A future sync may then repoint it safely.
		if row.ContentHash == "" && state.verified[i] != "" {
			for _, c := range valid {
				url, _ := strm.BuildURL(c.Item.FilePath, c.Remote)
				if digest(url) == state.verified[i] {
					winner = c
					break
				}
			}
		}

		suffix := ""
		if variant {
			suffix = winner.Item.Resolution
		}
		path := row.StrmPath
		if moved := state.renamed[i]; moved != "" {
			path = moved
		}
		if !exists {
			var err error
			path, err = strm.BuildPath(winner.Item, winner.LibraryMapping.LocalPath, winner.Remote, suffix)
			if err != nil {
				problems = append(problems, err)
				continue
			}
		}
		changed, err := s.saveStream(winner, row, path, exists, state.verified[i])
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if changed {
			added++
		}
	}
	return added, errors.Join(problems...)
}

func (s *Syncer) saveStream(c candidate, old db.SyncedItem, path string, exists bool, verified string) (bool, error) {
	content, err := strm.BuildURL(c.Item.FilePath, c.Remote)
	if err != nil {
		return false, err
	}
	ids, err := marshalProviderIDs(c.Item.ProviderIDs)
	if err != nil {
		return false, err
	}
	row := old
	row.RemoteID = c.Remote.ID
	row.JellyfinItemID = c.Item.JellyfinID
	row.ProviderIDs = ids
	row.MediaType = c.Item.Type
	row.Resolution = c.Item.Resolution
	row.Encoding = c.Item.Encoding
	row.StrmPath = path
	row.ContentHash = digest(content)
	changed := false
	if verified != row.ContentHash {
		changed, err = installStream(c.LibraryMapping.LocalPath, path, content, exists, old.ContentHash)
	}
	if err != nil {
		return false, err
	}
	if old.ID == "" {
		row.ID = uuid.NewString()
		err = db.InsertSyncedItem(s.db, row)
		if !changed && err == nil {
			slog.Info("recovered stream", "path", path)
		}
	} else if row != old {
		err = db.UpdateSyncedItem(s.db, row)
	}
	return changed, err
}

func (s *Syncer) removeMissing(rows []db.SyncedItem, state *inventory, remotes remoteIndex) (int, error) {
	removed := 0
	for _, row := range rows {
		root := state.roots[row.ID]
		if state.used.has(row.ID) || root == "" {
			continue
		}
		ids, ok := decodeProviderIDs(row.ProviderIDs)
		if !ok {
			continue
		}
		present, known := remotes.stillPresent(row.RemoteID, ids, row.JellyfinItemID)
		if !known || present {
			continue
		}
		if !strmFileMissing(row.StrmPath) {
			if row.ContentHash == "" {
				slog.Warn("unverified legacy file, skipping deletion", "path", row.StrmPath)
				continue
			}
			if err := removeStream(root, row.StrmPath, row.ContentHash); err != nil {
				return removed, err
			}
		}
		if err := db.DeleteSyncedItem(s.db, row.ID); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}
