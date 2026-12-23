package agenttool

import (
	"context"
	"testing"
)

// checkTail asserts what tl serves against all the bytes written so far:
// Output from each offset of interest returns the newest max of them
// from the offset clamped into what is kept, and the total as next.
func checkTail(t *testing.T, tl *tail, all []byte) {
	t.Helper()
	total := int64(len(all))
	keptStart := max(0, total-int64(tl.max))
	for _, since := range []int64{-5, 0, keptStart - 1, keptStart, keptStart + 1, total - 1, total, total + 3} {
		want := since
		want = min(max(want, keptStart), total)
		text, next, err := tl.Output(context.Background(), since)
		if err != nil {
			t.Fatal(err)
		}
		if next != total || string(text) != string(all[want:]) {
			t.Fatalf("total %d: Output(%d) = %q, %d; want %q, %d", total, since, text, next, all[want:], total)
		}
	}
	if len(tl.buf) > 2*tl.max {
		t.Fatalf("total %d: %d bytes held, more than 2*max = %d", total, len(tl.buf), 2*tl.max)
	}
}

// The offsets hold across every compaction: the tail is checked after
// each write of a stream that compacts many times.
func TestTailOffsetsHoldAcrossCompactions(t *testing.T) {
	for _, max := range []int{1, 8, 17} {
		tl := &tail{max: max}
		var all []byte
		for i := range 40 * max {
			b := byte('a' + i%26)
			all = append(all, b)
			if n, err := tl.Write([]byte{b}); n != 1 || err != nil {
				t.Fatalf("write %d: %d, %v", i, n, err)
			}
			checkTail(t, tl, all)
		}
		// A write larger than the whole buffer keeps only its newest bytes.
		big := make([]byte, 5*max+3)
		for i := range big {
			big[i] = byte('A' + i%26)
		}
		all = append(all, big...)
		if n, err := tl.Write(big); n != len(big) || err != nil {
			t.Fatalf("big write: %d, %v", n, err)
		}
		checkTail(t, tl, all)
	}
}

// A one-byte write to a full tail does not reallocate: the buffer keeps
// its array and capacity from one compaction to the next.
func TestTailWritesDoNotReallocateWhenFull(t *testing.T) {
	const max = 16
	tl := &tail{max: max}
	// Past the first compaction, the array has the size it keeps.
	for range 4 * max {
		if _, err := tl.Write([]byte{'x'}); err != nil {
			t.Fatal(err)
		}
	}
	first, c := &tl.buf[0], cap(tl.buf)
	for range 10 * max {
		if _, err := tl.Write([]byte{'y'}); err != nil {
			t.Fatal(err)
		}
		if cap(tl.buf) != c || &tl.buf[0] != first {
			t.Fatalf("a write reallocated the full tail: cap %d, was %d", cap(tl.buf), c)
		}
	}
}

// A sealed tail lets its bytes go, keeps the count, and drops later
// writes while reporting them written.
func TestTailSealLetsTheBytesGo(t *testing.T) {
	tl := &tail{max: 8}
	if _, err := tl.Write([]byte("gone")); err != nil {
		t.Fatal(err)
	}
	tl.seal()
	if tl.buf != nil {
		t.Fatalf("still holds %d bytes", cap(tl.buf))
	}
	if n, err := tl.Write([]byte("late bytes")); n != 10 || err != nil {
		t.Fatalf("sealed write: %d, %v; want 10, nil", n, err)
	}
	for _, since := range []int64{0, 2, 4, 9} {
		text, next, err := tl.Output(context.Background(), since)
		if err != nil || len(text) != 0 || next != 4 {
			t.Fatalf("Output(%d) after seal: %q, %d, %v", since, text, next, err)
		}
	}
}
