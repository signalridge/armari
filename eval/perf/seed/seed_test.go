// Package seed fills an initialised armari library with synthetic
// metadata-only papers for list-performance measurements (list-performance
// measurement helper). It is a test so that it may use internal/testkit:
//
//	ARMARI_DATA_DIR=$D ARMARI_LIBRARY_DIR=$L armari library init
//	ARMARI_SEED_DATA=$D ARMARI_SEED_LIB=$L ARMARI_SEED_N=10000 go test ./eval/perf/seed -run TestSeed -count=1
package seed

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/signalridge/armari/internal/platform/store"
	"github.com/signalridge/armari/internal/testkit"
)

// TestSeed populates the library named by ARMARI_SEED_DATA / ARMARI_SEED_LIB.
func TestSeed(t *testing.T) {
	data, lib := os.Getenv("ARMARI_SEED_DATA"), os.Getenv("ARMARI_SEED_LIB")
	if data == "" || lib == "" {
		t.Skip("set ARMARI_SEED_DATA and ARMARI_SEED_LIB to seed a library")
	}
	n := 10000
	if v := os.Getenv("ARMARI_SEED_N"); v != "" {
		var err error
		if n, err = strconv.Atoi(v); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	db, err := store.Open(ctx, data, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := testkit.SeedLibrary(ctx, db, lib, testkit.LibraryConfig{
		NumPapers:           n,
		AttachmentsPerPaper: 1,
		WithTags:            true,
		WithCollections:     true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d papers", n)
}
