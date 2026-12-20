package sync

import (
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
)

// Use local paths in reports. Stream URLs can contain credentials.
type reconciliationReport struct {
	RowsConsolidated int64            `json:"rows_consolidated"`
	IdenticalURLs    [][]string       `json:"identical_stream_urls"`
	Ambiguous        []streamConflict `json:"ambiguous_matches"`
}

type streamConflict struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Series     string   `json:"series,omitempty"`
	Resolution string   `json:"resolution"`
	Paths      []string `json:"paths"`
}

func (state *inventory) report(groups [][]candidate) reconciliationReport {
	report := reconciliationReport{IdenticalURLs: [][]string{}, Ambiguous: []streamConflict{}}
	byHash := make(map[string][]string)
	for path, hash := range state.fileHashes {
		byHash[hash] = append(byHash[hash], path)
	}
	for _, paths := range byHash {
		if len(paths) < 2 {
			continue
		}
		slices.Sort(paths)
		report.IdenticalURLs = append(report.IdenticalURLs, paths)
	}
	slices.SortFunc(report.IdenticalURLs, func(a, b []string) int { return strings.Compare(a[0], b[0]) })
	for i, group := range groups {
		paths := state.groupPaths[i]
		if len(paths) < 2 {
			continue
		}
		slices.Sort(paths)
		first := state.fileHashes[paths[0]]
		for _, path := range paths[1:] {
			if state.fileHashes[path] == first {
				continue
			}
			item := group[0].Item
			report.Ambiguous = append(report.Ambiguous, streamConflict{Name: item.Name, Type: item.Type, Series: item.SeriesName, Resolution: item.Resolution, Paths: paths})
			break
		}
	}
	return report
}

func (r reconciliationReport) write(out io.Writer) error {
	slog.Info("stream reconciliation", "rows_consolidated", r.RowsConsolidated, "identical_url_groups", len(r.IdenticalURLs), "ambiguous_matches", len(r.Ambiguous))
	if out == nil {
		return nil
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(r)
}
