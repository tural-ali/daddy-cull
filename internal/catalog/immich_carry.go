package catalog

import (
	"context"
	"database/sql"
	"time"
)

// While the archive holds a picture, its copy in Immich's library is anchored
// to the archive file and never shown, so every choice about the picture is
// made on the archive file. The archive's phone pictures are to leave it, and
// Immich will then be their only home; a picture culled here and emptied from
// the Bin leaves too. Either way the Immich copy stops being anchored and is
// shown, and without the choices made on the archive file it would come back
// as a picture nobody has looked at.
//
// So an Immich item shown as a picture of its own, that nobody has made a
// choice about here, takes over the choice made on a missing archive file
// with its bytes: kept, left for later, culled, and the heart. When more than
// one archive file had its bytes, the gentlest choice wins, keep before later
// before cull, and a heart on any of them, since a copy culled as one of two is
// not a picture culled. The turn given to the archive file comes too.
//
// It happens once per item, recorded in immich_carried, and only on an item
// with no decision of its own, so a choice made on the Immich item later is
// never overwritten, not even when the archive file comes back and goes again.
// The heart is not sent to Immich here: Immich keeps its own on the item.

// carryRank orders the choices from the one that loses the least.
var carryRank = map[string]int{"keep": 3, "later": 2, "cull": 1}

// carryDecisionsTx carries the choices over and reports how many items took
// one.
func carryDecisionsTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT ia.id,a.id,d.status,d.favourite FROM immich_items i
	  JOIN assets ia ON ia.id=i.asset_id
	  JOIN asset_sha1 h ON h.sha1=i.checksum
	  JOIN assets a ON a.id=h.asset_id AND a.source_id='archive' AND a.size_bytes=h.size_bytes
	  JOIN decisions d ON d.asset_id=a.id
	 WHERE ia.anchor_id IS NULL AND i.settled=1 AND i.checksum!=''
	   AND EXISTS(SELECT 1 FROM missing_assets m WHERE m.asset_id=a.id)
	   AND NOT EXISTS(SELECT 1 FROM decisions x WHERE x.asset_id=ia.id)
	   AND NOT EXISTS(SELECT 1 FROM immich_carried c WHERE c.asset_id=ia.id)
	   AND (d.status IN ('keep','later','cull') OR d.favourite=1)
	 ORDER BY ia.id,a.id`)
	if err != nil {
		return 0, err
	}
	type heir struct {
		from      int64
		status    string
		favourite bool
	}
	heirs := map[int64]*heir{}
	var order []int64
	for rows.Next() {
		var to, from int64
		var status string
		var favourite bool
		if err = rows.Scan(&to, &from, &status, &favourite); err != nil {
			rows.Close()
			return 0, err
		}
		h, ok := heirs[to]
		if !ok {
			h = &heir{status: "unreviewed"}
			heirs[to] = h
			order = append(order, to)
		}
		if h.from == 0 || carryRank[status] > carryRank[h.status] {
			h.from, h.status = from, status
		}
		h.favourite = h.favourite || favourite
	}
	if err = rows.Close(); err != nil {
		return 0, err
	}
	stamp := now.UTC().Format(time.RFC3339)
	for _, to := range order {
		h := heirs[to]
		// A culled picture carries no heart, as a choice made here never does.
		favourite := h.favourite && h.status != "cull"
		if _, err = tx.ExecContext(ctx, "INSERT INTO decisions(asset_id,status,favourite,revision) VALUES(?,?,?,1)", to, h.status, favourite); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO immich_carried(asset_id,from_asset_id,carried_at) VALUES(?,?,?)", to, h.from, stamp); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO asset_turns(asset_id,quarters,turned_at) SELECT ?,quarters,turned_at FROM asset_turns WHERE asset_id=?", to, h.from); err != nil {
			return 0, err
		}
	}
	return len(order), nil
}
