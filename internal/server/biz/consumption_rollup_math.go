package biz

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
)

// Exact sums make replacing a day reversible even when its cost is much larger
// than another day's contribution. Storing rounded float totals loses that day.
type consumptionRollupSum struct {
	value big.Rat
}

func (s consumptionRollupSum) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.value.RatString())
}

func (s *consumptionRollupSum) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	if _, ok := s.value.SetString(value); !ok {
		return fmt.Errorf("invalid consumption rollup sum %q", value)
	}
	return nil
}

func (s consumptionRollupSum) IsZero() bool {
	return s.value.Sign() == 0
}

func (s *consumptionRollupSum) add(value float64, sign int) error {
	if value == 0 {
		return nil
	}
	var term big.Rat
	if term.SetFloat64(value) == nil {
		return fmt.Errorf("non-finite consumption rollup contribution")
	}
	if sign < 0 {
		term.Neg(&term)
	}
	s.value.Add(&s.value, &term)
	return nil
}

func (s *consumptionRollupSum) float64() (float64, error) {
	value, _ := s.value.Float64()
	if math.IsInf(value, 0) {
		return 0, fmt.Errorf("consumption rollup sum exceeds float64")
	}
	return value, nil
}

func addConsumptionRollupCount(total *int64, value int64, sign int) error {
	if value < 0 || (sign > 0 && value > math.MaxInt64-*total) || (sign < 0 && value > *total) {
		return fmt.Errorf("consumption rollup count outside int64 bounds")
	}
	if sign > 0 {
		*total += value
	} else {
		*total -= value
	}
	return nil
}

type consumptionRollupMath struct {
	Requests            int64 `json:",omitzero"`
	Tokens              int64 `json:",omitzero"`
	ChannelRecords      int64 `json:",omitzero"`
	BilledRecords       int64 `json:",omitzero"`
	UnpricedRequests    int64 `json:",omitzero"`
	PricedRequests      int64 `json:",omitzero"`
	TokenPricedRequests int64 `json:",omitzero"`
	PricedTokens        int64 `json:",omitzero"`
	CacheRequests       int64 `json:",omitzero"`
	CacheRead           int64 `json:",omitzero"`
	CacheInput          int64 `json:",omitzero"`
	SuccessCount        int64 `json:",omitzero"`
	OutcomeCount        int64 `json:",omitzero"`
	FirstTokenCount     int64 `json:",omitzero"`
	SpeedCount          int64 `json:",omitzero"`
	CoefficientSamples  int64 `json:",omitzero"`
	CoefficientEligible int64 `json:",omitzero"`
	CoefficientTheory   int64 `json:",omitzero"`
	CoefficientObserved int64 `json:",omitzero"`

	Cost              consumptionRollupSum `json:",omitzero"`
	ChannelCost       consumptionRollupSum `json:",omitzero"`
	BilledCost        consumptionRollupSum `json:",omitzero"`
	PricedCost        consumptionRollupSum `json:",omitzero"`
	TokenPricedCost   consumptionRollupSum `json:",omitzero"`
	CacheCreationCost consumptionRollupSum `json:",omitzero"`
	FirstTokenSum     consumptionRollupSum `json:",omitzero"`
	SpeedSum          consumptionRollupSum `json:",omitzero"`
}

