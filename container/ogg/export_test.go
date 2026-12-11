package ogg

import (
	"github.com/colespringer/waxflow/container"
	"github.com/colespringer/waxflow/container/internal/diag"
)

// scanDemuxer is a demuxer over src with nothing parsed, for driving its page
// reads alone.
func scanDemuxer(src container.Source) *Demuxer {
	return &Demuxer{src: src, totalSize: src.Size(), win: newWindow(src), log: &diag.Log{}}
}

// HeldForTest is how many bytes the read window holds.
func (d *Demuxer) HeldForTest() int64 { return int64(len(d.win.buf)) }

// SummedForTest is how many bytes the demuxer has fed to the page checksum.
func (d *Demuxer) SummedForTest() int64 { return d.win.summed }

// LowerBisectWindowForTest makes a seek bisect any span over n bytes, and
// returns what puts the window back.
func LowerBisectWindowForTest(n int64) (restore func()) {
	was := bisectWindow
	bisectWindow = n
	return func() { bisectWindow = was }
}
