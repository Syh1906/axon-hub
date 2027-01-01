package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/httpclient"
)

func TestSub2APIBalanceView(t *testing.T) {
	for _, tc := range []struct {
		name, response, amount, used string
	}{
		{"wallet", `{"mode":"unrestricted","isValid":true,"balance":12.5,"remaining":12.5}`, "12.5", ""},
		{"subscription", `{"mode":"unrestricted","isValid":true,"remaining":12,"subscription":{}}`, "12", ""},
		{"quota", `{"mode":"quota_limited","isValid":true,"quota":{"limit":10,"remaining":7,"used":3}}`, "7", "3"},
		{"legacy", `{"isValid":true,"balance":5,"usage":{"total":{"actual_cost":1.5}}}`, "5", "1.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
				calls.Add(1)
				if r.URL.RequestURI() != "/v1/usage?view=balance" {
					return 0, 400, `{}`
				}
				return 0, 200, tc.response
			})
			s := client.NewSession(objects.UpstreamProviderSub2API, nil)
			result := s.Query(t.Context(), "fixture", EmptySnapshot(), true, false, time.Minute)
			require.Equal(t, int32(1), calls.Load())
			require.Equal(t, objects.UpstreamQuerySuccess, result.BalanceState)
			require.Len(t, result.Balances, 1)
			b := result.Balances[0]
			require.Equal(t, tc.amount, b.Amount.String())
			if tc.used == "" {
				require.Nil(t, b.Used)
			} else {
				require.Equal(t, tc.used, b.Used.String())
			}
		})
	}
}

func TestSub2APIUnavailableBalanceReplacesPreviousAmount(t *testing.T) {
	for _, body := range []string{
		`{"mode":"quota_limited","isValid":true,"balance_available":false,"expires_at":"2030-01-01T00:00:00Z","rate_limits":[{"window":"5h"}]}`,
		`{"mode":"unrestricted","isValid":true,"planName":"Weekly","balance_available":false}`,
	} {
		client := balanceTestClient(t, func(*http.Request) (time.Duration, int, string) {
			return 0, 200, body
		})
		s := client.NewSession(objects.UpstreamProviderSub2API, nil)
		old := EmptySnapshot()
		balances, err := parseSub2APIBalance(map[string]any{"isValid": true, "balance": "10"})
		require.NoError(t, err)
		old.Balances = balances
		result := s.Query(t.Context(), "fixture", old, true, false, time.Minute)
		require.Equal(t, objects.UpstreamQuerySuccess, result.BalanceState)
		require.Len(t, result.Balances, 1)
		require.Nil(t, result.Balances[0].Amount)
		require.False(t, result.Balances[0].Unlimited)
		if strings.Contains(body, "expires_at") {
			require.NotNil(t, result.Balances[0].ExpiresAt)
		}
	}
	_, err := parseSub2APIBalance(map[string]any{"mode": "unrestricted", "isValid": true})
	require.Equal(t, "INVALID_RESPONSE", ErrorCode(err))
}

func TestDetectionPrefersBalanceOverRateOnlyKey(t *testing.T) {
	client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
		switch r.URL.Path {
		case "/v1/usage":
			return 0, 200, `{"mode":"quota_limited","isValid":true,"balance_available":false}`
		case "/v1/dashboard/billing/subscription":
			return 0, 200, `{"hard_limit_usd":50,"start_date":"2026-12-01","end_date":"2027-01-01"}`
		case "/v1/dashboard/billing/usage":
			return 0, 200, `{"total_usage":1275}`
		default:
			return 0, 404, `{}`
		}
	})
	s := client.NewSession(objects.UpstreamProviderUnknown, nil)
	result := s.Query(t.Context(), "fixture", EmptySnapshot(), true, false, time.Minute)
	require.Equal(t, objects.UpstreamProviderBilling, result.Provider)
	require.Equal(t, "37.25", result.Balances[0].Amount.String())
}

// 使用虚拟时钟验证真实的请求截止时间，避免依赖外网或等待生产超时时长。
func TestSlowBalanceIndependentOfRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var rateElapsed time.Duration
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/v1/usage":
				return 12 * time.Second, 200, `{"isValid":true,"balance":9}`
			case "/v1/sub2api/billing":
				rateElapsed = time.Since(start)
				return 20 * time.Second, 200, `{}`
			default:
				return 0, 404, `{}`
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), RefreshTimeout)
		defer cancel()
		session := client.NewSession(objects.UpstreamProviderSub2API, nil)
		result := session.Query(ctx, "fixture-key", EmptySnapshot(), true, true, time.Minute)
		require.Equal(t, 12*time.Second, time.Since(start))
		require.Zero(t, rateElapsed)
		require.Equal(t, objects.UpstreamQuerySuccess, result.BalanceState)
		require.Equal(t, "9", result.Balances[0].Amount.String())
		require.Equal(t, "TIMEOUT", result.RateErrorCode)
	})
}