func (r *consumptionRollupMath) add(m ConsumptionMetrics, sign int) error {
	counts := [...]struct {
		total *int64
		value int64
	}{
		{&r.Requests, int64(m.RequestCount)},
		{&r.Tokens, m.TotalTokens},
		{&r.UnpricedRequests, int64(m.UnpricedRequestCount)},
		{&r.PricedRequests, int64(m.PricedRequestCount)},
		{&r.TokenPricedRequests, int64(m.TokenPricedRequestCount)},
		{&r.PricedTokens, m.PricedTokens},
		{&r.CacheRequests, int64(m.CacheRequests)},
		{&r.CacheRead, m.CacheReadTokens},
		{&r.CacheInput, m.CacheInputTokens},
		{&r.SuccessCount, m.SuccessCount},
		{&r.OutcomeCount, m.OutcomeCount},
		{&r.FirstTokenCount, m.FirstTokenCount},
		{&r.SpeedCount, m.SpeedSampleCount},
		{&r.CoefficientSamples, m.CoefficientSamples},
		{&r.CoefficientEligible, m.CoefficientEligible},
		{&r.CoefficientTheory, m.CoefficientTheoretical},
		{&r.CoefficientObserved, m.CoefficientObserved},
	}
	for _, count := range counts {
		if err := addConsumptionRollupCount(count.total, count.value, sign); err != nil {
			return err
		}
	}
	amounts := [...]struct {
		total *consumptionRollupSum
		value float64
	}{
		{&r.Cost, m.TotalCost},
		{&r.PricedCost, m.PricedCost},
		{&r.TokenPricedCost, m.TokenPricedCost},
		{&r.CacheCreationCost, m.CacheCreationCost},
		{&r.FirstTokenSum, m.FirstTokenSum},
		{&r.SpeedSum, m.SpeedSum},
	}
	for _, amount := range amounts {
		if err := amount.total.add(amount.value, sign); err != nil {
			return err
		}
	}
	for _, optional := range [...]struct {
		count *int64
		total *consumptionRollupSum
		value *float64
	}{{&r.ChannelRecords, &r.ChannelCost, m.ChannelCost}, {&r.BilledRecords, &r.BilledCost, m.BilledCost}} {
		if optional.value != nil {
			if err := addConsumptionRollupCount(optional.count, 1, sign); err != nil {
				return err
			}
			if err := optional.total.add(*optional.value, sign); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *consumptionRollupMath) metrics() (ConsumptionMetrics, error) {
	for _, count := range [...]int64{r.Requests, r.UnpricedRequests, r.PricedRequests, r.TokenPricedRequests, r.CacheRequests, r.ChannelRecords, r.BilledRecords} {
		if count > int64(math.MaxInt) {
			return ConsumptionMetrics{}, fmt.Errorf("consumption rollup count exceeds int")
		}
	}
	group := consumptionGroup{
		Requests: int(r.Requests), Tokens: r.Tokens, ChannelRecords: int(r.ChannelRecords), BilledRecords: int(r.BilledRecords),
		UnpricedRequests: int(r.UnpricedRequests), PricedRequests: int(r.PricedRequests), TokenPricedRequests: int(r.TokenPricedRequests), PricedTokens: r.PricedTokens,
		CacheRequests: int(r.CacheRequests), CacheRead: r.CacheRead, CacheInput: r.CacheInput,
		SuccessCount: r.SuccessCount, OutcomeCount: r.OutcomeCount, FirstTokenCount: r.FirstTokenCount, SpeedCount: r.SpeedCount,
	}
	for _, amount := range [...]struct {
		total *consumptionRollupSum
		value *float64
	}{
		{&r.Cost, &group.Cost},
		{&r.ChannelCost, &group.ChannelCost},
		{&r.BilledCost, &group.BilledCost},
		{&r.PricedCost, &group.PricedCost},
		{&r.TokenPricedCost, &group.TokenPricedCost},
		{&r.CacheCreationCost, &group.CacheCreationCost},
		{&r.FirstTokenSum, &group.FirstTokenSum},
		{&r.SpeedSum, &group.SpeedSum},
	} {
		value, err := amount.total.float64()
		if err != nil {
			return ConsumptionMetrics{}, err
		}
		*amount.value = value
	}
	metrics := group.metrics()
	// Divide the exact sum before converting to float64: multiplying the cost
	// by a million first can overflow even when the average is representable.
	if r.PricedTokens > 0 {
		var scaled big.Rat
		scaled.Mul(&r.TokenPricedCost.value, big.NewRat(1_000_000, r.PricedTokens))
		value, _ := scaled.Float64()
		if math.IsInf(value, 0) {
			return ConsumptionMetrics{}, fmt.Errorf("consumption rollup average exceeds float64")
		}
		metrics.AvgCostPerMillionTokens = &value
	}
	cache := consumptionCacheGroup{Samples: r.CoefficientSamples, Eligible: r.CoefficientEligible, Theoretical: r.CoefficientTheory, Observed: r.CoefficientObserved}
	cache.attach(&metrics)
	metrics.CacheCoefficient = cache.coefficient()
	return metrics, nil
}
