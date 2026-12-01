package podcairn

import (
	"math"
	"testing"
)

func TestArchiveCapacityAccounting(t *testing.T) {
	const tib int64 = 1 << 40
	m := backupManifest{Trees: map[string]treeInventory{
		"config": {Entries: []inventoryEntry{{Path: catalogueName, Kind: "file", Size: 2 * tib}}},
		"media":  {Entries: []inventoryEntry{{Path: "episode", Kind: "file", Size: 3 * tib}}},
	}}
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
	for _, n := range []int64{-1, math.MaxInt64} {
		if _, err = inventoryReservation(treeInventory{Entries: []inventoryEntry{{Size: n}}}); err == nil {
			t.Fatalf("invalid size %d accepted", n)
		}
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
