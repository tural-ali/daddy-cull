package catalog

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

// Immich's own library is a source of its own, beside the archive: the photos
// and videos one Immich user uploaded, read from the folder Immich keeps them
// in, mounted read-only. Nothing is ever written to Immich or to that folder
// here. Immich is asked, with that user's key, what it holds under the folder;
// the answer is kept in immich_items, and each photo or video becomes an asset
// whose path is /immich/<path below the folder>, so the day pages, the viewer
// and the background readers treat it like any other file.
//
// The same picture is often in both places, uploaded by a phone to Immich and
// downloaded from iCloud into the archive. Immich keeps the SHA-1 of each of
// its files, so the archive files of the same size are hashed the same way,
// and an Immich item with the same bytes as an archive file is anchored to it:
// the day page shows the archive's copy, marked as also in Immich. Until every
// archive file of its size has been hashed, an item is left off the day pages,
// so a picture is never shown twice while that is still being found out.
//
// A Live Photo's video is an item of its own in Immich, hidden from its
// timeline. It is kept in immich_items, so the photo can play it, and never
// becomes an asset. An item Immich has put in its trash, has deleted, no longer
// lists under the folder, or whose file is not on disk, is marked missing:
// it keeps its decisions and history and leaves the day pages until it is
// back.
const (
	// Everything Immich lists under the folder is read again this often,
	// which is how an item deleted from Immich for good is noticed.
	immichLibraryFullEvery = 6 * time.Hour
	// In between, only what Immich changed since the last look is asked for.
	immichLibraryChangesEvery = 2 * time.Minute
	// Changes are asked for from a little before the newest one seen, for
	// an update that was still being saved when the last answer was read.
	immichLibraryOverlap = 2 * time.Minute
	immichLibraryPage    = 1000
	// A listing longer than this is not an answer; a million items would be.
	immichLibraryMaxPages = 1000
	// An item a full listing left out is asked about on its own, at most
	// this many in one pass.
	immichLibraryVerify = 500
	// How many archive files one pass hashes before the next look at Immich.
	immichLibraryHashBatch = 2000
)

// immichLibraryHashFor is how long one pass hashes at most: a batch of long
// videos on a busy disk would otherwise keep Immich unasked for hours.
var immichLibraryHashFor = 2 * time.Minute

// ImmichLibraryConfig is how Cull reaches one Immich user's library. Key is
// that user's API key, read from the environment by the caller and never
// logged, printed or stored. Prefix is the folder as Immich records it, such
// as /data/library/<user id>.
//
// MoveLedger is the ledger of the server's copy of archive files into the
// library, and MoveArchive the archive folder as it names files; see
// immich_ledger.go. Both are optional, and go together.
type ImmichLibraryConfig struct {
	URL         string
	Key         string
	Prefix      string
	MoveLedger  string
	MoveArchive string
}

// ImmichLibrary keeps the immich source in step with Immich.
type ImmichLibrary struct {
	immichClient
	s      *Store
	prefix string
	roots  MediaRoots
	ledger *immichMoveLedger
	now    func() time.Time
}

// String keeps the key out of anything that prints the worker.
func (l *ImmichLibrary) String() string { return "ImmichLibrary(" + l.base + ")" }

// GoString does the same for %#v.
func (l *ImmichLibrary) GoString() string { return l.String() }

// NewImmichLibrary returns nil, with no error, when no key is set: the source
// is then off. A key without the address, the folder or its mount is an
// error, since the source could only be half set up.
func NewImmichLibrary(s *Store, cfg ImmichLibraryConfig, roots MediaRoots) (*ImmichLibrary, error) {
	if strings.TrimSpace(cfg.Key) == "" {
		return nil, nil
	}
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, fmt.Errorf("IMMICH_URL is needed with IMMICH_LIBRARY_KEY")
	}
	client, err := newImmichClient(cfg.URL, cfg.Key)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimRight(strings.TrimSpace(cfg.Prefix), "/")
	if prefix == "" || !path.IsAbs(prefix) || path.Clean(prefix) != prefix {
		return nil, fmt.Errorf("IMMICH_LIBRARY_PREFIX must be the folder Immich keeps the library in, as Immich records it, such as /data/library/<user id>")
	}
	if roots.Immich == "" {
		return nil, fmt.Errorf("-immich-media is needed with IMMICH_LIBRARY_KEY: the same folder, mounted read-only")
	}
	ledger, err := newImmichMoveLedger(cfg.MoveLedger, cfg.MoveArchive)
	if err != nil {
		return nil, err
	}
	return &ImmichLibrary{immichClient: client, s: s, prefix: prefix, roots: roots, ledger: ledger, now: time.Now}, nil
}

