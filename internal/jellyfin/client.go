package jellyfin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	api "github.com/sj14/jellyfin-go/api"
)

var ErrItemNotFound = errors.New("item not found")

type Library struct {
	ID   string
	Name string
	Type string
}

type MediaItem struct {
	JellyfinID        string
	Name              string
	Type              string
	ProviderIDs       map[string]string
	FilePath          string
	Resolution        string
	Encoding          string
	SeriesName        string
	SeriesID          string
	SeriesProviderIDs map[string]string
	Year              int
	HasSeason         bool
	SeasonNumber      int
	EpisodeNumber     int
}

type Client struct {
	baseURL string
	apiKey  string
	inner   *api.APIClient
}

func NewClient(baseURL, apiKey string) *Client {
	cfg := &api.Configuration{
		HTTPClient:    &http.Client{Timeout: 90 * time.Second},
		Servers:       api.ServerConfigurations{{URL: baseURL}},
		DefaultHeader: map[string]string{"Authorization": fmt.Sprintf(`MediaBrowser Token="%s"`, apiKey)},
	}
	return &Client{
		baseURL: baseURL,
		apiKey:  apiKey,
		inner:   api.NewAPIClient(cfg),
	}
}

func (c *Client) GetLibraries(ctx context.Context) ([]Library, error) {
	folders, _, err := c.inner.LibraryStructureAPI.GetVirtualFolders(ctx).Execute()
	if err != nil {
		return nil, fmt.Errorf("GetVirtualFolders: %w", err)
	}

	libs := make([]Library, 0, len(folders))
	for _, f := range folders {
		lib := Library{
			ID:   f.GetItemId(),
			Name: f.GetName(),
		}
		if ct, ok := f.GetCollectionTypeOk(); ok && ct != nil {
			lib.Type = string(*ct)
		}
		libs = append(libs, lib)
	}
	return libs, nil
}

// Walk every page, advancing by the actual count (servers may cap the limit).
// A partial inventory must never be used to infer deletions.
func (c *Client) pages(ctx context.Context, library string, kinds []api.BaseItemKind, fields []api.ItemFields, visit func(api.BaseItemDto)) error {
	seen := make(map[string]bool)
	total := -1
	for offset := 0; ; {
		// Jellyfin can replace movies with BoxSet folders even with a Movie filter.
		result, _, err := c.inner.ItemsAPI.GetItems(ctx).ParentId(library).Recursive(true).
			CollapseBoxSetItems(false).
			IncludeItemTypes(kinds).Fields(fields).EnableTotalRecordCount(true).StartIndex(int32(offset)).Limit(500).Execute()
		if err != nil {
			return fmt.Errorf("GetItems(%s, offset %d): %w", library, offset, err)
		}
		if result == nil {
			return fmt.Errorf("empty response for library %s", library)
		}
		count, ok := result.GetTotalRecordCountOk()
		if !ok || count == nil || (total >= 0 && int(*count) != total) {
			return fmt.Errorf("missing or unstable item count for %s", library)
		}
		total = int(*count)
		items := result.GetItems()
		if offset+len(items) > total || (len(items) == 0 && offset < total) {
			return fmt.Errorf("incomplete inventory for %s at %d of %d", library, offset, total)
		}
		for _, item := range items {
			id := item.GetId()
			if id == "" || seen[id] {
				return fmt.Errorf("missing or repeated item ID in %s at offset %d", library, offset)
			}
			seen[id] = true
			// Advance by the raw page length even if the server ignores the filter.
			if slices.Contains(kinds, item.GetType()) {
				visit(item)
			}
		}
		offset += len(items)
		if offset == total {
			return nil
		}
	}
}

