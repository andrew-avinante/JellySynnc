package sync

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/andrew-avinante/JellySynnc/internal/db"
)

func TestReportAndConsolidation(t *testing.T) {
	root := t.TempDir()
	ids := map[string]string{"Tmdb": "1"}
	s := fixture(t, root, nil, []jfItem{movie("first", ids)}, []jfItem{movie("second", ids)})
	for i := range s.cfg.Remotes {
		s.cfg.Remotes[i].StrmURL = "https://user:secret@" + s.cfg.Remotes[i].ID + ".test"
	}
	first := "https://user:secret@a.test/Movies/first.mkv"
	second := "https://user:secret@b.test/Movies/second.mkv"
	files := map[string]string{"a.strm": first, "b.strm": first + "\n", "c.strm": second}
	for path, url := range files {
		if err := os.WriteFile(filepath.Join(root, path), []byte(url), 0644); err != nil {
			t.Fatal(err)
		}
	}
	row := db.SyncedItem{RemoteID: "a", JellyfinItemID: "first", ProviderIDs: `{"tmdb":"1"}`, Resolution: "1080p", StrmPath: filepath.Join(root, "a.strm")}
	for _, id := range []string{"one", "two", "three", "different"} {
		row.ID = id
		if id == "different" {
			row.Encoding = "h265"
		}
		if err := db.InsertSyncedItem(s.db, row); err != nil {
			t.Fatal(err)
		}
	}
	for _, count := range []int64{2, 0} {
		var out bytes.Buffer
		if err := s.RunWithReport(t.Context(), &out); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(out.Bytes(), []byte("secret")) {
			t.Fatal("stream credentials exposed")
		}
		var report reconciliationReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if report.RowsConsolidated != count || len(report.IdenticalURLs) != 1 || len(report.IdenticalURLs[0]) != 2 || len(report.Ambiguous) != 1 || len(report.Ambiguous[0].Paths) != 3 {
			t.Fatalf("unexpected report %+v", report)
		}
		rows, err := db.GetAllSyncedItems(s.db)
		if err != nil || len(rows) != 2 || rows[0].Encoding == rows[1].Encoding {
			t.Fatalf("unexpected rows %+v %v", rows, err)
		}
		for path, url := range files {
			data, err := os.ReadFile(filepath.Join(root, path))
			if err != nil || string(data) != url {
				t.Fatalf("stream changed: %s %v", path, err)
			}
		}
	}
}