// Run looks at Immich now and every couple of minutes until ctx ends.
func (l *ImmichLibrary) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := l.Pass(ctx); err != nil && ctx.Err() == nil {
			message := l.redact(err.Error())
			log.Printf("immich library: %s", message)
			_, _ = l.s.write.ExecContext(ctx, "UPDATE immich_library_state SET last_error=? WHERE id=1", message)
		}
		timer := time.NewTimer(immichLibraryChangesEvery)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type immichLibraryState struct {
	fullAt, since time.Time
}

func (s *Store) readImmichLibraryState(ctx context.Context) (immichLibraryState, error) {
	var full, since string
	err := s.read.QueryRowContext(ctx, "SELECT full_at,since FROM immich_library_state WHERE id=1").Scan(&full, &since)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	var st immichLibraryState
	st.fullAt, _ = time.Parse(time.RFC3339Nano, full)
	st.since, _ = time.Parse(time.RFC3339Nano, since)
	return st, err
}

// Pass brings the source up to date with Immich once: it lists what Immich
// holds, or what changed, catalogues it, pairs it with the archive, and
// rebuilds the day index when anything a page shows changed.
func (l *ImmichLibrary) Pass(ctx context.Context) error {
	state, err := l.s.readImmichLibraryState(ctx)
	if err != nil {
		return err
	}
	now := l.now()
	first := state.fullAt.IsZero()
	full := first || now.Sub(state.fullAt) >= immichLibraryFullEvery || state.since.IsZero()
	stamp := now.UTC().Format(time.RFC3339Nano)
	filter := map[string]any{"originalPath": map[string]string{"startsWith": l.prefix + "/"}}
	if !full {
		filter["updatedAt"] = map[string]string{"gt": state.since.Add(-immichLibraryOverlap).UTC().Format(time.RFC3339Nano)}
	}
	files, err := os.OpenRoot(l.roots.Immich)
	if err != nil {
		return fmt.Errorf("the library folder cannot be opened: %w", err)
	}
	defer files.Close()
	newest := state.since
	seen := 0
	err = l.list(ctx, filter, func(items []immichListed) error {
		records := make([]immichRecord, 0, len(items))
		for _, item := range items {
			records = append(records, l.describe(files, item))
			if t, e := time.Parse(time.RFC3339Nano, item.UpdatedAt); e == nil && t.After(newest) {
				newest = t
			}
		}
		seen += len(records)
		return l.s.storeImmichItems(ctx, records, stamp)
	})
	if err != nil {
		return err
	}
	if full {
		if err = l.verifyUnlisted(ctx, files, stamp); err != nil {
			return err
		}
		// A file that could not be read is tried again once a day or so.
		if _, err = l.s.write.ExecContext(ctx, "DELETE FROM asset_sha1 WHERE sha1=''"); err != nil {
			return err
		}
	}
	catalogued, err := l.s.catalogueImmichItems(ctx, !first)
	if err != nil {
		return err
	}
	// The ledger only spares reads, so a ledger that cannot be read leaves the
	// archive files to be hashed here, as without one.
	if _, err = l.readMoveLedger(ctx, full); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("immich library: %v", err)
	}
	if fromLedger, e := l.s.pairFromMoveLedger(ctx); e != nil {
		return e
	} else if fromLedger > 0 {
		log.Printf("immich library: took the SHA-1 of %d archive files from the move ledger", fromLedger)
	}
	paired, err := l.pair(ctx)
	if err != nil {
		return err
	}
	if catalogued || paired {
		if err = l.s.IndexRelated(ctx); err != nil {
			return err
		}
		if err = l.s.IndexCalendar(ctx); err != nil {
			return err
		}
	}
	update := "UPDATE immich_library_state SET changes_at=?,since=?,last_error='' WHERE id=1"
	args := []any{stamp, newest.UTC().Format(time.RFC3339Nano)}
	if full {
		update = "UPDATE immich_library_state SET changes_at=?,since=?,last_error='',full_at=? WHERE id=1"
		args = append(args, stamp)
	}
	if newest.IsZero() {
		args[1] = ""
	}
	_, err = l.s.write.ExecContext(ctx, update, args...)
	return err
}