func (c *Client) GetLeafItems(ctx context.Context, libraryID string) ([]MediaItem, error) {
	series := make(map[string]map[string]string)
	err := c.pages(ctx, libraryID, []api.BaseItemKind{api.BASEITEMKIND_SERIES}, []api.ItemFields{api.ITEMFIELDS_PROVIDER_IDS}, func(item api.BaseItemDto) {
		series[item.GetId()] = normalizeProviderIDs(item.GetProviderIds())
	})
	if err != nil {
		return nil, fmt.Errorf("series: %w", err)
	}
	var leaves []MediaItem
	err = c.pages(ctx, libraryID, []api.BaseItemKind{api.BASEITEMKIND_MOVIE, api.BASEITEMKIND_EPISODE}, []api.ItemFields{api.ITEMFIELDS_PROVIDER_IDS, api.ITEMFIELDS_PATH, api.ITEMFIELDS_MEDIA_SOURCES}, func(item api.BaseItemDto) {
		for _, media := range c.enrichItem(item) {
			media.SeriesProviderIDs = series[media.SeriesID]
			leaves = append(leaves, media)
		}
	})
	if err != nil {
		return nil, err
	}
	return leaves, nil
}

func (c *Client) GetItem(ctx context.Context, itemID string) ([]MediaItem, error) {
	result, _, err := c.inner.ItemsAPI.GetItems(ctx).
		Ids([]string{itemID}).
		Fields([]api.ItemFields{
			api.ITEMFIELDS_PROVIDER_IDS,
			api.ITEMFIELDS_PATH,
			api.ITEMFIELDS_MEDIA_SOURCES,
		}).
		Execute()
	if err != nil {
		return nil, fmt.Errorf("GetItems(id=%s): %w", itemID, err)
	}

	items := result.GetItems()
	if len(items) == 0 {
		return nil, ErrItemNotFound
	}

	return c.enrichItem(items[0]), nil
}

func (c *Client) enrichItem(item api.BaseItemDto) []MediaItem {
	season, _ := item.GetParentIndexNumberOk()
	base := MediaItem{
		Year: int(item.GetProductionYear()), HasSeason: season != nil, FilePath: item.GetPath(),
		JellyfinID:    item.GetId(),
		Name:          item.GetName(),
		Type:          string(item.GetType()),
		ProviderIDs:   normalizeProviderIDs(item.GetProviderIds()),
		SeriesName:    item.GetSeriesName(),
		SeriesID:      item.GetSeriesId(),
		SeasonNumber:  int(item.GetParentIndexNumber()),
		EpisodeNumber: int(item.GetIndexNumber()),
	}

	sources := item.GetMediaSources()
	if len(sources) == 0 {
		base.Resolution = "unknown"
		base.Encoding = "unknown"
		return []MediaItem{base}
	}

	mediaItems := make([]MediaItem, 0, len(sources))
	for _, src := range sources {
		mediaItem := base
		if path := src.GetPath(); path != "" {
			mediaItem.FilePath = path
		}
		mediaItem.Resolution = "unknown"
		mediaItem.Encoding = "unknown"
		for _, stream := range src.GetMediaStreams() {
			if stream.GetType() == api.MEDIASTREAMTYPE_VIDEO {
				mediaItem.Resolution = normalizeResolution(stream.GetHeight())
				mediaItem.Encoding = normalizeEncoding(stream.GetCodec())
				break
			}
		}
		mediaItems = append(mediaItems, mediaItem)
	}
	return mediaItems
}

func normalizeProviderIDs(ids map[string]string) map[string]string {
	out := make(map[string]string, len(ids))
	for k, v := range ids {
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.ToLower(strings.TrimSpace(v))
		if k != "" && v != "" && v != "0" {
			out[k] = v
		}
	}
	return out
}

func normalizeResolution(height int32) string {
	switch {
	case height <= 0:
		return "unknown"
	case height <= 480:
		return "480p"
	case height <= 720:
		return "720p"
	case height <= 1080:
		return "1080p"
	default:
		return "4K"
	}
}

func normalizeEncoding(codec string) string {
	switch strings.ToLower(codec) {
	case "hevc", "h265":
		return "h265"
	case "avc", "h264":
		return "h264"
	case "av1":
		return "av1"
	case "":
		return "unknown"
	default:
		return strings.ToLower(codec)
	}
}
