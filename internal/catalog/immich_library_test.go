package catalog

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	libraryTestKey    = "family-key-never-shown"
	libraryTestPrefix = "/data/library/family"
	libraryTestDay    = "2026/2026-09/2026-09-26/"
)

// libraryItem is one item the stand-in Immich holds.
type libraryItem struct {
	immichListed
	content string
}

// fakeLibrary is a stand-in for Immich's search and asset endpoints, as v3
// answers them: a cursor over the items ordered by date, two at a time
// whatever size is asked for, trashed items included.
type fakeLibrary struct {
	mu       sync.Mutex
	items    []libraryItem
	searches []map[string]any
	gets     []string
	refuse   bool
}

func (f *fakeLibrary) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("x-api-key") != libraryTestKey || f.refuse {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"message":"Invalid API key %s"}`, r.Header.Get("x-api-key"))
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/search/metadata":
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.searches = append(f.searches, request)
		filter, _ := request["filter"].(map[string]any)
		prefix, _ := filter["originalPath"].(map[string]any)["startsWith"].(string)
		var since time.Time
		if changed, ok := filter["updatedAt"].(map[string]any); ok {
			since, _ = time.Parse(time.RFC3339Nano, changed["gt"].(string))
		}
		var matched []immichListed
		for _, item := range f.items {
			updated, _ := time.Parse(time.RFC3339Nano, item.UpdatedAt)
			if strings.HasPrefix(item.OriginalPath, prefix) && (since.IsZero() || updated.After(since)) && item.Visibility != "locked" {
				matched = append(matched, item.immichListed)
			}
		}
		offset := 0
		if cursor, ok := request["cursor"].(string); ok {
			offset, _ = strconv.Atoi(cursor)
		}
		end := min(offset+2, len(matched))
		page := map[string]any{"items": matched[offset:end], "nextCursor": nil}
		if end < len(matched) {
			page["nextCursor"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"assets": page})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/assets/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/assets/")
		f.gets = append(f.gets, id)
		for _, item := range f.items {
			if item.ID == id {
				_ = json.NewEncoder(w).Encode(item.immichListed)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"Not found or no asset.read access"}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeLibrary) change(fn func(f *fakeLibrary)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// counts reports how many searches were made and which items were asked for.
func (f *fakeLibrary) counts() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.searches), slices.Clone(f.gets)
}

// lastSearch is the filter of the newest search.
func (f *fakeLibrary) lastSearch() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	filter, _ := f.searches[len(f.searches)-1]["filter"].(map[string]any)
	return filter
}

func libraryChecksum(content string) string {
	sum := sha1.Sum([]byte(content))
	return base64.StdEncoding.EncodeToString(sum[:])
}

// item describes an item of the family library taken on the test day.
func item(id, name, typ, content string, at time.Time) libraryItem {
	stamp := at.UTC().Format(time.RFC3339Nano)
	return libraryItem{immichListed: immichListed{ID: id, Checksum: libraryChecksum(content), OriginalPath: libraryTestPrefix + "/" + libraryTestDay + name,
		LocalDateTime: stamp, FileCreatedAt: stamp, UpdatedAt: stamp, Type: typ, Visibility: "timeline"}, content: content}
}

type libraryFixture struct {
	s        *Store
	fake     *fakeLibrary
	lib      *ImmichLibrary
	archive  string
	immich   string
	clock    *immichClock
	captured time.Time
}

// newLibraryFixture lays out an archive day and an Immich library beside it:
// one Immich photo with the bytes of an archive photo, one of the same size
// with other bytes, a Live Photo with its hidden video, a trashed photo, one
// whose file is gone, and a partner's photo outside the family folder.
func newLibraryFixture(t *testing.T) *libraryFixture {
	t.Helper()
	ctx := context.Background()
	f := &libraryFixture{s: testStore(t), fake: &fakeLibrary{}, archive: t.TempDir(), immich: t.TempDir()}
	f.captured = time.Date(2026, 9, 26, 10, 0, 0, 0, time.UTC)
	f.clock = &immichClock{at: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}
	write := func(root, name, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(libraryTestDay+name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(f.archive, "IMG_0001.JPG", "shared bytes")
	write(f.archive, "IMG_0002.JPG", "archive only")
	twin := item("twin", "IMG_1001.JPG", "IMAGE", "shared bytes", f.captured)
	own := item("own", "IMG_1002.JPG", "IMAGE", "immich bytes", f.captured.Add(time.Minute))
	live := item("live", "IMG_1003.HEIC", "IMAGE", "a live photo, longer", f.captured.Add(2*time.Minute))
	clipID := "live-clip"
	live.LivePhotoVideoID = &clipID
	clip := item(clipID, "IMG_1003.MOV", "VIDEO", "a live clip", f.captured.Add(2*time.Minute))
	clip.Visibility = "hidden"
	trashed := item("trashed", "IMG_1004.JPG", "IMAGE", "in the trash", f.captured.Add(3*time.Minute))
	trashed.IsTrashed = true
	gone := item("gone", "IMG_1005.JPG", "IMAGE", "not on disk", f.captured.Add(4*time.Minute))
	partner := item("partner", "IMG_9001.JPG", "IMAGE", "partner bytes", f.captured)
	partner.OriginalPath = "/data/library/partner/" + libraryTestDay + "IMG_9001.JPG"
	f.fake.items = []libraryItem{twin, own, live, clip, trashed, gone, partner}
	for _, it := range f.fake.items {
		if it.ID != "gone" && it.ID != "partner" {
			write(f.immich, filepath.Base(it.OriginalPath), it.content)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(f.fake.serve))
	t.Cleanup(server.Close)
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	lib, err := NewImmichLibrary(f.s, ImmichLibraryConfig{URL: server.URL, Key: libraryTestKey, Prefix: libraryTestPrefix + "/"}, MediaRoots{Archive: f.archive, Immich: f.immich})
	if err != nil || lib == nil {
		t.Fatalf("the library did not start: %v", err)
	}
	lib.now = f.clock.now
	f.lib = lib
	return f
}

func (f *libraryFixture) pass(t *testing.T) {
	t.Helper()
	if err := f.lib.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func immichAssetID(t *testing.T, s *Store, name string) int64 {
	t.Helper()
	var id int64
	if err := s.read.QueryRow("SELECT id FROM assets WHERE relative_path=?", "/immich/"+libraryTestDay+name).Scan(&id); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return id
}

func arrivals(t *testing.T, s *Store) []int {
	t.Helper()
	rows, err := s.read.Query("SELECT files FROM notifications WHERE kind='arrivals' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var files []int
	for rows.Next() {
		var n int
		if err = rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		files = append(files, n)
	}
	return files
}

// The day page shows the archive's photos and the Immich photos the archive
// does not have, once each. An Immich photo with an archive photo's bytes is
// that photo, marked as in Immich too. A Live Photo plays the video Immich
// keeps hidden; a trashed photo, a missing file and a partner's photo stay
// off the page, and the first look announces nothing.
func TestImmichLibraryShowsItsOwnPicturesOnce(t *testing.T) {
	ctx := context.Background()
	f := newLibraryFixture(t)
	f.pass(t)

	names, data := dayNames(t, f.s, "09-26")
	if want := []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_1002.JPG", "IMG_1003.HEIC live"}; !slices.Equal(sorted(names), want) {
		t.Fatalf("the day shows %v, want %v", names, want)
	}
	for _, year := range data.Years {
		for _, a := range year.Assets {
			name := filepath.Base(a.Path)
			if want := name == "IMG_0001.JPG"; a.InImmich != want {
				t.Errorf("%s marked in Immich %v, want %v", name, a.InImmich, want)
			}
			if want := map[bool]string{true: "immich", false: "archive"}[strings.HasPrefix(name, "IMG_10")]; a.Source != want {
				t.Errorf("%s is from %s, want %s", name, a.Source, want)
			}
		}
	}
	twin := immichAssetID(t, f.s, "IMG_1001.JPG")
	var anchor int64
	f.s.read.QueryRow("SELECT COALESCE(anchor_id,0) FROM assets WHERE id=?", twin).Scan(&anchor)
	if anchor != assetID(t, f.s, libraryTestDay+"IMG_0001.JPG") {
		t.Errorf("the twin is anchored to %d", anchor)
	}
	var clips int
	f.s.read.QueryRow("SELECT count(*) FROM assets WHERE relative_path LIKE '%.MOV' OR relative_path LIKE '%IMG_9001%'").Scan(&clips)
	if clips != 0 {
		t.Errorf("%d hidden videos or partner photos became assets", clips)
	}
	if got := arrivals(t, f.s); len(got) != 0 {
		t.Errorf("the first look announced %v", got)
	}
	st := f.s.ImmichLibraryStatus(ctx)
	if st.Shown != 2 || st.Twins != 1 || st.Waiting != 0 || st.Missing != 2 || st.Problem != "" || st.ListedAt.IsZero() {
		t.Errorf("status %+v", st)
	}
	if searches, _ := f.fake.counts(); searches != 3 {
		t.Errorf("six family items two to a page took %d searches", searches)
	}

	handler := f.s.LiveClipHandler(MediaRoots{Archive: f.archive, Immich: f.immich})
	request := httptest.NewRequest("GET", "/api/media/x/live", nil)
	request.SetPathValue("id", strconv.FormatInt(immichAssetID(t, f.s, "IMG_1003.HEIC"), 10))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "a live clip" {
		t.Errorf("the Live Photo plays %d %q", response.Code, response.Body.String())
	}

	found, err := f.s.Search(ctx, SearchQuery{Text: "img_100", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var searched []string
	for _, a := range found.Assets {
		searched = append(searched, filepath.Base(a.Path))
	}
	if !slices.Equal(searched, []string{"IMG_1002.JPG", "IMG_1003.HEIC"}) {
		t.Errorf("search finds %v", searched)
	}

	// The archive's own scan leaves Immich's missing marks alone.
	if _, err = f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	if st = f.s.ImmichLibraryStatus(ctx); st.Missing != 2 || st.Shown != 2 {
		t.Errorf("after an archive scan the status is %+v", st)
	}
	if names, _ = dayNames(t, f.s, "09-26"); len(names) != 4 {
		t.Errorf("after an archive scan the day shows %v", names)
	}
}

// Between full listings only what Immich changed is asked for. A photo put in
// Immich's trash leaves the day page and comes back when it is restored; a
// new photo is announced once it is known not to be a copy; a photo Immich
// deleted for good is noticed at the next full listing by asking for it.
func TestImmichLibraryFollowsChanges(t *testing.T) {
	f := newLibraryFixture(t)
	f.pass(t)
	own := immichAssetID(t, f.s, "IMG_1002.JPG")

	f.clock.advance(3 * time.Minute)
	f.fake.change(func(l *fakeLibrary) {
		l.items[1].IsTrashed = true
		l.items[1].UpdatedAt = f.clock.at.Format(time.RFC3339Nano)
	})
	f.pass(t)
	if _, ok := f.fake.lastSearch()["updatedAt"]; !ok {
		t.Errorf("the second look listed everything again: %v", f.fake.lastSearch())
	}
	if names, _ := dayNames(t, f.s, "09-26"); slices.Contains(names, "IMG_1002.JPG") {
		t.Errorf("a trashed photo is still on the day: %v", names)
	}
	var marked int
	f.s.read.QueryRow("SELECT count(*) FROM missing_assets WHERE asset_id=?", own).Scan(&marked)
	if marked != 1 {
		t.Error("the trashed photo is not marked missing")
	}

	f.clock.advance(3 * time.Minute)
	fresh := item("fresh", "IMG_1006.JPG", "IMAGE", "a new photo!", f.captured.Add(5*time.Minute))
	fresh.UpdatedAt = f.clock.at.Format(time.RFC3339Nano)
	if err := os.WriteFile(filepath.Join(f.immich, filepath.FromSlash(libraryTestDay+"IMG_1006.JPG")), []byte(fresh.content), 0o644); err != nil {
		t.Fatal(err)
	}
	f.fake.change(func(l *fakeLibrary) {
		l.items[1].IsTrashed = false
		l.items[1].UpdatedAt = f.clock.at.Format(time.RFC3339Nano)
		l.items = append(l.items, fresh)
	})
	f.pass(t)
	names, _ := dayNames(t, f.s, "09-26")
	if !slices.Contains(names, "IMG_1002.JPG") || !slices.Contains(names, "IMG_1006.JPG") {
		t.Errorf("the restored and the new photo are not on the day: %v", names)
	}
	if got := arrivals(t, f.s); !slices.Equal(got, []int{1}) {
		t.Errorf("arrivals %v, want the new photo alone", got)
	}

	// Deleted for good: Immich no longer lists it, and says so when asked.
	f.clock.advance(immichLibraryFullEvery)
	f.fake.change(func(l *fakeLibrary) {
		l.items = slices.DeleteFunc(l.items, func(it libraryItem) bool { return it.ID == "fresh" })
	})
	f.pass(t)
	if _, ok := f.fake.lastSearch()["updatedAt"]; ok {
		t.Error("six hours on, the look was not a full listing")
	}
	if _, gets := f.fake.counts(); !slices.Equal(gets, []string{"fresh"}) {
		t.Errorf("the unlisted items asked about: %v", gets)
	}
	if names, _ = dayNames(t, f.s, "09-26"); slices.Contains(names, "IMG_1006.JPG") {
		t.Errorf("a deleted photo is still on the day: %v", names)
	}
	var kept int
	f.s.read.QueryRow("SELECT count(*) FROM immich_items WHERE immich_id='fresh'").Scan(&kept)
	if kept != 0 {
		t.Error("the deleted item is still listed")
	}
}

// An Immich photo stays off the day page until every archive file of its size
// has been hashed, so a copy is never shown twice while that is found out.
func TestImmichLibraryHoldsAPhotoUntilItIsPaired(t *testing.T) {
	ctx := context.Background()
	f := newLibraryFixture(t)
	files, err := os.OpenRoot(f.immich)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	var records []immichRecord
	for _, it := range f.fake.items {
		records = append(records, f.lib.describe(files, it.immichListed))
	}
	if err = f.s.storeImmichItems(ctx, records, "listed"); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.catalogueImmichItems(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.anchorImmichItems(ctx, f.clock.now()); err != nil {
		t.Fatal(err)
	}
	if err = f.s.IndexCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	// IMG_1001 and IMG_1002 share a size with both archive photos, which are
	// not hashed yet; IMG_1003 has a size of its own.
	names, _ := dayNames(t, f.s, "09-26")
	if want := []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_1003.HEIC live"}; !slices.Equal(sorted(names), want) {
		t.Fatalf("before hashing the day shows %v, want %v", names, want)
	}
	if st := f.s.ImmichLibraryStatus(ctx); st.Waiting != 2 {
		t.Errorf("status %+v, want two waiting", st)
	}
	if _, err = f.lib.pair(ctx); err != nil {
		t.Fatal(err)
	}
	if err = f.s.IndexCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	names, _ = dayNames(t, f.s, "09-26")
	if want := []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_1002.JPG", "IMG_1003.HEIC live"}; !slices.Equal(sorted(names), want) {
		t.Fatalf("after hashing the day shows %v, want %v", names, want)
	}
}

// A refused key is reported without the key, and the worker never prints it.
func TestImmichLibraryNeverShowsTheKey(t *testing.T) {
	f := newLibraryFixture(t)
	f.fake.change(func(l *fakeLibrary) { l.refuse = true })
	err := f.lib.Pass(context.Background())
	if err == nil {
		t.Fatal("a refused key passed")
	}
	for _, shown := range []string{f.lib.redact(err.Error()), fmt.Sprint(f.lib), fmt.Sprintf("%v", f.lib), fmt.Sprintf("%#v", f.lib)} {
		if strings.Contains(shown, libraryTestKey) {
			t.Errorf("the key shows in %q", shown)
		}
	}
	if lib, err := NewImmichLibrary(f.s, ImmichLibraryConfig{URL: "http://immich:2283"}, MediaRoots{Immich: f.immich}); lib != nil || err != nil {
		t.Errorf("no key should leave the source off, got %v %v", lib, err)
	}
	for _, bad := range []ImmichLibraryConfig{
		{Key: "k", Prefix: libraryTestPrefix},
		{URL: "http://immich:2283", Key: "k", Prefix: "data/library"},
		{URL: "http://immich:2283", Key: "k", Prefix: "/data/../library"},
	} {
		if _, err := NewImmichLibrary(f.s, bad, MediaRoots{Immich: f.immich}); err == nil {
			t.Errorf("%+v was accepted", ImmichLibraryConfig{URL: bad.URL, Prefix: bad.Prefix})
		}
	}
	if _, err := NewImmichLibrary(f.s, ImmichLibraryConfig{URL: "http://immich:2283", Key: "k", Prefix: libraryTestPrefix}, MediaRoots{}); err == nil {
		t.Error("a key with no mounted folder was accepted")
	}
}

// A photo belongs to the day on the camera's clock and is taken at the real
// moment: one taken at 01:00 in Berlin summer time is on the 27th, though
// the moment is 23:00 UTC on the 26th.
func TestImmichLibraryDatesByTheCamerasClock(t *testing.T) {
	f := newLibraryFixture(t)
	files, err := os.OpenRoot(f.immich)
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	night := item("night", "IMG_1001.JPG", "IMAGE", "shared bytes", f.captured)
	night.LocalDateTime = "2026-09-27T01:00:00.000Z"
	night.FileCreatedAt = "2026-09-26T23:00:00.000Z"
	r := f.lib.describe(files, night.immichListed)
	if want := time.Date(2026, 9, 26, 23, 0, 0, 0, time.UTC).Unix(); r.day != "2026-09-27" || r.captured != want {
		t.Errorf("day %s at %d, want 2026-09-27 at %d", r.day, r.captured, want)
	}
	night.FileCreatedAt = ""
	if r = f.lib.describe(files, night.immichListed); r.day != "2026-09-27" {
		t.Errorf("with only the local time the day is %q", r.day)
	}
}