// immichListed is the part of Immich's description of an item that is kept.
type immichListed struct {
	ID               string  `json:"id"`
	Checksum         string  `json:"checksum"`
	OriginalPath     string  `json:"originalPath"`
	LocalDateTime    string  `json:"localDateTime"`
	FileCreatedAt    string  `json:"fileCreatedAt"`
	UpdatedAt        string  `json:"updatedAt"`
	Type             string  `json:"type"`
	Visibility       string  `json:"visibility"`
	IsTrashed        bool    `json:"isTrashed"`
	IsFavorite       bool    `json:"isFavorite"`
	LivePhotoVideoID *string `json:"livePhotoVideoId"`
}

// list asks Immich for every item matching filter, a page at a time, oldest
// first, and hands each page to page. Immich's search lists trashed items too,
// with isTrashed set, and every item but the locked ones.
func (l *ImmichLibrary) list(ctx context.Context, filter map[string]any, page func([]immichListed) error) error {
	cursor := ""
	for pages := 0; ; pages++ {
		if pages == immichLibraryMaxPages {
			return fmt.Errorf("Immich listed more than %d pages", immichLibraryMaxPages)
		}
		request := map[string]any{
			"filter":  filter,
			"size":    immichLibraryPage,
			"orderBy": map[string]string{"field": "fileCreatedAt", "direction": "asc"},
		}
		if cursor != "" {
			request["cursor"] = cursor
		}
		body, err := json.Marshal(request)
		if err != nil {
			return err
		}
		var found struct {
			Assets struct {
				Items      []immichListed `json:"items"`
				NextCursor *string        `json:"nextCursor"`
			} `json:"assets"`
		}
		if err = l.call(ctx, http.MethodPost, "/api/search/metadata", body, &found); err != nil {
			return err
		}
		if err = page(found.Assets.Items); err != nil {
			return err
		}
		next := ""
		if found.Assets.NextCursor != nil {
			next = *found.Assets.NextCursor
		}
		if next == "" || len(found.Assets.Items) == 0 {
			return nil
		}
		if next == cursor {
			return fmt.Errorf("Immich sent the same page twice")
		}
		cursor = next
	}
}

// immichRecord is one item as immich_items keeps it. inside is false for an
// item that is not under the folder, which is forgotten.
type immichRecord struct {
	id, path, checksum   string
	size                 int64
	typ, visibility      string
	trashed, favourite   bool
	onDisk               bool
	day                  string
	captured             int64
	liveVideo, updatedAt string
	inside               bool
}

// describe turns Immich's description into a record, with the file's size as
// the mounted folder has it. Immich's local date and time is the time on the
// camera's clock, written as if it were UTC, so its date is the day the item
// belongs to, as an archive folder's date is. The moment it was taken is
// Immich's fileCreatedAt, a real instant, as an archive file's time is.
func (l *ImmichLibrary) describe(files *os.Root, item immichListed) immichRecord {
	r := immichRecord{id: item.ID, typ: item.Type, visibility: item.Visibility, trashed: item.IsTrashed, favourite: item.IsFavorite, updatedAt: item.UpdatedAt}
	rel, ok := strings.CutPrefix(item.OriginalPath, l.prefix+"/")
	if !ok || !safeRelative(rel) || item.ID == "" {
		return r
	}
	r.inside = true
	r.path = "/immich/" + rel
	if sum, err := base64.StdEncoding.DecodeString(item.Checksum); err == nil && len(sum) == sha1.Size {
		r.checksum = hex.EncodeToString(sum)
	}
	local, localErr := time.Parse(time.RFC3339Nano, item.LocalDateTime)
	taken, takenErr := time.Parse(time.RFC3339Nano, item.FileCreatedAt)
	switch {
	case localErr == nil && takenErr == nil:
		r.day, r.captured = local.UTC().Format("2006-01-02"), taken.Unix()
	case localErr == nil:
		r.day, r.captured = local.UTC().Format("2006-01-02"), local.Unix()
	case takenErr == nil:
		r.day, r.captured = taken.UTC().Format("2006-01-02"), taken.Unix()
	}
	if item.LivePhotoVideoID != nil {
		r.liveVideo = *item.LivePhotoVideoID
	}
	if info, err := files.Stat(rel); err == nil && info.Mode().IsRegular() {
		r.onDisk = true
		r.size = info.Size()
	}
	return r
}

