package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-avinante/JellySynnc/internal/config"
	"github.com/andrew-avinante/JellySynnc/internal/db"
	"github.com/andrew-avinante/JellySynnc/internal/jellyfin"
)

func movie(id string, ids map[string]string) jfItem {
	return jfItem{Id: id, Name: "Film", Type: "Movie", ProviderIds: ids, MediaSources: []jfMediaSource{{Path: "/media/Movies/" + id + ".mkv", MediaStreams: []jfMediaStream{{Type: "Video", Height: 1080, Codec: "hevc"}}}}}
}

func fixture(t *testing.T, root string, target []jfItem, remotes ...[]jfItem) *Syncer {
	t.Helper()
	libs := []jfVirtualFolder{{ItemId: "movies", Name: "Movies", CollectionType: "movies"}}
	local := newJellyfinServer(t, libs, map[string][]jfItem{"movies": target})
	cfg := &config.Config{Target: config.TargetConfig{URL: local.URL, APIKey: "test"}}
	for i, items := range remotes {
		remote := newJellyfinServer(t, libs, map[string][]jfItem{"movies": items})
		id := string(rune('a' + i))
		cfg.Remotes = append(cfg.Remotes, config.RemoteConfig{ID: id, APIURL: remote.URL, APIKey: "test", StrmURL: "https://" + id + ".test/base/", RootStart: "/media/", LibraryMappings: []config.LibraryMapping{{RemoteName: "Movies", LocalPath: root}}})
	}
	return New(cfg, setupTestDB(t))
}

func runRows(t *testing.T, s *Syncer, count int) []db.SyncedItem {
	t.Helper()
	if err := s.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := db.GetAllSyncedItems(s.db)
	if err != nil || len(rows) != count {
		t.Fatalf("rows %+v, error %v", rows, err)
	}
	return rows
}

func TestRecoverAndRepair(t *testing.T) {
	root := t.TempDir()
	item := movie("original", map[string]string{"Tmdb": "12"})
	s := fixture(t, root, nil, []jfItem{item})
	original := runRows(t, s, 1)[0]
	custom := filepath.Join(root, "custom.strm")
	if err := os.Rename(original.StrmPath, custom); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(custom)
	if err != nil {
		t.Fatal(err)
	}
	moved := runRows(t, s, 1)[0]
	if moved.StrmPath != custom || moved.ID != original.ID {
		t.Fatalf("rename lost original row: %+v", moved)
	}
	// Fresh database, target already indexes the stream.
	fresh := fixture(t, root, []jfItem{item}, []jfItem{item})
	for range 2 {
		row := runRows(t, fresh, 1)[0]
		now, err := os.Stat(custom)
		if err != nil || !os.SameFile(info, now) || row.StrmPath != custom || row.ContentHash == "" || row.JellyfinItemID != "original" {
			t.Fatalf("recovery %+v, %v", row, err)
		}
	}
	if err := os.Remove(custom); err != nil {
		t.Fatal(err)
	}
	runRows(t, fresh, 1)
	content, err := os.ReadFile(custom)
	if err != nil || string(content) != "https://a.test/base/Movies/original.mkv" {
		t.Fatalf("repair %s %v", content, err)
	}
}

func TestRemoteAliasesAndFailover(t *testing.T) {
	root := t.TempDir()
	a := movie("first", map[string]string{"Tmdb": "123"})
	b := movie("second", map[string]string{"Imdb": "TT1"})
	bridge := movie("bridge", map[string]string{"Imdb": " tt1 ", "Tmdb": "123"})
	s := fixture(t, root, nil, []jfItem{a}, []jfItem{b}, []jfItem{bridge})
	row := runRows(t, s, 1)[0]
	if row.RemoteID != "a" {
		t.Fatal(row)
	}
	// A different item keeps the old server nonempty for the removal pass.
	next := fixture(t, root, nil, []jfItem{movie("other", map[string]string{"Tmdb": "999"})}, []jfItem{bridge})
	next.db = s.db
	for range 2 {
		rows := runRows(t, next, 2)
		found := false
		for _, r := range rows {
			if r.ID != row.ID {
				continue
			}
			found = true
			data, err := os.ReadFile(r.StrmPath)
			if err != nil || r.StrmPath != row.StrmPath || r.RemoteID != "b" || r.JellyfinItemID != "bridge" || string(data) != "https://b.test/base/Movies/bridge.mkv" {
				t.Fatalf("failover %+v %s %v", r, data, err)
			}
		}
		if !found {
			t.Fatal("original row lost")
		}
	}
}

