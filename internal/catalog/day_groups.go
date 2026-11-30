package catalog

import (
	"context"
	"fmt"
	"image"
	"sort"
	"strconv"
	"strings"
)

// DayGroup is a run of one day's photos that are likely the same moment: a
// burst taken within seconds on one camera, or pictures that look alike by
// their fingerprints, with the files of a stack riding along. It suggests
// one keeper and says why; the reviewer decides. Exact copies are proven on
// the Duplicates page, never here.
type DayGroup struct {
	// Key names the group on its day: the first member's id, as text.
	Key string `json:"key"`
	// Members are the group's files in capture order, every file of a stack
	// among them.
	Members []int64 `json:"members"`
	// Keeper is the member suggested to keep.
	Keeper int64 `json:"keeper"`
	// Reason says why that member: already kept, picked by Photos for
	// Memories, the sharpest, or simply the first.
	Reason string `json:"reason"`
	// Burst is true when the members were taken within seconds of each other
	// on one camera.
	Burst bool `json:"burst,omitempty"`
	// Alike is true when the members look alike by their fingerprints.
	Alike bool `json:"alike,omitempty"`
}

// How far apart, in seconds, two shots can be and still be one burst, and
// how many earlier shots each one is compared with.
const burstGap, groupLookBack = 8, 12

// sharpness is the variance of the Laplacian of a picture's luminance: how
// much neighbouring pixels differ, which falls as a picture blurs. It only
// compares pictures of one scene at one size, as the shots of a burst are,
// so a busy sharp picture and a plain sharp picture are not ranked by it.
func sharpness(img image.Image) float64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 3 || h < 3 {
		return 0
	}
	gray := make([]float64, w*h)
	for y := range h {
		for x := range w {
			r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
			gray[y*w+x] = (.299*float64(r) + .587*float64(g) + .114*float64(bl)) / 257
		}
	}
	var sum, squared float64
	for y := 1; y < h-1; y++ {
		for x := 1; x < w-1; x++ {
			l := 4*gray[y*w+x] - gray[y*w+x-1] - gray[y*w+x+1] - gray[(y-1)*w+x] - gray[(y+1)*w+x]
			sum += l
			squared += l * l
		}
	}
	n := float64((w - 2) * (h - 2))
	mean := sum / n
	return squared/n - mean*mean
}

type groupFact struct {
	asset     *Asset
	at        int64
	camera    string
	visual    visualFingerprint
	sharp     float64
	sharpness bool
}

// markGroups finds each year's groups among its images and sets them on the
// year. The comparison worker is pointed at the day when any of its images
// still waits for its fingerprint or sharpness, so the groups fill in.
func (s *Store) markGroups(ctx context.Context, years []*TodayYear) error {
	for _, year := range years {
		facts, waiting, err := s.groupFacts(ctx, year.Assets)
		if err != nil {
			return err
		}
		if waiting > 0 && s.comparisonRunning.Load() {
			s.comparisonPriority.Store(waiting)
			select {
			case s.comparisonWake <- struct{}{}:
			default:
			}
		}
		year.Groups = dayGroups(facts)
	}
	return nil
}

