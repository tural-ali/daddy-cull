package catalog

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const ledgerTestArchive = "/mnt/user/family-archive"

func sha1Hex(content string) string {
	sum := sha1.Sum([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ledgerLine is one line as the server's copy writes it.
func ledgerLine(kind, status, immichID, sum string, size int, name string) string {
	return strings.Join([]string{"2026-12-01T09:40:00Z", "external-" + name, kind, status, immichID, sum, fmt.Sprint(size), ledgerTestArchive + "/" + libraryTestDay + name}, "\t") + "\n"
}

// withLedger gives the fixture's library a move ledger and returns its path.
func withLedger(t *testing.T, f *libraryFixture, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ledger.tsv")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	ledger, err := newImmichMoveLedger(file, ledgerTestArchive+"/")
	if err != nil {
		t.Fatal(err)
	}
	f.lib.ledger = ledger
	return file
}

func archiveSHA1(t *testing.T, s *Store, name string) string {
	t.Helper()
	var sum string
	if err := s.read.QueryRow("SELECT COALESCE((SELECT sha1 FROM asset_sha1 WHERE asset_id=?),'')", assetID(t, s, libraryTestDay+name)).Scan(&sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// An archive file the server copied into Immich is paired with its copy from
// the ledger, not read again: here its bytes on disk changed after the copy,
// at the same size, and it is still paired, by the SHA-1 the ledger and Immich
// agree on. A line Immich does not bear out, a Live Photo's video, a failed
// copy and a line still being written are not used, and the archive file the
// untrue line names is hashed from its bytes as before.
func TestImmichLibraryPairsFromTheMoveLedger(t *testing.T) {
	ctx := context.Background()
	f := newLibraryFixture(t)
	if err := os.WriteFile(filepath.Join(f.archive, filepath.FromSlash(libraryTestDay+"IMG_0001.JPG")), []byte("SHARED BYTES"), 0o644); err != nil {
		t.Fatal(err)
	}
	ledger := ledgerLine("photo", "created", "twin", sha1Hex("shared bytes"), 12, "IMG_0001.JPG") +
		ledgerLine("photo", "duplicate", "own", sha1Hex("not what Immich holds"), 12, "IMG_0002.JPG") +
		ledgerLine("clip", "created", "live-clip", sha1Hex("a live clip"), 11, "IMG_0001.JPG") +
		ledgerLine("video", "error:http-400", "", "", 11, "IMG_0009.MOV")
	partial := ledgerLine("photo", "created", "own", sha1Hex("immich bytes"), 12, "IMG_0002.JPG")
	file := withLedger(t, f, ledger+partial[:40])
	f.pass(t)

	if got := archiveSHA1(t, f.s, "IMG_0001.JPG"); got != sha1Hex("shared bytes") {
		t.Errorf("IMG_0001 has SHA-1 %q, want the ledger's", got)
	}
	if got := archiveSHA1(t, f.s, "IMG_0002.JPG"); got != sha1Hex("archive only") {
		t.Errorf("IMG_0002 has SHA-1 %q, want its own bytes'", got)
	}
	var anchor int64
	f.s.read.QueryRow("SELECT COALESCE(anchor_id,0) FROM assets WHERE id=?", immichAssetID(t, f.s, "IMG_1001.JPG")).Scan(&anchor)
	if anchor != assetID(t, f.s, libraryTestDay+"IMG_0001.JPG") {
		t.Errorf("the copy is anchored to %d", anchor)
	}
	names, _ := dayNames(t, f.s, "09-26")
	if want := []string{"IMG_0001.JPG", "IMG_0002.JPG", "IMG_1002.JPG", "IMG_1003.HEIC live"}; !slices.Equal(sorted(names), want) {
		t.Fatalf("the day shows %v, want %v", names, want)
	}
	var recorded int
	f.s.read.QueryRow("SELECT count(*) FROM immich_move_ledger").Scan(&recorded)
	if recorded != 2 {
		t.Errorf("%d ledger lines recorded, want 2", recorded)
	}

	// The line being written is read once it ends, from where the last read
	// stopped.
	if err := os.WriteFile(file, []byte(ledger+partial), 0o644); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	var immichID string
	f.s.read.QueryRow("SELECT immich_id FROM immich_move_ledger WHERE archive_path=?", "/archive/"+libraryTestDay+"IMG_0002.JPG").Scan(&immichID)
	if immichID != "own" {
		t.Errorf("the finished line was not read: %q", immichID)
	}
	// A new, shorter ledger is read from its start.
	if err := os.WriteFile(file, []byte(ledgerLine("photo", "created", "trashed", sha1Hex("in the trash"), 12, "IMG_0005.JPG")), 0o644); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	f.s.read.QueryRow("SELECT count(*) FROM immich_move_ledger").Scan(&recorded)
	if recorded != 3 {
		t.Errorf("after a new ledger %d lines recorded, want 3", recorded)
	}

	// A ledger that cannot be read does not stop the library.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	if err := f.lib.Pass(ctx); err != nil {
		t.Fatalf("a missing ledger stopped the pass: %v", err)
	}
}

func TestImmichMoveLedgerSettings(t *testing.T) {
	for _, c := range []struct{ file, archive, problem string }{
		{"", "", ""},
		{"/immich-move/ledger.tsv", "/mnt/user/family-archive", ""},
		{"/immich-move/ledger.tsv", "", "-immich-move-archive"},
		{"/immich-move/ledger.tsv", "mnt/user", "-immich-move-archive"},
		{"", "/mnt/user/family-archive", "without -immich-move-ledger"},
	} {
		_, err := newImmichMoveLedger(c.file, c.archive)
		if (c.problem == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.problem)) {
			t.Errorf("%q %q: %v, want %q", c.file, c.archive, err, c.problem)
		}
	}
}

func decide(t *testing.T, s *Store, id int64, status string, favourite bool) {
	t.Helper()
	var revision int64
	s.read.QueryRow("SELECT COALESCE((SELECT revision FROM decisions WHERE asset_id=?),0)", id).Scan(&revision)
	if _, err := s.Decide(context.Background(), Decision{RequestID: fmt.Sprintf("%d-%s-%d", id, status, revision), AssetID: id, ExpectedRevision: revision, Status: status, Favourite: favourite}); err != nil {
		t.Fatal(err)
	}
}

func decisionOf(t *testing.T, s *Store, id int64) string {
	t.Helper()
	var status string
	var favourite bool
	if err := s.read.QueryRow("SELECT COALESCE((SELECT status FROM decisions WHERE asset_id=?),'none'),COALESCE((SELECT favourite FROM decisions WHERE asset_id=?),0)", id, id).Scan(&status, &favourite); err != nil {
		t.Fatal(err)
	}
	if favourite {
		status += "+heart"
	}
	return status
}

// When the archive files with a picture's bytes leave, its Immich copy is
// shown and takes over the choices made on them, the gentlest when they
// differ, with the heart and the turn. It does so once: a choice made on the
// copy afterwards stays, whether the archive file comes back or goes again.
func TestImmichLibraryCarriesChoicesFromArchiveFilesThatLeave(t *testing.T) {
	ctx := context.Background()
	f := newLibraryFixture(t)
	second := filepath.Join(f.archive, filepath.FromSlash(libraryTestDay+"IMG_0003.JPG"))
	if err := os.WriteFile(second, []byte("shared bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	// The second archive file was new, and announced as such.
	before := arrivals(t, f.s)
	first := assetID(t, f.s, libraryTestDay+"IMG_0001.JPG")
	copy2 := assetID(t, f.s, libraryTestDay+"IMG_0003.JPG")
	twin := immichAssetID(t, f.s, "IMG_1001.JPG")
	decide(t, f.s, first, "cull", false)
	decide(t, f.s, copy2, "keep", true)
	if _, err := f.s.Turn(ctx, []int64{copy2}, 1); err != nil {
		t.Fatal(err)
	}
	// A picture nobody chose about carries nothing.
	if got := decisionOf(t, f.s, twin); got != "none" {
		t.Fatalf("while anchored the copy has %s", got)
	}

	// The first archive file leaves: the copy is still the second's.
	if err := os.Remove(filepath.Join(f.archive, filepath.FromSlash(libraryTestDay+"IMG_0001.JPG"))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	if got := decisionOf(t, f.s, twin); got != "none" {
		t.Fatalf("with one archive file left the copy has %s", got)
	}

	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	if got := decisionOf(t, f.s, twin); got != "keep+heart" {
		t.Fatalf("the copy took %s, want keep+heart", got)
	}
	var quarters, from int64
	f.s.read.QueryRow("SELECT COALESCE((SELECT quarters FROM asset_turns WHERE asset_id=?),0)", twin).Scan(&quarters)
	f.s.read.QueryRow("SELECT from_asset_id FROM immich_carried WHERE asset_id=?", twin).Scan(&from)
	if quarters != 1 || from != copy2 {
		t.Errorf("turned %d quarters, carried from %d, want 1 from %d", quarters, from, copy2)
	}
	names, _ := dayNames(t, f.s, "09-26")
	if want := []string{"IMG_0002.JPG", "IMG_1001.JPG", "IMG_1002.JPG", "IMG_1003.HEIC live"}; !slices.Equal(sorted(names), want) {
		t.Fatalf("the day shows %v, want %v", names, want)
	}
	if got := arrivals(t, f.s); !slices.Equal(got, before) {
		t.Errorf("a picture that was already here was announced: %v, before %v", got, before)
	}

	// A choice made on the copy is its own from now on.
	decide(t, f.s, twin, "cull", false)
	if err := os.WriteFile(second, []byte("shared bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ScanArchive(ctx, f.archive); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	if got := decisionOf(t, f.s, twin); got != "cull" {
		t.Errorf("after the archive file came and went the copy has %s, want cull", got)
	}
}

// Videos and photos the pages do not show from Immich, a copy of an archive
// file or one not yet paired, are not read for footage or likeness; once an
// item is shown as its own, it is.
func TestHiddenImmichItemsAreNotRead(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	archive, immich := t.TempDir(), t.TempDir()
	day := "2023/2023-09/2023-09-30/"
	body := fakeMovie{media: bytes.Repeat([]byte("the same footage "), 128), created: 100, headerLast: true}.bytes()
	for _, root := range []string{archive, immich} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(day)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, w := range []struct{ root, name string }{{archive, "IMG_2208.MOV"}, {immich, "IMG_2208.MOV"}, {immich, "IMG_3001.MOV"}} {
		if err := os.WriteFile(filepath.Join(w.root, filepath.FromSlash(day+w.name)), body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []struct {
		id      int64
		path    string
		source  string
		anchor  any
		settled int
	}{
		{1, "/archive/" + day + "IMG_2208.MOV", "archive", nil, 0},
		{2, "/immich/" + day + "IMG_2208.MOV", "immich", 1, 1},
		{3, "/immich/" + day + "IMG_3001.MOV", "immich", nil, 0},
	} {
		if _, err := s.write.ExecContext(ctx, "INSERT INTO assets(id,relative_path,captured_at,kind,size_bytes,source_id,anchor_id) VALUES(?,?,1,'video',?,?,?)", a.id, a.path, len(body), a.source, a.anchor); err != nil {
			t.Fatal(err)
		}
		if a.source == "immich" {
			if _, err := s.write.ExecContext(ctx, `INSERT INTO immich_items(immich_id,path,checksum,size_bytes,type,visibility,trashed,favourite,on_disk,day,captured_at,updated_at,asset_id,settled,listed_at)
				VALUES(?,?,'',?,'VIDEO','timeline',0,0,1,'2023-09-30',1,'',?,?,'')`, fmt.Sprint(a.id), a.path, len(body), a.id, a.settled); err != nil {
				t.Fatal(err)
			}
		}
	}
	roots := MediaRoots{Archive: archive, Immich: immich}
	if _, hashed, err := s.FillFootage(ctx, roots); err != nil || hashed != 0 {
		t.Fatalf("with its copies hidden the footage hashed %d, %v", hashed, err)
	}
	if _, err := s.write.ExecContext(ctx, "UPDATE immich_items SET settled=1 WHERE asset_id=3"); err != nil {
		t.Fatal(err)
	}
	if _, hashed, err := s.FillFootage(ctx, roots); err != nil || hashed != 2 {
		t.Fatalf("with one shown the footage hashed %d, %v, want the archive file and it", hashed, err)
	}

	for _, a := range []struct {
		id   int64
		name string
	}{{4, "IMG_4001.JPG"}, {5, "IMG_4002.JPG"}} {
		if _, err := s.write.ExecContext(ctx, "INSERT INTO assets(id,relative_path,captured_at,kind,size_bytes,source_id,anchor_id) VALUES(?,?,2,'image',10,'immich',?)", a.id, "/immich/"+day+a.name, map[int64]any{4: 1, 5: nil}[a.id]); err != nil {
			t.Fatal(err)
		}
		if _, err := s.write.ExecContext(ctx, `INSERT INTO immich_items(immich_id,path,checksum,size_bytes,type,visibility,trashed,favourite,on_disk,day,captured_at,updated_at,asset_id,settled,listed_at)
			VALUES(?,?,'',10,'IMAGE','timeline',0,0,1,'2023-09-30',2,'',?,1,'')`, fmt.Sprint(a.id), "/immich/"+day+a.name, a.id); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := s.similarityTargets(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, target := range targets {
		ids = append(ids, target.id)
	}
	if !slices.Equal(ids, []int64{5}) {
		t.Errorf("likeness would read %v, want only the shown photo 5", ids)
	}
}

// A pass stops hashing once its time is up, and the items still waiting are
// paired by the passes after it.
func TestImmichLibraryHashesForAWhileEachPass(t *testing.T) {
	ctx := context.Background()
	f := newLibraryFixture(t)
	defer func(was time.Duration) { immichLibraryHashFor = was }(immichLibraryHashFor)
	immichLibraryHashFor = 0
	f.pass(t)
	if st := f.s.ImmichLibraryStatus(ctx); st.Waiting != 2 || st.Shown != 1 {
		t.Fatalf("with no time to hash the status is %+v, want two waiting", st)
	}
	immichLibraryHashFor = time.Minute
	f.clock.advance(3 * time.Minute)
	f.pass(t)
	if st := f.s.ImmichLibraryStatus(ctx); st.Waiting != 0 || st.Shown != 2 || st.Twins != 1 {
		t.Fatalf("after a pass with time the status is %+v", st)
	}
}
