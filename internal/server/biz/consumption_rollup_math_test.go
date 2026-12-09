package biz

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestConsumptionRollupMathReversibleAcrossSerialization(t *testing.T) {
	for _, tc := range []struct {
		name  string
		large float64
		small float64
	}{
		{name: "small cost after large day", large: 1e16, small: 1},
		{name: "subnormal cost survives contraction", large: math.MaxFloat64, small: math.SmallestNonzeroFloat64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sum consumptionRollupMath
			large := ConsumptionMetrics{RequestCount: 1, TotalCost: tc.large, BilledCost: &tc.large}
			small := ConsumptionMetrics{RequestCount: 1, TotalCost: tc.small, BilledCost: &tc.small}
			require.NoError(t, sum.add(large, 1))
			require.NoError(t, sum.add(small, 1))
			encoded, err := json.Marshal(&sum)
			require.NoError(t, err)
			var restored consumptionRollupMath
			require.NoError(t, json.Unmarshal(encoded, &restored))
			require.NoError(t, restored.add(large, -1))
			metrics, err := restored.metrics()
			require.NoError(t, err)
			require.Equal(t, tc.small, metrics.TotalCost)
			require.Equal(t, &tc.small, metrics.BilledCost)
			require.Equal(t, 1, metrics.RequestCount)
			require.NoError(t, restored.add(small, -1))
			metrics, err = restored.metrics()
			require.NoError(t, err)
			require.Zero(t, metrics.TotalCost)
			require.Nil(t, metrics.BilledCost)
		})
	}
}

func TestConsumptionRollupMathRetainsZeroVersusUnknown(t *testing.T) {
	var sum consumptionRollupMath
	known := ConsumptionMetrics{RequestCount: 1, BilledCost: lo.ToPtr(0.0), ChannelCost: lo.ToPtr(0.0)}
	unknown := ConsumptionMetrics{RequestCount: 1}
	require.NoError(t, sum.add(known, 1))
	require.NoError(t, sum.add(unknown, 1))
	metrics, err := sum.metrics()
	require.NoError(t, err)
	require.Equal(t, lo.ToPtr(0.0), metrics.BilledCost)
	require.Equal(t, lo.ToPtr(0.0), metrics.ChannelCost)
	require.NoError(t, sum.add(known, -1))
	metrics, err = sum.metrics()
	require.NoError(t, err)
	require.Equal(t, 1, metrics.RequestCount)
	require.Nil(t, metrics.BilledCost)
	require.Nil(t, metrics.ChannelCost)
}

func TestConsumptionRollupMathBounds(t *testing.T) {
	t.Run("integer overflow", func(t *testing.T) {
		var sum consumptionRollupMath
		require.NoError(t, sum.add(ConsumptionMetrics{TotalTokens: math.MaxInt64}, 1))
		require.ErrorContains(t, sum.add(ConsumptionMetrics{TotalTokens: 1}, 1), "bounds")
	})
	t.Run("integer underflow", func(t *testing.T) {
		var sum consumptionRollupMath
		require.ErrorContains(t, sum.add(ConsumptionMetrics{OutcomeCount: 1}, -1), "bounds")
	})
	t.Run("negative count", func(t *testing.T) {
		var sum consumptionRollupMath
		require.ErrorContains(t, sum.add(ConsumptionMetrics{CacheInputTokens: -1}, 1), "bounds")
	})
	t.Run("coefficient overflow", func(t *testing.T) {
		var sum consumptionRollupMath
		require.NoError(t, sum.add(ConsumptionMetrics{CoefficientTheoretical: math.MaxInt64}, 1))
		require.ErrorContains(t, sum.add(ConsumptionMetrics{CoefficientTheoretical: 1}, 1), "bounds")
	})
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run("nonfinite", func(t *testing.T) {
			var sum consumptionRollupMath
			require.ErrorContains(t, sum.add(ConsumptionMetrics{TotalCost: value}, 1), "non-finite")
		})
	}
	t.Run("finite contributions exceed float", func(t *testing.T) {
		var sum consumptionRollupMath
		require.NoError(t, sum.add(ConsumptionMetrics{TotalCost: math.MaxFloat64}, 1))
		require.NoError(t, sum.add(ConsumptionMetrics{TotalCost: math.MaxFloat64}, 1))
		_, err := sum.metrics()
		require.ErrorContains(t, err, "exceeds float64")
	})
	t.Run("million token average avoids intermediate overflow", func(t *testing.T) {
		var sum consumptionRollupMath
		require.NoError(t, sum.add(ConsumptionMetrics{TokenPricedCost: 1e308, PricedTokens: 1_000_000_000}, 1))
		metrics, err := sum.metrics()
		require.NoError(t, err)
		require.InEpsilon(t, 1e305, *metrics.AvgCostPerMillionTokens, 1e-15)
	})
	t.Run("unrepresentable average", func(t *testing.T) {
		var sum consumptionRollupMath
		require.NoError(t, sum.add(ConsumptionMetrics{TokenPricedCost: math.MaxFloat64, PricedTokens: 1}, 1))
		_, err := sum.metrics()
		require.ErrorContains(t, err, "average exceeds float64")
	})
}
