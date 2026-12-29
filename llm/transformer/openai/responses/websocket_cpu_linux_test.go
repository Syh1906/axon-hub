package responses

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The process clock includes both TLS peers. Unlike runtime/metrics it advances
// even when a short measured interval contains no GC cycle.
func poolBufferCPUSeconds(b *testing.B) float64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_PROCESS_CPUTIME_ID, &ts); err != nil {
		b.Fatal(err)
	}
	return float64(ts.Nano()) / float64(time.Second)
}
