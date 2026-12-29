// 基于 xxy985 在 Syh1906/axon-hub-plugins 贡献的 Tidegate（Apache-2.0，af065e9）。
// 宿主按已授权的插件配置加载规则，每次请求使用同一份策略。

package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
)

type tgPhase uint8

const (
	tgNormal tgPhase = iota
	tgBypass
	tgProbe
)

type tgVerdict uint8

const (
	tgNeutral tgVerdict = iota
	tgSuccess
	tgFailure
)

// One gate per public model and primary upstream within a process. The epoch fences both pre-trip attempts and
// abandoned probes, so their late completions cannot heal a new outage.
type tgCircuit struct {
	name           string
	threshold      int
	window, pause  time.Duration
	trippedAtCount int
	mu             sync.Mutex
	now            func() time.Time
	epoch          uint64
	recent         []time.Time
	until          time.Time
	probing        bool
}

func (g *tgCircuit) logName() string {
	if g != nil && g.name != "" {
		return g.name
	}
	return "tidegate"
}

func (g *tgCircuit) currentTime() time.Time {
	if g != nil && g.now != nil {
		return g.now()
	}
	return time.Now()
}

type tgTicket struct {
	phase tgPhase
	epoch uint64
	until time.Time
}

func (g *tgCircuit) enter(ctx context.Context) tgTicket {
	g.mu.Lock()
	defer g.mu.Unlock()
	t := tgTicket{epoch: g.epoch, until: g.until}
	if g.until.IsZero() {
		return t
	}
	if g.probing || g.currentTime().Before(g.until) {
		t.phase = tgBypass
		return t
	}
	g.probing = true
	t.phase = tgProbe
	log.Info(ctx, g.logName()+": probe")
	return t
}

// mayEnter is a non-reserving snapshot used while assembling a route. It
// allows an expired primary to remain a lazy fallback, but never reserves a
// second probe before the first candidate has actually failed.
func (g *tgCircuit) mayEnter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.probing && (g.until.IsZero() || !g.currentTime().Before(g.until))
}

func (g *tgCircuit) settle(ctx context.Context, t tgTicket, v tgVerdict, code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t.epoch != g.epoch || t.phase == tgBypass {
		return
	}
	if t.phase == tgProbe {
		if !g.probing {
			return
		}
		g.probing = false
		g.epoch++
		if v == tgNeutral {
			// An interrupted client proved neither health nor failure.
			log.Info(ctx, g.logName()+": probe released")
			return
		}
		if v == tgSuccess {
			g.until = time.Time{}
			g.trippedAtCount = 0

			log.Info(ctx, g.logName()+": recovered")
			return
		}
	} else {
		if v == tgNeutral {
			return
		}
		if v == tgSuccess {
			g.recent = g.recent[:0]
			return
		}
		now := g.currentTime()
		for len(g.recent) > 0 && now.Sub(g.recent[0]) > g.window {
			g.recent = g.recent[1:]
		}
		g.recent = append(g.recent, now)
		if len(g.recent) < g.threshold {
			return
		}
		g.trippedAtCount = len(g.recent)
		g.epoch++
	}
	g.recent = g.recent[:0]
	g.until = g.currentTime().Add(g.pause)

	log.Warn(ctx, g.logName()+": open", log.Int("status", code), log.Bool("failed_probe", t.phase == tgProbe), log.String("until", g.until.UTC().Format(time.RFC3339)))
}

// 接收响应和重试时的回复规则可以先后改写错误。熔断只使用上游结果，
// 规则直接拒绝响应正文时，只有原始状态码，没有原始错误。
func tgUpstreamResult(err error) (int, error) {
	for {
		rule, ok := errors.AsType[*ReplyRuleError](err)
		if !ok {
			return ExtractStatusCodeFromError(err), err
		}
		if rule.Original == nil {
			return rule.UpstreamStatus, rule
		}
		err = rule.Original
	}
}

func tgSkippedDispatch(err error) bool {
	_, err = tgUpstreamResult(err)
	return tgLocalSkip(err)
}

func tgLocalSkip(err error) bool {
	return isLocalAdmissionError(err) || errors.Is(err, errSkipCandidateByCircuitBreaker) || errors.Is(err, errSkipCandidateByHealthGate)
}

// Classify the primary attempt, not the final client status. In particular,
// local cooldown/RPM rejections can also carry a synthetic HTTP 429.
func tgClassify(ctx context.Context, err error) tgVerdict {
	if err == nil {
		return tgSuccess
	}
	code, err := tgUpstreamResult(err)
	if tgLocalSkip(err) || invalidResponsesContinuation(err) ||
		errors.Is(err, context.Canceled) || healthGateClientCanceled(ctx) {
		return tgNeutral
	}
	if code == http.StatusTooManyRequests {
		return tgFailure
	}
	if response, ok := errors.AsType[*llm.ResponseError](err); ok {
		// 宿主用 502 记录未完成的 Responses 请求，达到输出上限或内容过滤不代表上游故障。
		if code == http.StatusBadGateway && response.Detail.Code == "incomplete" && response.Detail.Type == "upstream_response_error" {
			return tgNeutral
		}
		switch response.Detail.Code {
		case "context_length_exceeded", "context_window_exceeded", "invalid_request_error", "input_too_long", "request_too_large", "invalid_argument":
			return tgNeutral
		}
		if response.Detail.Type == "invalid_request_error" {
			return tgNeutral
		}
	}
	if code == http.StatusRequestTimeout || (code >= 500 && code <= 599) {
		return tgFailure
	}
	if code >= 400 {
		return tgNeutral
	}
	if errors.Is(err, httpclient.ErrWebSocketHeartbeatTimeout) || errors.Is(err, pipeline.ErrNonStreamResponseTimeout) || errors.Is(err, pipeline.ErrStreamFirstEventTimeout) ||
		errors.Is(err, pipeline.ErrRequestUploadTimeout) || errors.Is(err, context.DeadlineExceeded) ||
		isRetryableTransportError(err) {
		return tgFailure
	}
	return tgNeutral
}
