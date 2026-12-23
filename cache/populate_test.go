package cache

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"grout/romm"
	"grout/settings"
)

func TestFetchPlatformGamesPersistsEachPageBeforeFetchingNext(t *testing.T) {
	cm := newTestManager(t)
	const platformID = 42
	const total = 501

	var offsets []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/roms" {
			t.Errorf("path = %q, want /api/roms", r.URL.Path)
			http.NotFound(w, r)
			return
		}

		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		offsets = append(offsets, offset)
		if limit != DefaultRomPageSize {
			t.Errorf("limit = %d, want %d", limit, DefaultRomPageSize)
		}

		// The previous page must already be committed before the next request.
		// Retaining all pages until the end is what exhausts 128MB handhelds.
		if offset > 0 {
			var cached int
			if err := cm.db.QueryRow("SELECT COUNT(*) FROM games").Scan(&cached); err != nil {
				t.Errorf("count cached games: %v", err)
			} else if cached != offset {
				t.Errorf("before offset %d request, cached games = %d", offset, cached)
			}
		}

		end := offset + limit
		if end > total {
			end = total
		}
		items := make([]romm.Rom, 0, end-offset)
		for id := offset + 1; id <= end; id++ {
			items = append(items, romm.Rom{
				ID:             id,
				PlatformID:     platformID,
				PlatformFSSlug: "test",
				Name:           "Game " + strconv.Itoa(id),
			})
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(romm.PaginatedRoms{
			Items: items, Total: total, Limit: limit, Offset: offset,
		}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	defer server.Close()

	count, err := cm.fetchPlatformGames(romm.Platform{ID: platformID, Name: "Test"}, &fetchOpts{
		client: romm.NewClient(server.URL),
	})
	if err != nil {
		t.Fatalf("fetchPlatformGames: %v", err)
	}
	if count != total {
		t.Fatalf("count = %d, want %d", count, total)
	}

	wantOffsets := []int{0, 250, 500}
	if len(offsets) != len(wantOffsets) {
		t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
	}
	for i := range wantOffsets {
		if offsets[i] != wantOffsets[i] {
			t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
		}
	}
}

// fakeLibrary answers the endpoints a refresh uses. Like RomM, it leaves a
// platform's updated_at alone when games are added to that platform.
type fakeLibrary struct {
	platforms []romm.Platform
	roms      []romm.Rom

	// updated_after sent with the latest games request, by platform ID.
	romsUpdatedAfter map[int]string
}

func (l *fakeLibrary) addPlatform(id int, slug string, at time.Time) {
	l.platforms = append(l.platforms, romm.Platform{ID: id, Slug: slug, FSSlug: slug, Name: slug, UpdatedAt: at})
}

func (l *fakeLibrary) addRom(id, platformID int, at time.Time) {
	l.roms = append(l.roms, romm.Rom{ID: id, PlatformID: platformID, Name: "Game " + strconv.Itoa(id), UpdatedAt: at})
	for i := range l.platforms {
		if l.platforms[i].ID == platformID {
			l.platforms[i].ROMCount++
		}
	}
}

func (l *fakeLibrary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	changed := func(at time.Time) bool {
		after, err := time.Parse(time.RFC3339, query.Get("updated_after"))
		return err != nil || at.After(after)
	}

	var body any
	switch r.URL.Path {
	case "/api/platforms":
		platforms := []romm.Platform{}
		for _, p := range l.platforms {
			if changed(p.UpdatedAt) {
				platforms = append(platforms, p)
			}
		}
		body = platforms
	case "/api/roms":
		platformID, _ := strconv.Atoi(query.Get("platform_ids"))
		l.romsUpdatedAfter[platformID] = query.Get("updated_after")
		roms := []romm.Rom{}
		for _, rom := range l.roms {
			if rom.PlatformID == platformID && changed(rom.UpdatedAt) {
				roms = append(roms, rom)
			}
		}
		body = romm.PaginatedRoms{Items: roms, Total: len(roms), Limit: DefaultRomPageSize}
	case "/api/platforms/identifiers":
		ids := []int{}
		for _, p := range l.platforms {
			ids = append(ids, p.ID)
		}
		body = ids
	case "/api/roms/identifiers":
		ids := []int{}
		for _, rom := range l.roms {
			ids = append(ids, rom.ID)
		}
		body = ids
	default:
		body = []int{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// newLibraryManager returns a manager whose server is library, and a launch
// function that does what starting Grout at a given time does: list the cached
// platforms that have games, then refresh them.
func newLibraryManager(t *testing.T, library *fakeLibrary) (*Manager, func(at time.Time)) {
	t.Helper()
	library.romsUpdatedAfter = make(map[int]string)
	server := httptest.NewServer(library)
	t.Cleanup(server.Close)

	cm := newTestManager(t)
	cm.host = settings.Host{RootURI: server.URL}

	return cm, func(at time.Time) {
		t.Helper()
		platforms, err := cm.GetPlatforms()
		if err != nil {
			t.Fatalf("get platforms: %v", err)
		}
		if len(platforms) == 0 {
			platforms = library.platforms
		}

		var shown []romm.Platform
		for _, p := range platforms {
			if p.ROMCount > 0 {
				shown = append(shown, p)
			}
		}

		if _, err := cm.populateCache(shown, nil); err != nil {
			t.Fatalf("populateCache: %v", err)
		}
		for _, key := range []string{MetaKeyPlatformsRefreshedAt, MetaKeyGamesRefreshedAt} {
			if err := cm.SetMetadata(key, at.UTC().Format(time.RFC3339)); err != nil {
				t.Fatalf("set %s: %v", key, err)
			}
		}
	}
}

func assertCachedGames(t *testing.T, cm *Manager, platformID, want int) {
	t.Helper()
	games, err := cm.GetPlatformGames(platformID)
	if err != nil {
		t.Fatalf("get games: %v", err)
	}
	if len(games) != want {
		t.Errorf("platform %d has %d cached games, want %d", platformID, len(games), want)
	}
}

func TestPopulateCachePicksUpPlatformsThatGainGames(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		platformAddedAt time.Time
	}{
		{"platform was empty when first cached", start},
		{"platform is new since the last refresh", start.Add(2 * time.Hour)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			library := &fakeLibrary{}
			library.addPlatform(1, "gb", start)
			library.addRom(1, 1, start)
			if tt.platformAddedAt.Equal(start) {
				library.addPlatform(2, "snes", tt.platformAddedAt)
			}

			cm, launch := newLibraryManager(t, library)
			launch(start.Add(time.Hour))

			if !tt.platformAddedAt.Equal(start) {
				library.addPlatform(2, "snes", tt.platformAddedAt)
			}
			library.addRom(2, 2, start.Add(2*time.Hour))
			library.addRom(3, 2, start.Add(2*time.Hour))

			// The first launch learns about the platform, the second lists it.
			launch(start.Add(3 * time.Hour))
			launch(start.Add(4 * time.Hour))

			assertCachedGames(t, cm, 1, 1)
			assertCachedGames(t, cm, 2, 2)
		})
	}
}

func TestPopulateCacheRepairsPlatformSyncedWithoutGames(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	library := &fakeLibrary{}
	library.addPlatform(1, "gb", start)
	library.addPlatform(2, "snes", start)
	library.addRom(1, 1, start)

	cm, launch := newLibraryManager(t, library)
	launch(start.Add(time.Hour))
	library.addRom(2, 2, start.Add(2*time.Hour))

	// Recorded by versions that only ever fetched this platform incrementally.
	if err := cm.RecordPlatformSyncSuccess(2, 0); err != nil {
		t.Fatalf("record sync: %v", err)
	}

	launch(start.Add(3 * time.Hour))
	launch(start.Add(4 * time.Hour))

	assertCachedGames(t, cm, 2, 1)
}

func TestPopulateCacheStaysIncrementalForSyncedPlatforms(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	library := &fakeLibrary{}
	library.addPlatform(1, "gb", start)
	library.addRom(1, 1, start)

	cm, launch := newLibraryManager(t, library)
	launch(start.Add(time.Hour))
	if got := library.romsUpdatedAfter[1]; got != "" {
		t.Errorf("first launch updated_after = %q, want none", got)
	}

	library.addRom(2, 1, start.Add(2*time.Hour))
	launch(start.Add(3 * time.Hour))

	if got, want := library.romsUpdatedAfter[1], "2026-01-01T01:00:00Z"; got != want {
		t.Errorf("second launch updated_after = %q, want %q", got, want)
	}
	assertCachedGames(t, cm, 1, 2)
}

func TestRefreshPlatformGamesFetchesUnsyncedPlatformInFull(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	library := &fakeLibrary{}
	library.addPlatform(1, "gb", start)
	library.addPlatform(2, "snes", start)
	library.addRom(1, 1, start)

	cm, launch := newLibraryManager(t, library)
	launch(start.Add(time.Hour))
	library.addRom(2, 2, start.Add(2*time.Hour))
	launch(start.Add(3 * time.Hour))

	if err := cm.RefreshPlatformGamesWithProgress(library.platforms[1], nil); err != nil {
		t.Fatalf("RefreshPlatformGamesWithProgress: %v", err)
	}
	assertCachedGames(t, cm, 2, 1)
}
