package upstream

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/objects"
)

// 仅首次识别时给优先接口一个短暂的独占窗口。其他兼容接口各自完成余额读取，
// 选择来源时仍按 New API、Sub2API、Billing 的顺序，不让慢探测阻塞已识别来源的后续请求。
func (s *Session) detectAndQuery(parent context.Context, key string, balanceDue bool, query func(context.Context, *Session, responseReader) *objects.UpstreamKeySnapshot) *objects.UpstreamKeySnapshot {
	ctx, cancel := context.WithTimeout(parent, RefreshTimeout)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()

	type candidate struct {
		index    int
		session  *Session
		snapshot *objects.UpstreamKeySnapshot
		err      error
	}
	providers := []objects.UpstreamProvider{objects.UpstreamProviderNewAPI, objects.UpstreamProviderSub2API, objects.UpstreamProviderBilling}
	if s.Client.newAPI != nil {
		providers = providers[:1]
	}
	results := make(chan candidate, len(providers))
	start := func(index int) {
		trial := s.Client.NewSession(providers[index], s.credentials)
		workers.Add(1)
		startRead(ctx, "detect_provider", func() (*objects.UpstreamKeySnapshot, error) {
			read, ok, err := trial.identify(ctx, key, balanceDue)
			if !ok {
				return nil, err
			}
			return query(ctx, trial, read), nil
		}, func(snapshot *objects.UpstreamKeySnapshot, err error) {
			results <- candidate{index, trial, snapshot, err}
			workers.Done()
		})
	}

	const stagger = 250 * time.Millisecond
	timer := time.NewTimer(stagger)
	defer timer.Stop()
	finished := make([]bool, len(providers))
	var best, noAmount, recognized *candidate
	start(0)
	for next, pending := 1, 1; pending > 0; {
		var tick <-chan time.Time
		if next < len(providers) && best == nil {
			tick = timer.C
		}
		select {
		case c := <-results:
			pending--
			finished[c.index] = true
			if c.snapshot == nil {
				s.recordDetectionError(c.err)
			} else {
				success := c.snapshot.BalanceState == objects.UpstreamQuerySuccess
				usable := !balanceDue || c.session.Account != nil || success && slices.ContainsFunc(c.snapshot.Balances, func(b objects.UpstreamBalance) bool {
					return b.Amount != nil || b.Unlimited || b.Limit != nil || b.Used != nil
				})
				// 有金额的来源优先，其次是明确未提供额度的来源，最后才报告识别到的协议错误。
				target := &recognized
				if usable {
					target = &best
				} else if success {
					target = &noAmount
				}
				if *target == nil || c.index < (*target).index {
					*target = &c
				}
			}
			if best != nil {
				// 以当次取得的余额选择来源；识别出协议的失败响应仍用于报告原始错误。
				if slices.Contains(finished[:best.index], false) {
					continue
				}
				*s = *best.session
				return best.snapshot
			}
			if pending > 0 {
				continue
			}
		case <-tick:
		}
		if next < len(providers) && ctx.Err() == nil {
			start(next)
			next++
			pending++
			timer.Reset(stagger)
		}
	}
	if noAmount != nil {
		*s = *noAmount.session
		return noAmount.snapshot
	}
	if recognized != nil {
		*s = *recognized.session
		return recognized.snapshot
	}
	if ctx.Err() == context.DeadlineExceeded {
		s.AccountErrorCode = "TIMEOUT"
	}
	return query(ctx, s, nil)
}

func (s *Session) identify(ctx context.Context, key string, balanceDue bool) (responseReader, bool, error) {
	var path string
	switch s.Provider {
	case objects.UpstreamProviderNewAPI:
		path = "/api/usage/token/"
	case objects.UpstreamProviderSub2API:
		path = "/v1/usage"
	case objects.UpstreamProviderBilling:
		path = "/v1/dashboard/billing/subscription"
	}
	read := s.balanceReader(ctx, key, path, nil)
	var statusErr error
	if s.Provider == objects.UpstreamProviderNewAPI {
		if balanceDue {
			read = asyncRead(ctx, "key_balance", read)
		}
		var status map[string]any
		status, statusErr = s.Client.request(ctx, "/api/status", "", 0)
		s.metadataChecked = true
		s.Metadata = record(status["data"])
		if _, ok := number(s.Metadata["quota_per_unit"]); ok {
			return read, true, nil
		}
	}
	data, err := read()
	if err == nil {
		found := false
		switch s.Provider {
		case objects.UpstreamProviderNewAPI:
			found = isNewAPIUsage(record(data["data"]))
		case objects.UpstreamProviderSub2API:
			_, found = data["isValid"].(bool)
		case objects.UpstreamProviderBilling:
			found = isBilling(data)
		}
		if found {
			return func() (map[string]any, error) { return data, nil }, true, nil
		}
	}
	if err == nil || ErrorCode(err) == "NOT_FOUND" || ErrorCode(err) == "INVALID_RESPONSE" {
		err = statusErr
	}
	return nil, false, err
}

func (s *Session) recordDetectionError(err error) {
	if err == nil {
		return
	}
	if code := ErrorCode(err); code != "NOT_FOUND" && code != "INVALID_RESPONSE" {
		s.AccountErrorCode = code
	}
}