// storeImmichItems saves one page of a listing.
func (s *Store) storeImmichItems(ctx context.Context, records []immichRecord, stamp string) error {
	if len(records) == 0 {
		return nil
	}
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range records {
		if !r.inside {
			if _, err = tx.ExecContext(ctx, "DELETE FROM immich_items WHERE immich_id=?", r.id); err != nil {
				return err
			}
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO immich_items(immich_id,path,checksum,size_bytes,type,visibility,trashed,favourite,on_disk,day,captured_at,live_video_id,updated_at,listed_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(immich_id) DO UPDATE SET path=excluded.path,checksum=excluded.checksum,size_bytes=excluded.size_bytes,type=excluded.type,
			 visibility=excluded.visibility,trashed=excluded.trashed,favourite=excluded.favourite,on_disk=excluded.on_disk,day=excluded.day,
			 captured_at=excluded.captured_at,live_video_id=excluded.live_video_id,updated_at=excluded.updated_at,listed_at=excluded.listed_at,
			 settled=CASE WHEN immich_items.checksum=excluded.checksum AND immich_items.size_bytes=excluded.size_bytes THEN immich_items.settled ELSE 0 END`,
			r.id, r.path, r.checksum, r.size, r.typ, r.visibility, r.trashed, r.favourite, r.onDisk, r.day, r.captured, r.liveVideo, r.updatedAt, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// verifyUnlisted asks Immich about each item a full listing left out. An item
// Immich no longer has, or has moved out of the folder, is forgotten; one it
// still has under the folder was missed by a listing that shifted while it
// was read, and is kept.
func (l *ImmichLibrary) verifyUnlisted(ctx context.Context, files *os.Root, stamp string) error {
	rows, err := l.s.read.QueryContext(ctx, "SELECT immich_id FROM immich_items WHERE listed_at!=? LIMIT ?", stamp, immichLibraryVerify)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	records := make([]immichRecord, 0, len(ids))
	for _, id := range ids {
		var item immichListed
		err = l.call(ctx, http.MethodGet, "/api/assets/"+url.PathEscape(id), nil, &item)
		var refused *immichError
		switch {
		case err == nil && item.ID == id:
			records = append(records, l.describe(files, item))
		case errors.As(err, &refused) && (refused.status == http.StatusBadRequest || refused.status == http.StatusNotFound):
			// Immich answers 400 for an id it has no item for.
			records = append(records, immichRecord{id: id})
		case err != nil:
			return err
		}
	}
	return l.s.storeImmichItems(ctx, records, stamp)
}

// immichKind is the catalogue's kind for an item, or "" for an item that is
// neither a photo nor a video.
func immichKind(typ, p string) string {
	switch typ {
	case "VIDEO":
		return "video"
	case "IMAGE":
		if kind := assetKind(p); kind != "video" {
			return kind
		}
		return "image"
	}
	return ""
}

// catalogueImmichItems makes each photo and video Immich lists an asset, and
// marks missing every one Immich no longer shows. A new item is announced, as
// a new archive file is, once it is known not to be a copy of one; announce
// is false while the library is read for the first time. It reports whether
// anything a page shows changed.
func (s *Store) catalogueImmichItems(ctx context.Context, announce bool) (bool, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	type item struct {
		id, path, typ, visibility, day string
		size, captured, asset          int64
		trashed, onDisk                bool
	}
	var items []item
	rows, err := tx.QueryContext(ctx, "SELECT immich_id,path,type,visibility,day,size_bytes,captured_at,COALESCE(asset_id,0),trashed,on_disk FROM immich_items ORDER BY day,captured_at,immich_id")
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var it item
		if err = rows.Scan(&it.id, &it.path, &it.typ, &it.visibility, &it.day, &it.size, &it.captured, &it.asset, &it.trashed, &it.onDisk); err != nil {
			rows.Close()
			return false, err
		}
		items = append(items, it)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	type asset struct {
		path           string
		captured, size int64
		kind           string
		missing        bool
	}
	assets := map[int64]asset{}
	byPath := map[string]int64{}
	rows, err = tx.QueryContext(ctx, "SELECT a.id,a.relative_path,a.captured_at,a.size_bytes,a.kind,EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=a.id) FROM assets a WHERE a.source_id='immich'")
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var id int64
		var a asset
		if err = rows.Scan(&id, &a.path, &a.captured, &a.size, &a.kind, &a.missing); err != nil {
			rows.Close()
			return false, err
		}
		assets[id] = a
		byPath[a.path] = id
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	changed := false
	shown := map[int64]bool{}
	linked := map[int64]bool{}
	for _, it := range items {
		if it.asset > 0 {
			linked[it.asset] = true
		}
	}
	for _, it := range items {
		kind := immichKind(it.typ, it.path)
		// A Live Photo's video is hidden in Immich, and goes with its photo.
		if kind == "" || it.day == "" || (it.visibility != "timeline" && it.visibility != "archive") {
			continue
		}
		id := it.asset
		if id == 0 {
			if known, ok := byPath[it.path]; ok && !linked[known] {
				id = known
			} else {
				r, e := tx.ExecContext(ctx, "INSERT INTO assets(relative_path,captured_at,kind,size_bytes,source_id) VALUES(?,?,?,?,'immich')", it.path, it.captured, kind, it.size)
				if e != nil {
					return false, e
				}
				if id, e = r.LastInsertId(); e != nil {
					return false, e
				}
				assets[id] = asset{path: it.path, captured: it.captured, size: it.size, kind: kind}
				byPath[it.path] = id
				changed = true
				if _, e = tx.ExecContext(ctx, "UPDATE immich_items SET announce=? WHERE immich_id=?", announce, it.id); e != nil {
					return false, e
				}
			}
			linked[id] = true
			if _, err = tx.ExecContext(ctx, "UPDATE immich_items SET asset_id=? WHERE immich_id=?", id, it.id); err != nil {
				return false, err
			}
		}
		current := assets[id]
		// A file Immich moved, or a date fixed in Immich, follows the item. A
		// path another asset already has is left as it was.
		if current.path != it.path || current.captured != it.captured || current.kind != kind || (it.onDisk && current.size != it.size) {
			size := current.size
			if it.onDisk {
				size = it.size
			}
			if _, err = tx.ExecContext(ctx, "UPDATE OR IGNORE assets SET relative_path=?,captured_at=?,kind=?,size_bytes=? WHERE id=?", it.path, it.captured, kind, size, id); err != nil {
				return false, err
			}
			changed = true
		}
		if it.onDisk && !it.trashed {
			shown[id] = true
		}
	}
	for id, a := range assets {
		switch {
		case shown[id] && a.missing:
			if _, err = tx.ExecContext(ctx, "DELETE FROM missing_assets WHERE asset_id=?", id); err != nil {
				return false, err
			}
			changed = true
		case !shown[id] && !a.missing:
			if _, err = tx.ExecContext(ctx, "INSERT INTO missing_assets(asset_id,since) VALUES(?,datetime('now'))", id); err != nil {
				return false, err
			}
			changed = true
		}
	}
	return changed, tx.Commit()
}

// pair hashes the archive files that share a size with an Immich item, for a
// couple of minutes at most, then anchors each item with the same bytes as an
// archive file to it. It reports whether any item's place on the pages
// changed.
func (l *ImmichLibrary) pair(ctx context.Context) (bool, error) {
	rows, err := l.s.read.QueryContext(ctx, `SELECT DISTINCT a.id,a.relative_path,a.size_bytes FROM immich_items i
	  JOIN assets a ON a.source_id='archive' AND a.size_bytes=i.size_bytes
	  LEFT JOIN asset_sha1 h ON h.asset_id=a.id AND h.size_bytes=a.size_bytes
	 WHERE i.asset_id IS NOT NULL AND i.checksum!='' AND i.size_bytes>0 AND h.asset_id IS NULL
	   AND NOT EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=a.id)
	   AND NOT EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=i.asset_id)
	 ORDER BY a.size_bytes,a.id LIMIT ?`, immichLibraryHashBatch)
	if err != nil {
		return false, err
	}
	var targets []shapeTarget
	for rows.Next() {
		var t shapeTarget
		if err = rows.Scan(&t.id, &t.relative, &t.size); err != nil {
			rows.Close()
			return false, err
		}
		targets = append(targets, t)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	started := time.Now()
	for _, t := range targets {
		if time.Since(started) >= immichLibraryHashFor {
			break
		}
		sum, mtime, _ := sha1File(ctx, l.roots, t)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// A file that cannot be read whole is recorded with no hash, so the
		// items of its size are not held back by it; see Pass.
		if _, err = l.s.write.ExecContext(ctx, `INSERT INTO asset_sha1(asset_id,size_bytes,mtime,sha1) VALUES(?,?,?,?)
			ON CONFLICT(asset_id) DO UPDATE SET size_bytes=excluded.size_bytes,mtime=excluded.mtime,sha1=excluded.sha1`, t.id, t.size, mtime, sum); err != nil {
			return false, err
		}
	}
	return l.s.anchorImmichItems(ctx, l.now())
}

// immichShown is true of an asset a that is an Immich item the pages show as
// a picture of its own: not a copy of an archive file, and known not to be.
const immichShown = `(a.source_id='immich' AND a.anchor_id IS NULL AND EXISTS(SELECT 1 FROM immich_items si WHERE si.asset_id=a.id AND si.settled=1))`

// immichHidden is true of an asset a that is an Immich item the pages do not
// show: a copy of an archive file, or one not yet known not to be. Nothing is
// worked out from its pixels or footage, which only a shown picture needs.
const immichHidden = `(a.source_id='immich' AND NOT ` + immichShown + `)`

// sameArchiveSize is the archive files that could hold the same bytes as the
// Immich item i: on disk and of its size.
const sameArchiveSize = `assets a WHERE a.source_id='archive' AND a.size_bytes=i.size_bytes AND i.checksum!='' AND i.size_bytes>0
	 AND NOT EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=a.id)`

// anchorImmichItems anchors each catalogued item to the archive file with
// its bytes, if there is one, settles the items whose every same-size archive
// file has been hashed, and announces the new items that turned out to be
// pictures of their own.
func (s *Store) anchorImmichItems(ctx context.Context, now time.Time) (bool, error) {
	tx, err := s.write.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT i.immich_id,i.asset_id,COALESCE(ia.anchor_id,0),i.settled,i.announce,i.day,ia.size_bytes,
	  COALESCE((SELECT min(a.id) FROM `+sameArchiveSize+` AND EXISTS(SELECT 1 FROM asset_sha1 h WHERE h.asset_id=a.id AND h.size_bytes=a.size_bytes AND h.sha1=i.checksum)),0),
	  NOT EXISTS(SELECT 1 FROM `+sameArchiveSize+` AND NOT EXISTS(SELECT 1 FROM asset_sha1 h WHERE h.asset_id=a.id AND h.size_bytes=a.size_bytes)),
	  EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=i.asset_id)
	 FROM immich_items i JOIN assets ia ON ia.id=i.asset_id`)
	if err != nil {
		return false, err
	}
	type pairing struct {
		immich                        string
		asset, anchor, twin, size     int64
		settled, announce, nowSettled bool
		missing                       bool
		day                           string
	}
	var all []pairing
	for rows.Next() {
		var p pairing
		if err = rows.Scan(&p.immich, &p.asset, &p.anchor, &p.settled, &p.announce, &p.day, &p.size, &p.twin, &p.nowSettled, &p.missing); err != nil {
			rows.Close()
			return false, err
		}
		all = append(all, p)
	}
	if err = rows.Close(); err != nil {
		return false, err
	}
	changed := false
	var arrivals []arrival
	for _, p := range all {
		if p.twin != p.anchor {
			var anchor any
			if p.twin > 0 {
				anchor = p.twin
			}
			if _, err = tx.ExecContext(ctx, "UPDATE assets SET anchor_id=? WHERE id=?", anchor, p.asset); err != nil {
				return false, err
			}
			changed = true
		}
		if p.nowSettled != p.settled {
			if _, err = tx.ExecContext(ctx, "UPDATE immich_items SET settled=? WHERE immich_id=?", p.nowSettled, p.immich); err != nil {
				return false, err
			}
			changed = true
		}
		if p.announce && p.nowSettled {
			if p.twin == 0 && !p.missing {
				arrivals = append(arrivals, arrival{id: p.asset, day: p.day, size: p.size})
			}
			if _, err = tx.ExecContext(ctx, "UPDATE immich_items SET announce=0 WHERE immich_id=?", p.immich); err != nil {
				return false, err
			}
		}
	}
	if err = recordArrivalsTx(ctx, tx, arrivals, now); err != nil {
		return false, err
	}
	carried, err := carryDecisionsTx(ctx, tx, now)
	if err != nil {
		return false, err
	}
	if carried > 0 {
		log.Printf("immich library: %d pictures took over the choices made on archive files that left", carried)
		changed = true
	}
	return changed, tx.Commit()
}

