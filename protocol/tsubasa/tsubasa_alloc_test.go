//go:build !race

package tsubasa

import (
	"testing"
	"time"
)

func TestOutboundPacketConnDeadlineTimerPoolZeroAllocs(t *testing.T) {
	releaseUDPDeadlineTimer(acquireUDPDeadlineTimer(time.Second))
	allocs := testing.AllocsPerRun(50, func() {
		tm := acquireUDPDeadlineTimer(time.Second)
		releaseUDPDeadlineTimer(tm)
	})
	if allocs != 0 {
		t.Fatalf("deadline timer pool allocs = %v, want 0", allocs)
	}
}
