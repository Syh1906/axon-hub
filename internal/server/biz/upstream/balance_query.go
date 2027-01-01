package upstream

import (
	"context"
	"net/url"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
)

type responseReader func() (map[string]any, error)

// 同一次刷新中的独立读取共用父请求的截止时间。调用方决定每个结果的用途。
func startRead[T any](ctx context.Context, operation string, read func() (T, error), done func(T, error)) {
	go func() {
		var data T
		var err error
		defer func() {
			if recover() != nil {
				log.Error(ctx, "上游查询异常退出", log.String("operation", operation))
				err = &QueryError{Code: "QUERY_FAILED"}
			}
			done(data, err)
		}()
		data, err = read()
	}()
}

func asyncRead(ctx context.Context, operation string, read responseReader) responseReader {
	done := make(chan struct{})
	var data map[string]any
	var err error
	startRead(ctx, operation, read, func(response map[string]any, failure error) {
		data, err = response, failure
		close(done)
	})
	return func() (map[string]any, error) {
		<-done
		return data, err
	}
}

func (s *Session) balanceReader(ctx context.Context, key, path string, detected responseReader) responseReader {
	if detected != nil {
		return detected
	}
	var query url.Values
	if s.Provider == objects.UpstreamProviderSub2API {
		// Older servers ignore the view and return the full response in the same request.
		query = url.Values{"view": {"balance"}}
	}
	return func() (map[string]any, error) {
		return s.Client.get(ctx, path, key, 0, query, RefreshTimeout)
	}
}

func (s *Session) beginBalance(ctx context.Context, key string, rateDue bool, detected responseReader) func() ([]objects.UpstreamBalance, error) {
	switch s.Provider {
	case objects.UpstreamProviderNewAPI, objects.UpstreamProviderSub2API:
		path := "/v1/usage"
		if s.Provider == objects.UpstreamProviderNewAPI {
			path = "/api/usage/token/"
		}
		read := s.balanceReader(ctx, key, path, detected)
		if rateDue || s.Provider == objects.UpstreamProviderNewAPI {
			read = asyncRead(ctx, "key_balance", read)
		}
		return func() ([]objects.UpstreamBalance, error) {
			data, err := read()
			if err != nil {
				return nil, err
			}
			if s.Provider == objects.UpstreamProviderNewAPI {
				return s.parseNewAPIBalance(data)
			}
			return parseSub2APIBalance(data)
		}
	case objects.UpstreamProviderDeepSeek, objects.UpstreamProviderMoonshot:
		return func() ([]objects.UpstreamBalance, error) { return s.walletBalance(ctx, key) }
	case objects.UpstreamProviderBilling:
		read := s.balanceReader(ctx, key, "/v1/dashboard/billing/subscription", detected)
		return func() ([]objects.UpstreamBalance, error) { return s.billingBalance(ctx, key, read) }
	default:
		code := s.AccountErrorCode
		if code == "" {
			code = "UNSUPPORTED"
		}
		return func() ([]objects.UpstreamBalance, error) { return nil, &QueryError{Code: code} }
	}
}

// 同一轮、同一站点的公开计价单位可共用，认证和分组只在原账号内使用。
func (s *Session) ReuseSiteMetadata(site *Session) {
	if s.Provider == objects.UpstreamProviderNewAPI && site != nil && s.Client == site.Client {
		s.Metadata = site.Metadata
		s.metadataChecked = true
	}
}

func (s *Session) prepareNewAPI(ctx context.Context, key string, balanceDue bool) {
	credentials := s.credentials
	checkAccount := credentials != nil && credentials.AccountToken != "" && s.AccountCheckedAt == nil
	var read responseReader
	if checkAccount {
		read = func() (map[string]any, error) {
			return s.readNewAPIAccount(ctx, credentials.AccountToken, credentials.AccountID, key)
		}
		if !s.metadataChecked {
			read = asyncRead(ctx, "account_balance", read)
		}
	}
	if !s.metadataChecked && (balanceDue || checkAccount) {
		status, err := s.Client.request(ctx, "/api/status", "", 0)
		if err == nil {
			s.Metadata = record(status["data"])
		}
		s.metadataChecked = true
	}
	if checkAccount {
		data, err := read()
		if err == nil {
			s.Account, err = s.parseNewAPIAccount(data, credentials.AccountToken, credentials.AccountID)
		}
		checkedAt := time.Now().UTC()
		s.AccountCheckedAt = &checkedAt
		if err != nil {
			s.AccountErrorCode = ErrorCode(err)
		}
	}
}
