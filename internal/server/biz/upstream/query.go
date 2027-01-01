package upstream

import (
	"context"
	"time"

	"github.com/looplj/axonhub/internal/objects"
)

func EmptySnapshot() *objects.UpstreamKeySnapshot {
	return &objects.UpstreamKeySnapshot{Provider: objects.UpstreamProviderUnknown, BalanceState: objects.UpstreamQueryNever, RateState: objects.UpstreamQueryNever, Balances: []objects.UpstreamBalance{}}
}

func Due(state objects.UpstreamQueryState, next *time.Time, force bool, now time.Time) bool {
	if force {
		return true
	}
	if state == objects.UpstreamQueryUnsupported || state == objects.UpstreamQueryAuthRequired {
		return false
	}
	return next == nil || !now.Before(*next)
}

func (s *Session) Query(ctx context.Context, key string, previous *objects.UpstreamKeySnapshot, balanceDue, rateDue bool, interval time.Duration) *objects.UpstreamKeySnapshot {
	if s.Provider == objects.UpstreamProviderUnknown {
		return s.detectAndQuery(ctx, key, balanceDue, func(ctx context.Context, candidate *Session, read responseReader) *objects.UpstreamKeySnapshot {
			return candidate.query(ctx, key, previous, balanceDue, rateDue, interval, read)
		})
	}
	return s.query(ctx, key, previous, balanceDue, rateDue, interval, nil)
}

func (s *Session) query(ctx context.Context, key string, previous *objects.UpstreamKeySnapshot, balanceDue, rateDue bool, interval time.Duration, detected responseReader) *objects.UpstreamKeySnapshot {
	result := *previous
	result.Provider = s.Provider
	result.QueryVersion = QueryVersion
	now, next := time.Now().UTC(), time.Now().UTC().Add(interval)
	var readBalance func() ([]objects.UpstreamBalance, error)
	if balanceDue {
		readBalance = s.beginBalance(ctx, key, rateDue, detected)
	}
	if s.Provider == objects.UpstreamProviderNewAPI {
		s.prepareNewAPI(ctx, key, balanceDue)
	}
	if s.AccountCheckedAt != nil {
		result.AccountCheckedAt, result.AccountErrorCode = s.AccountCheckedAt, s.AccountErrorCode
		if s.Account != nil {
			result.Account = &objects.UpstreamAccountSnapshot{AccountID: s.Account.ID, Balance: s.Account.Balance, UpdatedAt: s.Account.SyncedAt}
		}
	}
	if rateDue {
		var rate *objects.UpstreamRateSnapshot
		var err error
		switch s.Provider {
		case objects.UpstreamProviderNewAPI:
			rate, result.UpstreamTokenID, result.UpstreamAccountID, err = s.newAPIRate(ctx, key, previous)
		case objects.UpstreamProviderSub2API:
			rate, err = s.sub2APIRate(ctx, key)
		default:
			code := s.AccountErrorCode
			if code == "" {
				code = "UNSUPPORTED"
			}
			err = &QueryError{Code: code}
		}
		s.recordRate(&result, now, next, rate, err)
	}
	if balanceDue {
		balances, err := readBalance()
		recordBalance(&result, now, next, balances, err)
	}
	return &result
}

func (s *Session) recordRate(result *objects.UpstreamKeySnapshot, now, next time.Time, rate *objects.UpstreamRateSnapshot, err error) {
	result.RateCheckedAt, result.NextRateCheckAt = &now, &next
	if err != nil {
		result.RateState, result.RateErrorCode = ErrorState(err), ErrorCode(err)
		if s.Provider == objects.UpstreamProviderNewAPI && s.AccountErrorCode != "" {
			result.RateErrorCode = "ACCOUNT_QUERY_FAILED"
		}
		if result.RateState != objects.UpstreamQueryError {
			result.Rate = nil
		}
	} else {
		result.Rate, result.RateState, result.RateErrorCode = rate, objects.UpstreamQuerySuccess, ""
		if rate.ValidUntil != nil && rate.ValidUntil.Before(next) {
			result.NextRateCheckAt = rate.ValidUntil
		}
	}
}

func recordBalance(result *objects.UpstreamKeySnapshot, now, next time.Time, balances []objects.UpstreamBalance, err error) {
	result.BalanceCheckedAt, result.NextBalanceCheckAt = &now, &next
	if err != nil {
		result.BalanceState, result.BalanceErrorCode = ErrorState(err), ErrorCode(err)
	} else {
		result.Balances, result.BalanceState, result.BalanceErrorCode, result.BalanceUpdatedAt = balances, objects.UpstreamQuerySuccess, "", &now
	}
}