// markImmich sets InImmich on every archive file among assets that Immich's
// library holds too.
func (s *Store) markImmich(ctx context.Context, assets []*Asset) error {
	byID := make(map[int64]*Asset, len(assets))
	for _, a := range assets {
		if a.Source == "archive" {
			byID[a.ID] = a
		}
	}
	ids := make([]any, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		rows, err := s.read.QueryContext(ctx, `SELECT DISTINCT a.anchor_id FROM assets a WHERE a.source_id='immich' AND a.anchor_id IN (?`+strings.Repeat(",?", len(chunk)-1)+`)
			AND NOT EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=a.id)`, chunk...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			byID[id].InImmich = true
		}
		if err = rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// sha1File reads one file through its read-only mount and returns its SHA-1
// and modification time, in Unix nanoseconds. ok is false, with an empty sum,
// when the file could not be read whole, was not the size catalogued, or
// changed while it was read.
func sha1File(ctx context.Context, roots MediaRoots, target shapeTarget) (sum string, mtime int64, ok bool) {
	mountRoot, inMount, known := roots.root(target.relative, target.id)
	if !known {
		return "", 0, false
	}
	root, err := os.OpenRoot(mountRoot)
	if err != nil {
		return "", 0, false
	}
	defer root.Close()
	file, err := root.Open(inMount)
	if err != nil {
		return "", 0, false
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() != target.size {
		return "", 0, false
	}
	digest := sha1.New()
	if _, err = io.Copy(digest, &contextReader{ctx, file}); err != nil {
		return "", 0, false
	}
	after, err := file.Stat()
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return "", 0, false
	}
	return hex.EncodeToString(digest.Sum(nil)), before.ModTime().UnixNano(), true
}

// ImmichLibraryStatus is how the source stands, for its addon.
type ImmichLibraryStatus struct {
	// Shown counts the Immich items the day pages show as their own.
	Shown int
	// Twins counts the items with the same bytes as an archive file.
	Twins int
	// Waiting counts the items whose archive files of the same size are
	// still being hashed.
	Waiting int
	// Missing counts the items Immich has trashed, deleted or hidden, or
	// whose file is not on disk.
	Missing int
	// ListedAt is when Immich was last asked, zero before the first time.
	ListedAt time.Time
	// Problem is what went wrong the last time, if it did.
	Problem string
}

// ImmichLibraryStatus reports how the source stands.
func (s *Store) ImmichLibraryStatus(ctx context.Context) ImmichLibraryStatus {
	var st ImmichLibraryStatus
	_ = s.read.QueryRowContext(ctx, `SELECT
	  COALESCE(sum(m.asset_id IS NULL AND a.anchor_id IS NULL AND i.settled=1),0),
	  COALESCE(sum(m.asset_id IS NULL AND a.anchor_id IS NOT NULL),0),
	  COALESCE(sum(m.asset_id IS NULL AND a.anchor_id IS NULL AND i.settled=0),0),
	  COALESCE(sum(m.asset_id IS NOT NULL),0)
	 FROM immich_items i JOIN assets a ON a.id=i.asset_id LEFT JOIN missing_assets m ON m.asset_id=a.id`).Scan(&st.Shown, &st.Twins, &st.Waiting, &st.Missing)
	var listed string
	_ = s.read.QueryRowContext(ctx, "SELECT changes_at,last_error FROM immich_library_state WHERE id=1").Scan(&listed, &st.Problem)
	st.ListedAt, _ = time.Parse(time.RFC3339Nano, listed)
	return st
}
