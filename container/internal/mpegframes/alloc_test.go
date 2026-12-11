//go:build !race

package mpegframes

import (
	"context"
	"runtime"
	"slices"
	"testing"

	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/srcwin"
)

// TestMeasurePassAllocatesOneWindow is the daemon's measure pass in the units
// that matter for it: a seek to the end walks the whole index without reading
// a packet, and the window must slide behind that walk rather than be rebuilt
// at every window boundary it crosses. Before the walk trimmed behind itself
// and read the next header with the frame ahead of it, a frame straddling the
// window's end made every boundary a rebase into fresh storage: one window
// allocated per window walked, the whole file's worth over a long stream.
//
// Excluded under -race for the reason srcwin's own allocation pin is: the
// detector's accounting swamps the measurement.
func TestMeasurePassAllocatesOneWindow(t *testing.T) {
	const n = 32000 // 13 MB, over a hundred windows
	w, _ := countedWalk(t, frames(n))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := w.Landing(context.Background(), n-10); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)

	// The index itself is n offsets the walk must build, and append grows a
	// large slice by a quarter at a time, so its total allocation is about
	// five times its final size; six is the budget. What must not appear on
	// top of that is a window per window, in bytes or in allocations.
	windows := uint64(n * frameLen / srcwin.Chunk)
	index := uint64(6 * 8 * n)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 4*srcwin.Chunk+index {
		t.Errorf("a landing over %d windows allocated %d bytes, want no more than %d plus the index's %d",
			windows, grew, 4*srcwin.Chunk, index)
	}
	if mallocs := after.Mallocs - before.Mallocs; mallocs > windows/2 {
		t.Errorf("a landing over %d windows made %d allocations, want fewer than one per window", windows, mallocs)
	}
}

// TestAJoinWalkHoldsOneWindow: telling frames joined behind a stream of
// varying frame sizes from its own walks that stream's frames once, and the
// window slides behind the walk, so a long first chapter costs a window of
// memory, not its own size.
func TestAJoinWalkHoldsOneWindow(t *testing.T) {
	const n = 16000 // about 7 MB of first stream, dozens of windows
	data := slices.Concat(variedStream(n, n, 576, 1000), frames(4))
	var o walkOpts
	w := New(container.BytesSource(data), int64(len(data)), o.bare())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	tag, _, err := w.Begin(0)
	runtime.ReadMemStats(&after)
	if err != nil || !tag.Joined {
		t.Fatalf("Begin: joined %v, %v; want the frames behind the stream taken for a join", tag.Joined, err)
	}
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 4*srcwin.Chunk {
		t.Errorf("the walk over a %d-byte stream allocated %d bytes, want no more than %d", len(data), grew, 4*srcwin.Chunk)
	}
}
