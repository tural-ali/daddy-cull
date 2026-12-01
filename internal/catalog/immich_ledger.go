package catalog

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// The archive's phone pictures are being copied into the Immich library this
// source reads, by a script on the server that keeps a ledger of what it
// copied. Each line names an archive file, the Immich item it became and the
// SHA-1 the script read from the file's bytes, which Immich computed again for
// its item. Without the ledger, Cull would read every one of those archive
// files once more to learn the same SHA-1, while the copy is reading them, and
// the disk would serve both at half the speed.
//
// So the ledger's SHA-1 is taken as an archive file's own, but only once the
// Immich item it names is listed with that same SHA-1: the hash is then one
// Immich computed from the bytes, and the ledger only says which archive file
// they came from. A line for a file whose size is no longer the one the ledger
// recorded is not used, and that file is hashed here as before.
//
// The ledger is only appended to. Each pass reads the lines added since the
// last, and a full pass reads it from the start again, in case it was
// replaced. A line Cull cannot use is skipped: a Live Photo's video, which is
// recorded under its photo's archive file, and a copy that failed.

// immichMoveLedger is where the ledger is and how it names archive files.
type immichMoveLedger struct {
	file    string // the ledger, read through its read-only mount
	archive string // the archive folder as the ledger names it, such as /mnt/user/family-archive
}

// immichMoveLedgerKinds are the kinds of line that name an archive file of
// their own; a clip line names its photo's.
var immichMoveLedgerKinds = map[string]bool{"photo": true, "video": true}

// immichMoveLedgerCopied are the outcomes after which the Immich item holds the
// archive file's bytes: copied now, or already in Immich, in its trash or not.
var immichMoveLedgerCopied = map[string]bool{"created": true, "duplicate": true, "duplicate-trashed": true}

// readMoveLedger records the lines added to the ledger since the last pass, or
// every line when fromStart is set. It reports how many it recorded.
func (l *ImmichLibrary) readMoveLedger(ctx context.Context, fromStart bool) (int, error) {
	if l.ledger == nil {
		return 0, nil
	}
	var offset int64
	if !fromStart {
		if err := l.s.read.QueryRowContext(ctx, "SELECT bytes_read FROM immich_move_ledger_state WHERE id=1").Scan(&offset); err != nil {
			return 0, err
		}
	}
	file, err := os.Open(l.ledger.file)
	if err != nil {
		return 0, fmt.Errorf("the move ledger cannot be opened: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("the move ledger cannot be read: %w", err)
	}
	// A shorter file is a new ledger.
	if info.Size() < offset {
		offset = 0
	}
	if _, err = file.Seek(offset, io.SeekStart); err != nil {
		return 0, fmt.Errorf("the move ledger cannot be read: %w", err)
	}
	tx, err := l.s.write.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	reader := bufio.NewReaderSize(file, 64<<10)
	recorded := 0
	for {
		line, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			// A line still being written is read once it ends.
			break
		}
		if err != nil {
			return 0, fmt.Errorf("the move ledger cannot be read: %w", err)
		}
		offset += int64(len(line))
		entry, ok := l.ledger.parse(line)
		if !ok {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO immich_move_ledger(archive_path,size_bytes,sha1,immich_id) VALUES(?,?,?,?)
			ON CONFLICT(archive_path) DO UPDATE SET size_bytes=excluded.size_bytes,sha1=excluded.sha1,immich_id=excluded.immich_id`,
			entry.archivePath, entry.size, entry.sha1, entry.immichID); err != nil {
			return 0, err
		}
		recorded++
	}
	if _, err = tx.ExecContext(ctx, "UPDATE immich_move_ledger_state SET bytes_read=?,read_at=? WHERE id=1", offset, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return 0, err
	}
	return recorded, tx.Commit()
}

// immichMoveLedgerEntry is one usable line of the ledger.
type immichMoveLedgerEntry struct {
	archivePath, sha1, immichID string
	size                        int64
}

// parse reads one line: time, archive item, kind, outcome, Immich item, SHA-1,
// bytes and archive path, separated by tabs. ok is false for a line that names
// no archive file of its own or whose copy did not end with the bytes in
// Immich.
func (m *immichMoveLedger) parse(line string) (immichMoveLedgerEntry, bool) {
	fields := strings.Split(strings.TrimRight(line, "\r\n"), "\t")
	if len(fields) < 8 || !immichMoveLedgerKinds[fields[2]] || !immichMoveLedgerCopied[fields[3]] {
		return immichMoveLedgerEntry{}, false
	}
	immichID, sum := strings.TrimSpace(fields[4]), strings.ToLower(strings.TrimSpace(fields[5]))
	size, err := strconv.ParseInt(strings.TrimSpace(fields[6]), 10, 64)
	if immichID == "" || !isSHA1Hex(sum) || err != nil || size <= 0 {
		return immichMoveLedgerEntry{}, false
	}
	rel, ok := strings.CutPrefix(fields[7], m.archive+"/")
	if !ok || !safeRelative(rel) {
		return immichMoveLedgerEntry{}, false
	}
	return immichMoveLedgerEntry{archivePath: "/archive/" + rel, sha1: sum, immichID: immichID, size: size}, true
}

func isSHA1Hex(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// newImmichMoveLedger checks the ledger's settings. Both are needed, or
// neither; an archive folder that is not a clean absolute path could never
// match a line.
func newImmichMoveLedger(file, archive string) (*immichMoveLedger, error) {
	file, archive = strings.TrimSpace(file), strings.TrimRight(strings.TrimSpace(archive), "/")
	switch {
	case file == "" && archive == "":
		return nil, nil
	case file == "":
		return nil, fmt.Errorf("-immich-move-archive is set without -immich-move-ledger")
	case archive == "" || !path.IsAbs(archive) || path.Clean(archive) != archive:
		return nil, fmt.Errorf("-immich-move-archive must be the archive folder as the move ledger names it, such as /mnt/user/family-archive")
	}
	return &immichMoveLedger{file: file, archive: archive}, nil
}

// pairFromMoveLedger records the SHA-1 of each archive file the ledger names
// whose Immich item is listed with the ledger's SHA-1, unless the file has
// one for its size already. The time the file was read is not known, and is
// recorded as 0. It reports how many it recorded.
func (s *Store) pairFromMoveLedger(ctx context.Context) (int64, error) {
	r, err := s.write.ExecContext(ctx, `INSERT INTO asset_sha1(asset_id,size_bytes,mtime,sha1)
	SELECT a.id,a.size_bytes,0,m.sha1 FROM immich_move_ledger m
	  JOIN assets a ON a.source_id='archive' AND a.relative_path=m.archive_path AND a.size_bytes=m.size_bytes
	  JOIN immich_items i ON i.immich_id=m.immich_id AND i.checksum=m.sha1
	 WHERE NOT EXISTS(SELECT 1 FROM asset_sha1 h WHERE h.asset_id=a.id AND h.size_bytes=a.size_bytes AND h.sha1!='')
	ON CONFLICT(asset_id) DO UPDATE SET size_bytes=excluded.size_bytes,mtime=excluded.mtime,sha1=excluded.sha1`)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
