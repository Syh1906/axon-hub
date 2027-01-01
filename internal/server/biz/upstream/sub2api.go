package upstream

import (
	"context"
	"time"

	_ "time/tzdata"

	"github.com/looplj/axonhub/internal/objects"
)

// Sub2API 的额度和倍率互不依赖。两者接近同时返回时只写一次完整快照。
func (s *Session) QuerySub2APIWithProgress(ctx context.Context, key string, previous *objects.UpstreamKeySnapshot, interval time.Duration, publish func(*objects.UpstreamKeySnapshot)) *objects.UpstreamKeySnapshot {
	result := *previous
	result.Provider, result.QueryVersion = s.Provider, QueryVersion
	now := time.Now().UTC()
	next := now.Add(interval)
	type part struct {
		apply func()
		ok    bool
	}
	ready := make(chan part, 2)
	startRead(ctx, "key_balance", s.beginBalance(ctx, key, false, nil), func(balances []objects.UpstreamBalance, err error) {
		ready <- part{func() { recordBalance(&result, now, next, balances, err) }, err == nil}
	})
	startRead(ctx, "key_rate", func() (*objects.UpstreamRateSnapshot, error) {
		return s.sub2APIRate(ctx, key)
	}, func(rate *objects.UpstreamRateSnapshot, err error) {
		ready <- part{func() { s.recordRate(&result, now, next, rate, err) }, err == nil}
	})
	first := <-ready
	first.apply()
	if first.ok {
		select {
		case second := <-ready:
			second.apply()
			return &result
		case <-time.After(500 * time.Millisecond):
			partial := result
			publish(&partial)
		case <-ctx.Done():
		}
	}
	(<-ready).apply()
	return &result
}

func parseSub2APIBalance(data map[string]any) ([]objects.UpstreamBalance, error) {
	valid, ok := data["isValid"].(bool)
	if !ok {
		return nil, &QueryError{Code: "INVALID_RESPONSE"}
	}
	if !valid {
		return nil, &QueryError{Code: "UNAUTHORIZED"}
	}
	balance := objects.UpstreamBalance{Currency: "USD", Unit: "CURRENCY", Used: optionalNumber(record(record(data["usage"])["total"])["actual_cost"])}
	switch {
	case text(data["mode"]) == "quota_limited":
		quota := record(data["quota"])
		balance.Kind = objects.UpstreamBalanceKey
		balance.Amount, balance.Limit = optionalNumber(quota["remaining"]), optionalNumber(quota["limit"])
		if used := optionalNumber(quota["used"]); used != nil {
			balance.Used = used
		}
		balance.ExpiresAt = timestamp(data["expires_at"])
	case data["balance"] != nil:
		balance.Kind, balance.Amount = objects.UpstreamBalanceAccount, optionalNumber(data["balance"])
	default:
		balance.Kind, balance.Amount = objects.UpstreamBalanceSubscription, optionalNumber(data["remaining"])
		balance.Unlimited = balance.Amount != nil && balance.Amount.IsNegative()
		if balance.Unlimited {
			balance.Amount = nil
		}
		balance.ExpiresAt = timestamp(record(data["subscription"])["expires_at"])
	}
	if balance.Amount == nil && balance.Used == nil && !balance.Unlimited {
		// A rate-only key or a plan without a current subscription can explicitly
		// report no amount. Replace the old snapshot and retain any key expiry.
		missing := data["balance_available"] == false && data["balance"] == nil &&
			data["quota"] == nil && data["remaining"] == nil && data["subscription"] == nil &&
			(text(data["mode"]) == "quota_limited" || text(data["mode"]) == "unrestricted")
		if !missing {
			return nil, &QueryError{Code: "INVALID_RESPONSE"}
		}
	}
	return []objects.UpstreamBalance{balance}, nil
}

func (s *Session) sub2APIRate(ctx context.Context, key string) (*objects.UpstreamRateSnapshot, error) {
	data, err := s.Client.request(ctx, "/v1/sub2api/billing", key, 0)
	if err != nil {
		return nil, err
	}
	if text(data["object"]) != "sub2api.key_billing" || positiveID(data["schema_version"]) != 1 || text(data["billing_scope"]) != "token" {
		return nil, &QueryError{Code: "UNSUPPORTED_RATE_SCHEMA"}
	}
	multiplier, ok := number(data["effective_rate_multiplier"])
	observedAt := timestamp(data["observed_at"])
	if !ok || multiplier.IsNegative() || observedAt == nil {
		return nil, &QueryError{Code: "INVALID_RESPONSE"}
	}
	now := time.Now().UTC()
	if observedAt.After(now.Add(time.Minute)) || observedAt.Before(now.Add(-30*time.Minute)) {
		return nil, &QueryError{Code: "STALE_RESPONSE"}
	}
	rate := &objects.UpstreamRateSnapshot{Multiplier: multiplier, ObservedAt: *observedAt, SyncedAt: now}
	if data["peak_rate_enabled"] == true {
		location, err := time.LoadLocation(text(data["timezone"]))
		if err != nil {
			return nil, &QueryError{Code: "UNSUPPORTED_RATE_SCHEMA"}
		}
		local := observedAt.In(location)
		for _, field := range []string{"peak_start", "peak_end"} {
			clock, err := time.Parse("15:04", text(data[field]))
			if err != nil {
				return nil, &QueryError{Code: "UNSUPPORTED_RATE_SCHEMA"}
			}
			boundary := time.Date(local.Year(), local.Month(), local.Day(), clock.Hour(), clock.Minute(), 0, 0, location)
			if !boundary.After(local) {
				boundary = boundary.AddDate(0, 0, 1)
			}
			if rate.ValidUntil == nil || boundary.Before(*rate.ValidUntil) {
				rate.ValidUntil = &boundary
			}
		}
	}
	return rate, nil
}
