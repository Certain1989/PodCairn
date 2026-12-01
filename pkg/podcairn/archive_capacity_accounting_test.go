package podcairn

import (
	"context"
	"math"
	"testing"
)

func TestArchiveCapacityAccounting(t *testing.T) {
	const tib int64 = 1 << 40
	ctx := context.Background()
	makeInv := func(v inventoryEntry) treeInventory {
		db, e := newInventoryIndex(ctx)
		catMust(t, e)
		t.Cleanup(func() { db.Close() })
		tx, e := db.BeginTx(ctx, nil)
		catMust(t, e)
		catMust(t, insertInventory(ctx, tx, v))
		catMust(t, tx.Commit())
		return treeInventory{index: db}
	}
	m := backupManifest{Trees: map[string]treeInventory{"config": makeInv(inventoryEntry{Path: catalogueName, Kind: "file", Size: 2 * tib}), "media": makeInv(inventoryEntry{Path: "episode", Kind: "file", Size: 3 * tib})}}
	config, media, _, err := restoreSpaceBudget(m, tib, false)
	if err != nil || config != 4*tib+2*(64<<20)+8192 || media != 3*tib+(64<<20)+8192 {
		t.Fatalf("physical restore accounting: %d %d %v", config, media, err)
	}
	config, media, rebuild, err := restoreSpaceBudget(m, tib, true)
	if err != nil || rebuild != 4*tib+(64<<20) || config != 2*rebuild+2*(64<<20) || media != 3*tib+(64<<20)+8192 {
		t.Fatalf("logical restore accounting: %d %d %d %v", config, media, rebuild, err)
	}
	if _, _, _, err = restoreSpaceBudget(m, math.MaxInt64/2, true); err == nil {
		t.Fatal("overflow accepted")
	}
	if _, err = inventoryReservation(makeInv(inventoryEntry{Path: "huge", Size: math.MaxInt64})); err == nil {
		t.Fatal("overflow accepted")
	}
	db, e := newInventoryIndex(ctx)
	catMust(t, e)
	defer db.Close()
	tx, e := db.BeginTx(ctx, nil)
	catMust(t, e)
	defer tx.Rollback()
	if insertInventory(ctx, tx, inventoryEntry{Path: "invalid", Size: -1}) == nil {
		t.Fatal("negative size accepted")
	}

	var ledger diskLedger
	space := func() (int64, int64, error) { return 12 * tib, 16 * tib, nil }
	release, err := ledger.reserve(space, config)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := ledger.reserve(space, 4*tib); err == nil {
		t.Fatal("oversubscribed device")
	}
	release()
	releaseAgain, err := ledger.reserve(space, 4*tib)
	if err != nil {
		t.Fatal(err)
	}
	releaseAgain()
}