func TestNewAPISlowAccountDoesNotDelayKeyBalance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var keyStarted, accountStarted time.Duration
		var rateCalls atomic.Int32
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/api/status":
				return 4 * time.Second, 200, `{"data":{"quota_per_unit":1000,"quota_display_type":"USD"}}`
			case "/api/user/self":
				accountStarted = time.Since(start)
				return 30 * time.Second, 200, `{}`
			case "/api/usage/token/":
				keyStarted = time.Since(start)
				return 11 * time.Second, 200, `{"data":{"object":"token_usage","total_available":3000}}`
			default:
				rateCalls.Add(1)
				return 0, 404, `{}`
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), RefreshTimeout)
		defer cancel()
		s := client.NewSession(objects.UpstreamProviderNewAPI, &objects.UpstreamAccountCredentials{AccountToken: "fixture-account", AccountID: 1})
		result := s.Query(ctx, "fixture", EmptySnapshot(), true, true, time.Minute)
		require.Zero(t, keyStarted)
		require.Zero(t, accountStarted)
		require.Equal(t, "3", result.Balances[0].Amount.String())
		require.Equal(t, "USD", result.Balances[0].Currency)
		require.Equal(t, "TIMEOUT", result.AccountErrorCode)
		require.Equal(t, "ACCOUNT_QUERY_FAILED", result.RateErrorCode)
		require.Zero(t, rateCalls.Load())
	})
}

func TestDetectionReusesOnlyTheCurrentKeysBalance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var usageCalls atomic.Int32
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/api/status":
				return 7 * time.Second, 404, `{}`
			case "/api/usage/token/":
				return 30 * time.Second, 404, `{}`
			case "/v1/usage":
				if r.URL.Query().Get("view") != "balance" {
					return 0, 400, `{}`
				}
				call := usageCalls.Add(1)
				return 10 * time.Second, 200, fmt.Sprintf(`{"isValid":true,"balance":%d}`, call)
			default:
				return 0, 404, `{}`
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), RefreshTimeout)
		defer cancel()
		s := client.NewSession(objects.UpstreamProviderUnknown, nil)
		first := s.Query(ctx, "one", EmptySnapshot(), true, true, time.Minute)
		require.Equal(t, "1", first.Balances[0].Amount.String())
		require.EqualValues(t, 1, usageCalls.Load())
		second := s.Query(t.Context(), "two", EmptySnapshot(), true, false, time.Minute)
		require.Equal(t, "2", second.Balances[0].Amount.String())
		again := s.Query(t.Context(), "one", first, true, false, time.Minute)
		require.Equal(t, "3", again.Balances[0].Amount.String())
	})
}

func TestNewAPIMetadataAloneDoesNotHideAWorkingBalance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/api/status":
				return time.Second, 200, `{"data":{"quota_per_unit":1000}}`
			case "/api/usage/token/":
				return time.Minute, 200, `{}`
			case "/v1/usage":
				return time.Second, 200, `{"isValid":true,"balance":18}`
			default:
				return 0, 404, `{}`
			}
		})
		session := client.NewSession(objects.UpstreamProviderUnknown, nil)
		result := session.Query(t.Context(), "fixture", EmptySnapshot(), true, true, time.Minute)
		require.Equal(t, objects.UpstreamProviderSub2API, result.Provider)
		require.Equal(t, objects.UpstreamQuerySuccess, result.BalanceState)
		require.Equal(t, "18", result.Balances[0].Amount.String())
	})
}

func TestDetectionCompletesBillingUsageWhileHigherPriorityProbesWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var subscriptions, usage atomic.Int32
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/v1/dashboard/billing/subscription":
				subscriptions.Add(1)
				return 6 * time.Second, 200, `{"hard_limit_usd":50,"start_date":"2026-12-01","end_date":"2027-01-01"}`
			case "/v1/dashboard/billing/usage":
				usage.Add(1)
				return 5 * time.Second, 200, `{"total_usage":1275}`
			default:
				return time.Minute, 404, `{}`
			}
		})
		session := client.NewSession(objects.UpstreamProviderUnknown, nil)
		result := session.Query(t.Context(), "fixture", EmptySnapshot(), true, true, time.Minute)
		require.Equal(t, objects.UpstreamProviderBilling, result.Provider)
		require.Equal(t, objects.UpstreamQuerySuccess, result.BalanceState)
		require.Equal(t, "37.25", result.Balances[0].Amount.String())
		require.EqualValues(t, 1, subscriptions.Load())
		require.EqualValues(t, 1, usage.Load())
		require.LessOrEqual(t, time.Since(start), RefreshTimeout)
	})
}

func TestDetectionPrefersNewAPIWhenBillingAlsoResponds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := balanceTestClient(t, func(r *http.Request) (time.Duration, int, string) {
			switch r.URL.Path {
			case "/api/usage/token/":
				return 18 * time.Second, 200, `{"data":{"object":"token_usage","total_available":4}}`
			case "/v1/dashboard/billing/subscription":
				return 0, 200, `{"balance":9}`
			default:
				return 0, 404, `{}`
			}
		})
		s := client.NewSession(objects.UpstreamProviderUnknown, nil)
		result := s.Query(t.Context(), "fixture", EmptySnapshot(), true, false, time.Minute)
		require.Equal(t, objects.UpstreamProviderNewAPI, s.Provider)
		require.Equal(t, "4", result.Balances[0].Amount.String())
	})
}

func balanceTestClient(t *testing.T, reply func(*http.Request) (time.Duration, int, string)) *Client {
	t.Helper()
	transport := walletTransport(func(r *http.Request) (*http.Response, error) {
		delay, status, body := reply(r)
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(delay):
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	})
	client, err := NewClient(httpclient.NewHttpClientWithClient(&http.Client{Transport: transport}), "https://upstream.test")
	require.NoError(t, err)
	return client
}
