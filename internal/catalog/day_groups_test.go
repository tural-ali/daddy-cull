package catalog

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"testing"
)

func groupsFixture(t *testing.T) *Store {
	t.Helper()
	s := testStore(t)
	ctx := context.Background()
	for i := 1; i <= 8; i++ {
		kind, ext := "image", "jpg"
		if i == 8 {
			kind, ext = "video", "mov"
		}
		// Minutes apart by the clock, so only the exposures below make a burst.
		if _, err := s.write.ExecContext(ctx, "INSERT INTO assets(id,relative_path,captured_at,kind,size_bytes,source_id) VALUES(?,?,?,?,100,'archive')", i, fmt.Sprintf("/archive/2020/2020-01/2020-01-02/DSC_%d.%s", i, ext), 1577923200+50000+i*100, kind); err != nil {
			t.Fatal(err)
		}
	}
	// 1, 2 and 3 are a burst on one camera; 4 was taken among them on another.
	for _, row := range []struct {
		id           int
		stamp, model string
	}{{1, "2020:01:02 12:00:00", "Sony"}, {2, "2020:01:02 12:00:03", "Sony"}, {3, "2020:01:02 12:00:05", "Sony"}, {4, "2020:01:02 12:00:02", "Nikon"}} {
		if _, err := s.write.ExecContext(ctx, "INSERT INTO exposures VALUES(?,100,?,'',?)", row.id, row.stamp, row.model); err != nil {
			t.Fatal(err)
		}
	}
	// 5 and 6 look alike; 7 looks like nothing else.
	for _, row := range []struct {
		id   int
		hash string
	}{{5, "0f0f0f0f0f0f0f0f"}, {6, "0f0f0f0f0f0f0f1f"}, {7, "f0f0f0f0f0f0f0f0"}} {
		if _, err := s.write.ExecContext(ctx, "INSERT INTO photo_similarity VALUES(?,100,?,?,1.5,100,100,100,1)", row.id, similarityAlgorithm, row.hash); err != nil {
			t.Fatal(err)
		}
	}
	for id, sharp := range map[int]float64{1: 10, 2: 50, 3: 20} {
		if _, err := s.write.ExecContext(ctx, "INSERT INTO photo_sharpness VALUES(?,100,?,1)", id, sharp); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.IndexCalendar(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func dayGroupsOn(t *testing.T, s *Store) []DayGroup {
	t.Helper()
	data, err := s.Today(context.Background(), "01-02")
	if err != nil || len(data.Years) != 1 {
		t.Fatal(data, err)
	}
	return data.Years[0].Groups
}

func TestDayGroupsJoinBurstsAndLookalikesWithAKeeper(t *testing.T) {
	s := groupsFixture(t)
	ctx := context.Background()
	groups := dayGroupsOn(t, s)
	if len(groups) != 2 {
		t.Fatalf("groups: %+v", groups)
	}
	burst, alike := groups[0], groups[1]
	if burst.Key != "1" || fmt.Sprint(burst.Members) != "[1 2 3]" || !burst.Burst || burst.Alike {
		t.Fatalf("the burst leaves out the other camera: %+v", burst)
	}
	if burst.Keeper != 2 || burst.Reason != "the sharpest of the 3" {
		t.Fatalf("the sharpest shot is the keeper: %+v", burst)
	}
	if alike.Key != "5" || fmt.Sprint(alike.Members) != "[5 6]" || alike.Burst || !alike.Alike {
		t.Fatalf("lookalikes group on their fingerprints: %+v", alike)
	}
	if alike.Keeper != 5 || alike.Reason != "the first of the 2" {
		t.Fatalf("with no sharpness known the first is the keeper: %+v", alike)
	}
	// A choice already made leads the suggestion.
	if _, err := s.Decide(ctx, Decision{RequestID: "keep-three", AssetID: 3, Status: "keep"}); err != nil {
		t.Fatal(err)
	}
	if groups = dayGroupsOn(t, s); groups[0].Keeper != 3 || groups[0].Reason != "already kept" {
		t.Fatalf("a kept member is the keeper: %+v", groups[0])
	}
	if _, err := s.Decide(ctx, Decision{RequestID: "favourite-one", AssetID: 1, Status: "unreviewed", Favourite: true}); err != nil {
		t.Fatal(err)
	}
	if groups = dayGroupsOn(t, s); groups[0].Keeper != 1 || groups[0].Reason != "a favourite" {
		t.Fatalf("a favourite is the keeper before a kept member: %+v", groups[0])
	}
	// A group with one member left to decide is no longer a choice.
	if _, err := s.Decide(ctx, Decision{RequestID: "remove-six", AssetID: 6, Status: "cull"}); err != nil {
		t.Fatal(err)
	}
	if groups = dayGroupsOn(t, s); len(groups) != 1 || groups[0].Key != "1" {
		t.Fatalf("a settled group is not listed: %+v", groups)
	}
}

func TestDayGroupsPointTheComparisonWorkerAtTheDay(t *testing.T) {
	s := groupsFixture(t)
	s.comparisonRunning.Store(true)
	defer s.comparisonRunning.Store(false)
	dayGroupsOn(t, s)
	// 1 has sharpness but no fingerprint, so it is the first still waiting.
	if got := s.comparisonPriority.Load(); got != 1 {
		t.Fatalf("priority %d", got)
	}
	select {
	case <-s.comparisonWake:
	default:
		t.Fatal("the worker was not woken")
	}
}

func TestSharpnessFallsAsAPictureBlurs(t *testing.T) {
	crisp := image.NewRGBA(image.Rect(0, 0, 64, 64))
	soft := image.NewRGBA(image.Rect(0, 0, 64, 64))
	flat := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			var edge uint8
			if (x/8+y/8)%2 == 0 {
				edge = 200
			}
			crisp.Set(x, y, color.RGBA{edge, edge, edge, 255})
			// The same squares with their edges spread over four pixels.
			gray := uint8(min(200, max(0, 100+(int(edge)-100)*(2*(x%8)-7)/7)))
			soft.Set(x, y, color.RGBA{gray, gray, gray, 255})
			flat.Set(x, y, color.RGBA{90, 90, 90, 255})
		}
	}
	if sharpness(flat) != 0 || sharpness(soft) <= 0 || sharpness(crisp) <= sharpness(soft) {
		t.Fatal(sharpness(crisp), sharpness(soft), sharpness(flat))
	}
	if sharpness(image.NewRGBA(image.Rect(0, 0, 2, 2))) != 0 {
		t.Fatal("too small to measure")
	}
}