// groupFacts reads what the day's images are grouped by, and names one that
// still waits for the comparison worker, or 0.
func (s *Store) groupFacts(ctx context.Context, assets []Asset) ([]groupFact, int64, error) {
	byID := map[int64]*Asset{}
	ids := []any{}
	marks := []string{}
	for i := range assets {
		a := &assets[i]
		if a.Kind != "image" && a.Kind != "raw" {
			continue
		}
		byID[a.ID] = a
		ids = append(ids, a.ID)
		marks = append(marks, "?")
	}
	if len(ids) == 0 {
		return nil, 0, nil
	}
	facts := make([]groupFact, 0, len(ids))
	var waiting int64
	for start := 0; start < len(ids); start += 500 {
		end := min(start+500, len(ids))
		rows, err := s.read.QueryContext(ctx, `SELECT a.id,a.captured_at,COALESCE(x.taken,''),COALESCE(x.model,''),COALESCE(p.fingerprint,''),COALESCE(p.aspect,0),COALESCE(p.red,0),COALESCE(p.green,0),COALESCE(p.blue,0),p.asset_id IS NULL,ps.sharpness,ps.asset_id IS NULL
		 FROM assets a LEFT JOIN exposures x ON x.asset_id=a.id AND x.size_bytes=a.size_bytes
		 LEFT JOIN photo_similarity p ON p.asset_id=a.id AND p.size_bytes=a.size_bytes AND p.algorithm=?
		 LEFT JOIN photo_sharpness ps ON ps.asset_id=a.id AND ps.size_bytes=a.size_bytes
		 WHERE a.id IN (`+strings.Join(marks[start:end], ",")+`)`, append([]any{similarityAlgorithm}, ids[start:end]...)...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var f groupFact
			var id, at int64
			var taken string
			var noPrint, noSharp bool
			var sharp *float64
			if err = rows.Scan(&id, &at, &taken, &f.camera, &f.visual.hash, &f.visual.aspect, &f.visual.red, &f.visual.green, &f.visual.blue, &noPrint, &sharp, &noSharp); err != nil {
				rows.Close()
				return nil, 0, err
			}
			f.asset = byID[id]
			f.at = exposureTime(taken, at)
			if sharp != nil {
				f.sharp, f.sharpness = *sharp, true
			}
			if (noPrint || noSharp) && (waiting == 0 || id < waiting) {
				waiting = id
			}
			facts = append(facts, f)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	return facts, waiting, nil
}

// dayGroups joins the facts into groups: each shot is compared with the few
// before it in capture order, and linked to one taken within seconds on the
// same camera, or one that looks alike; a stack's files are always one.
func dayGroups(facts []groupFact) []DayGroup {
	if len(facts) < 2 {
		return nil
	}
	sort.SliceStable(facts, func(i, j int) bool {
		a, b := facts[i], facts[j]
		at, bt := a.at, b.at
		if at == 0 {
			at = a.asset.CapturedAt
		}
		if bt == 0 {
			bt = b.asset.CapturedAt
		}
		if at != bt {
			return at < bt
		}
		return a.asset.ID < b.asset.ID
	})
	parent := make([]int, len(facts))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) { parent[find(a)] = find(b) }
	burst := map[int]bool{}
	alike := map[int]bool{}
	index := map[int64]int{}
	for i, f := range facts {
		index[f.asset.ID] = i
	}
	for i, f := range facts {
		for _, other := range f.asset.Stack {
			if j, ok := index[other]; ok {
				union(i, j)
			}
		}
		for j := max(0, i-groupLookBack); j < i; j++ {
			g := facts[j]
			sameCamera := f.camera == "" || g.camera == "" || strings.EqualFold(f.camera, g.camera)
			delta := f.at - g.at
			if delta < 0 {
				delta = -delta
			}
			if f.at > 0 && g.at > 0 && delta <= burstGap && sameCamera {
				union(i, j)
				burst[i], burst[j] = true, true
			} else if similarVisual(f.visual, g.visual) {
				union(i, j)
				alike[i], alike[j] = true, true
			}
		}
	}
	members := map[int][]int{}
	order := []int{}
	for i := range facts {
		root := find(i)
		if _, seen := members[root]; !seen {
			order = append(order, root)
		}
		members[root] = append(members[root], i)
	}
	groups := []DayGroup{}
	for _, root := range order {
		run := members[root]
		live := 0
		for _, i := range run {
			if facts[i].asset.Status != "cull" {
				live++
			}
		}
		if live < 2 {
			continue
		}
		group := DayGroup{Key: strconv.FormatInt(facts[run[0]].asset.ID, 10)}
		for _, i := range run {
			group.Members = append(group.Members, facts[i].asset.ID)
			group.Burst = group.Burst || burst[i]
			group.Alike = group.Alike || alike[i]
		}
		group.Keeper, group.Reason = suggestKeeper(facts, run)
		groups = append(groups, group)
	}
	if len(groups) == 0 {
		return nil
	}
	return groups
}

// suggestKeeper picks one member of a run to keep: one the reviewer has
// kept or favourited already, else one Photos would pick for Memories, else
// the sharpest where sharpness is known, else the first.
func suggestKeeper(facts []groupFact, run []int) (int64, string) {
	live := make([]int, 0, len(run))
	for _, i := range run {
		if facts[i].asset.Status != "cull" {
			live = append(live, i)
		}
	}
	for _, i := range live {
		if a := facts[i].asset; a.Favourite {
			return a.ID, "a favourite"
		}
	}
	for _, i := range live {
		if a := facts[i].asset; a.Status == "keep" {
			return a.ID, "already kept"
		}
	}
	for _, i := range live {
		if a := facts[i].asset; a.Hint != nil && a.Hint.Keep {
			return a.ID, "Photos would pick it for Memories"
		}
	}
	best := -1
	for _, i := range live {
		if facts[i].sharpness && (best < 0 || facts[i].sharp > facts[best].sharp) {
			best = i
		}
	}
	if best >= 0 {
		return facts[best].asset.ID, fmt.Sprintf("the sharpest of the %d", len(live))
	}
	return facts[live[0]].asset.ID, fmt.Sprintf("the first of the %d", len(live))
}
