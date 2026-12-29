//go:build !linux

package responses

import (
	"runtime/metrics"
	"testing"
)

// A portable estimate; omit the metric if no runtime counters advanced.
func poolBufferCPUSeconds(_ *testing.B) float64 {
	samples := []metrics.Sample{
		{Name: "/cpu/classes/user:cpu-seconds"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/scavenge/total:cpu-seconds"},
	}
	metrics.Read(samples)
	var total float64
	for _, sample := range samples {
		total += sample.Value.Float64()
	}
	return total
}
