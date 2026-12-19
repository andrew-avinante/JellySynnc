package sync

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/andrew-avinante/JellySynnc/internal/jellyfin"
)

func titleKey(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}

func identityKeys(ids map[string]string) []string {
	var keys []string
	for k, v := range ids {
		if !isCollectionKey(k) && strings.TrimSpace(v) != "" {
			keys = append(keys, providerKey(k, v))
		}
	}
	slices.Sort(keys)
	return keys
}

// Fallback keys only narrow the search. Check conflicts before accepting them.
func fallbackKeys(m jellyfin.MediaItem) []string {
	name := titleKey(m.Name)
	if m.Type != episodeType {
		if name == "" {
			return nil
		}
		return []string{m.Type + "\x00" + name}
	}
	var keys []string
	for _, series := range identityKeys(m.SeriesProviderIDs) {
		if numbered(m) {
			keys = append(keys, "number:"+episodeKey(series, m.SeasonNumber, m.EpisodeNumber))
		}
		if name != "" {
			keys = append(keys, "name:"+episodeNameKey(name, series))
		}
	}
	return keys
}

func numbered(m jellyfin.MediaItem) bool {
	return (m.HasSeason || m.SeasonNumber > 0) && m.EpisodeNumber > 0
}

func conflicting(a, b map[string]string) bool {
	for k, v := range a {
		if other := b[k]; other != "" && !isCollectionKey(k) && !isSyntheticKey(k) && !strings.EqualFold(other, v) {
			return true
		}
	}
	return false
}

func fallbackMatch(a, b jellyfin.MediaItem, key string) bool {
	if a.Type != b.Type {
		return false
	}
	if a.Type == episodeType {
		return !conflicting(a.SeriesProviderIDs, b.SeriesProviderIDs) && (strings.HasPrefix(key, "number:") || !numbered(a) || !numbered(b))
	}
	if conflicting(a.ProviderIDs, b.ProviderIDs) {
		return false
	}
	if a.Year != 0 && b.Year != 0 {
		return a.Year == b.Year
	}
	// Retain exact-name coverage for an unidentified target with no year.
	return a.Name == b.Name && (len(identityKeys(a.ProviderIDs)) == 0 || len(identityKeys(b.ProviderIDs)) == 0)
}

// Group strong aliases before trying weaker matches, so a third source
// carrying both IDs can join two sources with disjoint metadata.
func groupCandidates(items []candidate) [][]candidate {
	parent := make([]int, len(items))
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	strong := map[candidateKey]int{}
	for i, c := range items {
		parent[i] = i
		for _, pk := range identityKeys(c.Item.ProviderIDs) {
			key := candidateKey{typedProviderKey(c.Item.Type, pk), c.Item.Resolution}
			if j, ok := strong[key]; ok {
				parent[find(i)] = find(j)
			}
			strong[key] = i
		}
	}
	weak := map[candidateKey][]int{}
	for i, c := range items {
		for _, alias := range fallbackKeys(c.Item) {
			key := candidateKey{alias, c.Item.Resolution}
			weak[key] = append(weak[key], i)
		}
	}
	// Only merge unambiguous buckets. Keep config order for winner selection.
	for key, indices := range weak {
		valid := true
		for n, i := range indices {
			for _, j := range indices[:n] {
				if !fallbackMatch(items[i].Item, items[j].Item, key.ProviderKey) {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
		}
		if valid {
			for _, i := range indices {
				parent[find(i)] = find(indices[0])
			}
		}
	}
	var groups [][]candidate
	slots := map[int]int{}
	for i, c := range items {
		root := find(i)
		slot, ok := slots[root]
		if !ok {
			slot = len(groups)
			slots[root] = slot
			groups = append(groups, nil)
		}
		groups[slot] = append(groups[slot], c)
	}
	return groups
}

func (t *TargetIndex) fallbackCoverage(item jellyfin.MediaItem) (bool, string) {
	for _, key := range fallbackKeys(item) {
		var match *jellyfin.MediaItem
		for _, other := range t.fallback[key] {
			if item.Resolution != unknownResolution && other.Resolution != unknownResolution && item.Resolution != other.Resolution {
				continue
			}
			if !fallbackMatch(item, other, key) {
				continue
			}
			if match != nil && !fallbackMatch(*match, other, key) {
				match = nil
				break
			}
			copy := other
			match = &copy
		}
		if match == nil {
			continue
		}
		if strings.HasPrefix(key, "number:") {
			return true, "episode (series, season, episode) fallback match"
		}
		if item.Type == episodeType {
			return true, fmt.Sprintf("episode name + series PID match on %s", strings.SplitN(key, "\x00", 2)[1])
		}
		return true, "name match"
	}
	return false, "no match"
}
