package jellyfin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPagedInventory(t *testing.T) {
	for _, mode := range []string{"complete", "repeated", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				q := r.URL.Query()
				page := q.Get("startIndex")
				if q.Get("limit") == "" {
					t.Error("missing page limit")
				}
				if page == "1" && mode == "truncated" {
					fmt.Fprint(w, `{"Items":[],"TotalRecordCount":2}`)
					return
				}
				if mode == "repeated" {
					page = "0"
				}
				fmt.Fprintf(w, `{"Items":[{"Id":"id%s","Type":"Movie","Name":"Name","Path":"/media/Movies/file.mkv","ProductionYear":2001,"ProviderIds":{"Imdb":" TT42 ","Tmdb":" "}}],"TotalRecordCount":2}`, page)
			}))
			defer srv.Close()
			items, err := NewClient(srv.URL, "key").GetLeafItems(t.Context(), "lib")
			if mode != "complete" {
				if err == nil || len(items) > 0 {
					t.Fatalf("accepted incomplete inventory %v", items)
				}
				return
			}
			if err != nil || len(items) != 2 || items[1].JellyfinID != "id1" || items[1].Year != 2001 || items[1].FilePath != "/media/Movies/file.mkv" || items[1].ProviderIDs["imdb"] != "tt42" || len(items[1].ProviderIDs) != 1 {
				t.Fatalf("items %+v, error %v", items, err)
			}
		})
	}
}

func TestCollectionMembersAreScanned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		if q.Get("includeItemTypes") == "Series" {
			fmt.Fprint(w, `{"Items":[],"TotalRecordCount":0}`)
			return
		}
		if q.Get("collapseBoxSetItems") != "false" {
			t.Error("Jellyfin would collapse movies into collections")
		}
		switch q.Get("startIndex") {
		case "0":
			fmt.Fprint(w, `{"Items":[{"Id":"box","Type":"BoxSet","Name":"Beethoven","IsFolder":true,"Path":"/config/collections/Beethoven"}],"TotalRecordCount":2}`)
		case "1":
			fmt.Fprint(w, `{"Items":[{"Id":"movie","Type":"Movie","Name":"Beethoven","Path":"/media/Movies/Beethoven.mkv"}],"TotalRecordCount":2}`)
		default:
			t.Error("unexpected page")
		}
	}))
	defer srv.Close()
	items, err := NewClient(srv.URL, "key").GetLeafItems(t.Context(), "movies")
	if err != nil || len(items) != 1 || items[0].JellyfinID != "movie" {
		t.Fatalf("items %+v, error %v", items, err)
	}
}
