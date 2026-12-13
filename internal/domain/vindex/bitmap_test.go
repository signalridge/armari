package vindex

import (
	"slices"
	"testing"
)

func TestBitmapBasic(t *testing.T) {
	var nilBm *Bitmap
	if !nilBm.IsEmpty() || nilBm.Len() != 0 || nilBm.Contains(1) {
		t.Fatal("nil bitmap should behave as empty")
	}
	nilBm.Add(1)
	nilBm.Remove(1)

	bm := NewBitmap()
	if !bm.IsEmpty() || bm.Len() != 0 {
		t.Fatal("empty bitmap should report IsEmpty=true, Len=0")
	}

	bm.Add(-5, 0, 1, 4095, 4096, 4097, 1<<40)
	if bm.IsEmpty() {
		t.Fatal("non-empty bitmap should not report IsEmpty")
	}
	if bm.Len() != 6 {
		t.Fatalf("Len() = %d, want 6", bm.Len())
	}
	if bm.Contains(-5) {
		t.Fatal("negative ID should not be contained")
	}
	for _, id := range []int64{0, 1, 4095, 4096, 4097, 1 << 40} {
		if !bm.Contains(id) {
			t.Fatalf("expected Contains(%d) == true", id)
		}
	}
	if bm.Contains(2) || bm.Contains(4094) {
		t.Fatal("unexpected Contains == true for absent ID")
	}

	// Duplicate add should not change count.
	bm.Add(4096, 1<<40)
	if bm.Len() != 6 {
		t.Fatalf("Len() after duplicate Add = %d, want 6", bm.Len())
	}

	want := []int64{0, 1, 4095, 4096, 4097, 1 << 40}
	if got := bm.Slice(); !slices.Equal(got, want) {
		t.Fatalf("Slice() = %v, want %v", got, want)
	}

	// Early stop in ForEach.
	var visited []int64
	bm.ForEach(func(id int64) bool {
		visited = append(visited, id)
		return len(visited) < 3
	})
	if !slices.Equal(visited, []int64{0, 1, 4095}) {
		t.Fatalf("early-stop ForEach visited %v", visited)
	}

	// Remove all items.
	for _, id := range want {
		bm.Remove(id)
	}
	bm.Remove(999999)
	if !bm.IsEmpty() || bm.Len() != 0 {
		t.Fatalf("expected empty after removing all, got Len=%d", bm.Len())
	}
}

func TestBitmapSetOpsAndClone(t *testing.T) {
	a := NewBitmap(1, 2, 4096, 1<<42)
	b := NewBitmap(2, 3, 4096, 1<<42, 1<<43)

	inter := a.And(b)
	if got, want := inter.Slice(), []int64{2, 4096, 1 << 42}; !slices.Equal(got, want) {
		t.Fatalf("And() = %v, want %v", got, want)
	}

	union := a.Or(b)
	if got, want := union.Slice(), []int64{1, 2, 3, 4096, 1 << 42, 1 << 43}; !slices.Equal(got, want) {
		t.Fatalf("Or() = %v, want %v", got, want)
	}

	cloned := a.Clone()
	cloned.Add(99)
	if a.Contains(99) {
		t.Fatal("mutating Clone affected original bitmap")
	}
}