func TestPartialScanPreservesStreams(t *testing.T) {
	root := t.TempDir()
	s := fixture(t, root, nil, []jfItem{movie("gone", map[string]string{"Tmdb": "1"})})
	row := runRows(t, s, 1)[0]
	next := fixture(t, root, nil, []jfItem{movie("new", map[string]string{"Tmdb": "2"})})
	next.db = s.db
	next.cfg.Remotes[0].LibraryMappings = append(next.cfg.Remotes[0].LibraryMappings, config.LibraryMapping{RemoteName: "Missing", LocalPath: root})
	if err := next.Run(t.Context()); err == nil {
		t.Fatal("expected scan error")
	}
	if _, err := os.Stat(row.StrmPath); err != nil {
		t.Fatal(err)
	}
	rows, err := db.GetAllSyncedItems(s.db)
	if err != nil || len(rows) != 2 {
		t.Fatalf("healthy additions lost %v %v", rows, err)
	}
}

func TestProtectUnverifiedFiles(t *testing.T) {
	root := t.TempDir()
	s := fixture(t, root, nil, []jfItem{movie("file", map[string]string{"Tmdb": "1"})})
	row := runRows(t, s, 1)[0]
	if err := os.WriteFile(row.StrmPath, []byte("private"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := s.Run(t.Context()); err == nil {
		t.Fatal("expected modified stream warning")
	}
	next := fixture(t, root, nil, []jfItem{movie("other", map[string]string{"Tmdb": "2"})})
	next.db = s.db
	if _, err := s.db.Exec("UPDATE synced_items SET content_hash=''"); err != nil {
		t.Fatal(err)
	}
	runRows(t, next, 2)
	data, err := os.ReadFile(row.StrmPath)
	if err != nil || string(data) != "private" {
		t.Fatalf("changed file %s %v", data, err)
	}
	if _, err := installStream(root, row.StrmPath, "overwrite", false, ""); err == nil {
		t.Fatal("overwrote unrelated file")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := installStream(root, filepath.Join(root, "link", "file.strm"), "x", false, ""); err == nil {
		t.Fatal("followed symlink")
	}
}

func TestFallbackIdentity(t *testing.T) {
	m := jellyfin.MediaItem{Type: "Movie", Name: "A Film!", Year: 2000, Resolution: "1080p", ProviderIDs: map[string]string{"tmdb": "1"}}
	other := m
	other.Name = "a film"
	other.ProviderIDs = map[string]string{"imdb": "tt1"}
	check := func(want bool) {
		t.Helper()
		target := NewTargetIndex()
		target.Add(m)
		got, _ := target.fallbackCoverage(other)
		groups := groupCandidates([]candidate{{Item: m}, {Item: other}})
		if got != want || (len(groups) == 1) != want {
			t.Fatalf("target=%v groups=%d want=%v for %+v", got, len(groups), want, other)
		}
	}
	check(true)
	other.Year = 2024
	check(false)
	other.Year = 2000
	other.ProviderIDs = map[string]string{"tmdb": "2"}
	check(false)
	other.ProviderIDs = map[string]string{"imdb": "tt1"}
	other.Resolution = "4K"
	check(false)
	m = jellyfin.MediaItem{Type: "Episode", Name: "Special", HasSeason: true, EpisodeNumber: 1, SeriesProviderIDs: map[string]string{"tvdb": "10"}}
	other = m
	other.Name = "Renamed"
	check(true)
	other.Name = m.Name
	other.EpisodeNumber = 2
	check(false)
}

func TestUnknownTargetDoesNotHideVariants(t *testing.T) {
	root := t.TempDir()
	ids := map[string]string{"Tmdb": "123"}
	target := movie("stream", ids)
	target.MediaSources = nil
	hd := movie("hd", ids)
	uhd := movie("uhd", ids)
	uhd.MediaSources[0].MediaStreams[0].Height = 2160
	s := fixture(t, root, []jfItem{target}, []jfItem{hd, uhd})
	for range 2 {
		rows := runRows(t, s, 2)
		if rows[0].Resolution == rows[1].Resolution {
			t.Fatal("lost variant")
		}
	}
}

func TestDuplicateTrackingRows(t *testing.T) {
	for _, verified := range []bool{true, false} {
		name := "unverified"
		if verified {
			name = "verified"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			item := movie("shared", map[string]string{"Tmdb": "12"})
			s := fixture(t, root, nil, []jfItem{item})
			path := filepath.Join(root, "shared.strm")
			content := "https://a.test/base/Movies/shared.mkv"
			if !verified {
				content = "manually edited"
			}
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate legacy rows left by different remote copies claiming the same path.
			row := db.SyncedItem{ID: "live", RemoteID: "a", JellyfinItemID: "shared", Resolution: "1080p", ProviderIDs: `{"tmdb":"12"}`, StrmPath: path}
			if err := db.InsertSyncedItem(s.db, row); err != nil {
				t.Fatal(err)
			}
			stale := row
			stale.ID, stale.JellyfinItemID, stale.ProviderIDs = "a-stale", "gone", `{"tmdb":"99"}`
			stale.ContentHash = digest(content)
			if err := db.InsertSyncedItem(s.db, stale); err != nil {
				t.Fatal(err)
			}

			// Unrelated items should still sync, even when ownership is unclear.
			next := fixture(t, root, nil, []jfItem{item, movie("new", map[string]string{"Tmdb": "13"})})
			next.db = s.db
			want := 3
			if verified {
				want = 2
			}
			for range 2 {
				rows := runRows(t, next, want)
				for _, tracked := range rows {
					if verified && tracked.StrmPath == path && (tracked.ID != row.ID || tracked.ContentHash != digest(content)) {
						t.Fatalf("wrong row kept: %+v", tracked)
					}
				}
				after, err := os.Stat(path)
				if err != nil || !os.SameFile(before, after) {
					t.Fatalf("existing file replaced: %v", err)
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != content {
					t.Fatalf("existing content changed: %q, %v", data, err)
				}
			}
		})
	}
}

func TestMissingStreamWithDuplicateRows(t *testing.T) {
	s := fixture(t, t.TempDir(), nil, []jfItem{movie("shared", map[string]string{"Tmdb": "1"})})
	row := runRows(t, s, 1)[0]
	row.ID = "duplicate"
	if err := db.InsertSyncedItem(s.db, row); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(row.StrmPath); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got := runRows(t, s, 1)[0]
		content, err := os.ReadFile(row.StrmPath)
		if err != nil || got.StrmPath != row.StrmPath || digest(string(content)) != row.ContentHash {
			t.Fatalf("missing stream repair: %+v, %q, %v", got, content, err)
		}
	}
}

func TestDistinctItemsSharingFilename(t *testing.T) {
	for _, scenario := range []string{"fresh", "one tracked", "both tracked", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			a := movie("shared", map[string]string{"Tmdb": "1"})
			b := movie("shared", map[string]string{"Tmdb": "2"})
			s := fixture(t, root, nil, []jfItem{a}, []jfItem{b})
			original := filepath.Join(root, "shared.strm")
			if scenario != "fresh" {
				first := fixture(t, root, nil, []jfItem{a})
				s.db = first.db
				row := runRows(t, first, 1)[0]
				if scenario != "one tracked" {
					row.ID, row.RemoteID, row.ContentHash, row.ProviderIDs = "live-b", "b", "", `{"tmdb":"2"}`
					if err := db.InsertSyncedItem(s.db, row); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "missing" {
					if err := os.Remove(original); err != nil {
						t.Fatal(err)
					}
				}
			}
			paths := map[string]string{}
			for range 3 {
				rows := runRows(t, s, 2)
				for _, row := range rows {
					if prev := paths[row.RemoteID]; prev != "" && prev != row.StrmPath {
						t.Fatalf("path changed from %s to %s", prev, row.StrmPath)
					}
					paths[row.RemoteID] = row.StrmPath
					content, err := os.ReadFile(row.StrmPath)
					if err != nil || string(content) != "https://"+row.RemoteID+".test/base/Movies/shared.mkv" {
						t.Fatalf("wrong pointer for %+v: %q %v", row, content, err)
					}
					if row.RemoteID == "b" && (scenario == "both tracked" || scenario == "missing") && row.ID != "live-b" {
						t.Fatalf("lost second row: %+v", row)
					}
				}
				if paths["a"] != original || paths["b"] == "" || paths["b"] == original {
					t.Fatalf("unexpected paths %v", paths)
				}
			}
		})
	}
}

func TestSharedPathDuringPartialScan(t *testing.T) {
	root := t.TempDir()
	item := movie("shared", map[string]string{"Tmdb": "1"})
	s := fixture(t, root, nil, []jfItem{item})
	row := runRows(t, s, 1)[0]
	row.ID, row.RemoteID, row.ContentHash = "second", "b", ""
	if err := db.InsertSyncedItem(s.db, row); err != nil {
		t.Fatal(err)
	}
	next := fixture(t, root, nil, []jfItem{item}, []jfItem{movie("shared", map[string]string{"Tmdb": "2"})})
	next.db = s.db
	mapping := &next.cfg.Remotes[1].LibraryMappings[0]
	mapping.RemoteName = "Unavailable"
	if err := next.Run(t.Context()); err == nil {
		t.Fatal("expected partial scan error")
	}
	rows, err := db.GetAllSyncedItems(s.db)
	if err != nil || len(rows) != 2 || rows[0].StrmPath != rows[1].StrmPath {
		t.Fatalf("claims changed during partial scan: %+v %v", rows, err)
	}

	mapping.RemoteName = "Movies"
	occupied := filepath.Join(root, "shared - "+digest("b\x00shared\x001080p")[:12]+".strm")
	if err := os.WriteFile(occupied, []byte("private"), 0644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rows := runRows(t, next, 2)
		if rows[0].StrmPath == rows[1].StrmPath {
			t.Fatal("shared path persisted")
		}
		data, err := os.ReadFile(occupied)
		if err != nil || string(data) != "private" {
			t.Fatalf("changed existing file %q %v", data, err)
		}
	}
}
