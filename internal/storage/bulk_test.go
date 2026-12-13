package storage_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/ianperez/retrocache/internal/storage"
)

func TestUpsertGamesBatchAndAltTitles(t *testing.T) {
	store, _, _, _ := openTestStore(t)
	ctx := context.Background()

	const n = 500
	inputs := make([]storage.UpsertGameInput, 0, n)
	for i := range n {
		lbID := int64(10000 + i)
		inputs = append(inputs, storage.UpsertGameInput{
			SystemSlug:     "snes",
			CanonicalTitle: fmt.Sprintf("Bulk Retro Game %04d", i),
			Description:    fmt.Sprintf("Adventure number %d on SNES.", i),
			ReleaseDate:    "1993-01-01",
			LaunchBoxID:    &lbID,
			Source:         "launchbox",
			RomHashes: []storage.RomHash{
				{CRC32: fmt.Sprintf("%08X", 0x10000000+i), RomFilename: fmt.Sprintf("game_%04d.sfc", i), Source: "libretro"},
			},
		})
	}

	res, err := store.UpsertGamesBatch(ctx, inputs)
	if err != nil {
		t.Fatalf("UpsertGamesBatch initial: %v", err)
	}
	if res.Inserted != n || res.Merged != 0 || res.HashesAdded != n {
		t.Fatalf("unexpected initial batch result: %+v", res)
	}

	// Re-run batch -> all 500 should merge cleanly with 0 duplicates!
	res2, err := store.UpsertGamesBatch(ctx, inputs)
	if err != nil {
		t.Fatalf("UpsertGamesBatch merge: %v", err)
	}
	if res2.Inserted != 0 || res2.Merged != n {
		t.Fatalf("expected 500 merged on repeat batch, got %+v", res2)
	}

	// Attach alt titles by LaunchBox ID and confirm FTS5 indexes them via trigger!
	updated, err := store.AppendAltTitlesByLaunchBoxID(ctx, map[int64][]string{
		10042: {"Secret Alias Title Forty Two"},
	})
	if err != nil || updated != 1 {
		t.Fatalf("AppendAltTitlesByLaunchBoxID failed: updated=%d err=%v", updated, err)
	}

	hits, _, err := store.SearchGames(ctx, "Secret Alias Title", "snes", 10, 0)
	if err != nil || len(hits) != 1 || hits[0].CanonicalTitle != "Bulk Retro Game 0042" {
		t.Fatalf("expected FTS5 hit on appended alt title, got len=%d err=%v", len(hits), err)
	}
}
