package biz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent/apikey"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/clientsession"
	"github.com/looplj/axonhub/internal/pkg/payloadcache"
	"github.com/looplj/axonhub/internal/pkg/requestpayload"
	"github.com/looplj/axonhub/internal/pkg/xjson"
	"github.com/looplj/axonhub/internal/server/scheduler"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const (
	debugPayloadTTL      = 5 * time.Minute
	debugPayloadMaxBytes = 5 << 20
	contextPayloadTTL    = 2 * time.Hour
)

type RequestPayloadConfig struct {
	MaxInflightBodyMiB       int      `conf:"max_inflight_body_mib" yaml:"max_inflight_body_mib" json:"max_inflight_body_mib"`
	AcceptPeerDictionary     bool     `conf:"accept_peer_dictionary" yaml:"accept_peer_dictionary" json:"accept_peer_dictionary"`
	PeerDictionaryEndpoints  []string `conf:"peer_dictionary_endpoints" yaml:"peer_dictionary_endpoints" json:"peer_dictionary_endpoints"`
	CompactionCooldownMode   string   `conf:"compaction_cooldown_mode" yaml:"compaction_cooldown_mode" json:"compaction_cooldown_mode"`
	Directory                string   `conf:"directory" yaml:"directory" json:"directory"`
	CachedImagesOnlyChannels []int    `conf:"cached_images_only_channels" yaml:"cached_images_only_channels" json:"cached_images_only_channels"`
	ResponsesZstdEndpoints   []string `conf:"responses_zstd_endpoints" yaml:"responses_zstd_endpoints" json:"responses_zstd_endpoints"`
	ResponsesHTTP1Endpoints  []string `conf:"responses_http1_endpoints" yaml:"responses_http1_endpoints" json:"responses_http1_endpoints"`
	DisabledZstdEndpoints    []string `conf:"disabled_zstd_endpoints" yaml:"disabled_zstd_endpoints" json:"disabled_zstd_endpoints"`
	DisableZstdAdvertisement bool     `conf:"disable_zstd_advertisement" yaml:"disable_zstd_advertisement" json:"disable_zstd_advertisement"`
	DisableZstdLearning      bool     `conf:"disable_zstd_learning" yaml:"disable_zstd_learning" json:"disable_zstd_learning"`
	FirstContentTrialPercent            int    `conf:"first_content_trial_percent" yaml:"first_content_trial_percent" json:"first_content_trial_percent"`
	FirstContentGainMs                  int    `conf:"first_content_gain_ms" yaml:"first_content_gain_ms" json:"first_content_gain_ms"`
	ResponsesWSLargeHistoryMode         string `conf:"responses_ws_large_history_mode" yaml:"responses_ws_large_history_mode" json:"responses_ws_large_history_mode"`
	ResponsesWSLargeHistoryTrialPercent int    `conf:"responses_ws_large_history_trial_percent" yaml:"responses_ws_large_history_trial_percent" json:"responses_ws_large_history_trial_percent"`
}

// CompactionCooldownMode selects observation or enforcement for duplicate summary attempts.
func (s *RequestPayloadService) CompactionCooldownMode() string {
	if s == nil || s.config.CompactionCooldownMode == "" {
		return "observe"
	}
	return s.config.CompactionCooldownMode
}

// RequestPayloadService separates short debug copies from continuation state.
// Neither store writes large JSON into request rows or into a database backup.
type RequestPayloadService struct {
	BodyBudget          *httpclient.BodyBudget
	ReceiveDictionaries *httpclient.PeerDictionaries
	sendDictionaries    *httpclient.PeerDictionaries
	config              RequestPayloadConfig
	images              imageWorkHistory
	debug               *payloadcache.Cache
	session             *payloadcache.Cache
}

func NewRequestPayloadService(config RequestPayloadConfig) *RequestPayloadService {
	s := &RequestPayloadService{
		BodyBudget: httpclient.NewBodyBudget(int64(config.MaxInflightBodyMiB) << 20),
		config:     config,
		debug: payloadcache.New(payloadcache.Directory(config.Directory, "debug"), payloadcache.Limits{
			TTL: debugPayloadTTL, EntryBytes: debugPayloadMaxBytes, TotalBytes: 256 << 20, Entries: 4096,
		}),
		session: payloadcache.New(payloadcache.Directory(config.Directory, "sessions"), payloadcache.Limits{
			TTL: contextPayloadTTL, EntryBytes: 32 << 20, TotalBytes: 512 << 20, Entries: 2048,
		}),
	}
	if config.AcceptPeerDictionary {
		s.ReceiveDictionaries = new(httpclient.PeerDictionaries)
	}
	if len(config.PeerDictionaryEndpoints) > 0 {
		s.sendDictionaries = new(httpclient.PeerDictionaries)
	}
	return s
}

func (s *RequestPayloadService) PeerRequest(ctx context.Context) *httpclient.PeerRequest {
	if s == nil || s.sendDictionaries == nil {
		return nil
	}
	scope := PeerDictionaryScope(ctx)
	if scope == "" {
		return nil
	}
	// Client-provided session IDs are stable; gateway-generated turn IDs are not.
	return &httpclient.PeerRequest{Scope: scope + "\x00" + clientsession.FromContext(ctx), Endpoints: s.config.PeerDictionaryEndpoints, Dictionaries: s.sendDictionaries}
}

// PeerDictionaryScope identifies the authenticated owner of reusable request
// text. Anonymous callers share a reserved API key and have no dictionary scope.
func PeerDictionaryScope(ctx context.Context) string {
	if key, ok := contexts.GetAPIKey(ctx); ok && key.Type == apikey.TypeNoauth {
		return ""
	}
	scope, _ := shared.GetSessionScope(ctx)
	return scope
}

// ResponsesZstdEndpoints lists exact HTTP endpoints confirmed by the operator.
func (s *RequestPayloadService) ResponsesZstdEndpoints() []string {
	if s == nil {
		return nil
	}
	return s.config.ResponsesZstdEndpoints
}

// ResponsesHTTP1Endpoints lists the verified Responses URLs that should use HTTP/1.1.
func (s *RequestPayloadService) ResponsesHTTP1Endpoints() []string {
	if s == nil {
		return nil
	}
	return s.config.ResponsesHTTP1Endpoints
}

// AdvertiseRequestZstd reports whether this gateway accepts negotiated request coding.
func (s *RequestPayloadService) AdvertiseRequestZstd() bool {
	return s != nil && !s.config.DisableZstdAdvertisement
}

// LearnRequestZstd permits using an upstream's own success response as capability evidence.
func (s *RequestPayloadService) LearnRequestZstd() bool {
	return s != nil && !s.config.DisableZstdLearning
}

// DisabledZstdEndpoints overrides both explicit and learned encoding.
func (s *RequestPayloadService) DisabledZstdEndpoints() []string {
	if s == nil {
		return nil
	}
	return s.config.DisabledZstdEndpoints
}

// FirstContentTrial returns the share of new sessions eligible for a controlled trial.
func (s *RequestPayloadService) FirstContentTrial() (int, time.Duration) {
	if s == nil {
		return 0, time.Second
	}
	gain := time.Duration(s.config.FirstContentGainMs) * time.Millisecond
	if gain <= 0 {
		gain = time.Second
	}
	return s.config.FirstContentTrialPercent, gain
}

// ResponsesWSLargeHistory returns the configured >16 MiB HTTP-to-WS prefix mode
// ("off", "shadow", or "trial") and the stable session rollout percentage.
func (s *RequestPayloadService) ResponsesWSLargeHistory() (string, int) {
	if s == nil || s.config.ResponsesWSLargeHistoryMode == "" {
		return "off", 0
	}
	return s.config.ResponsesWSLargeHistoryMode, s.config.ResponsesWSLargeHistoryTrialPercent
}

type requestPayloadReference struct {
	Version   int                            `json:"version"`
	State     string                         `json:"state"`
	Key       string                         `json:"key,omitempty"`
	Size      int                            `json:"size,omitempty"`
	ExpiresAt time.Time                      `json:"expiresAt,omitzero"`
	Images    *requestImageSummary           `json:"images,omitempty"`
	Content   *requestpayload.ContentSummary `json:"content,omitempty"`
}

type requestPayloadMarker struct {
	Payload requestPayloadReference `json:"_axon_payload"`
}

func payloadMarker(ref requestPayloadReference) objects.JSONRawMessage {
	ref.Version = 1
	data, _ := json.Marshal(requestPayloadMarker{Payload: ref})
	return data
}

func parsePayloadMarker(body []byte) (requestPayloadReference, bool) {
	if len(body) > 1024 {
		return requestPayloadReference{}, false
	}
	var marker requestPayloadMarker
	if json.Unmarshal(body, &marker) != nil || marker.Payload.Version != 1 {
		return requestPayloadReference{}, false
	}
	return marker.Payload, true
}

func (s *RequestPayloadService) saveDebug(ctx context.Context, body []byte) objects.JSONRawMessage {
	ref := requestPayloadReference{State: "cached", Size: len(body)}
	if len(body) > debugPayloadMaxBytes {
		ref.State = "too_large"
		return payloadMarker(ref)
	}
	if !json.Valid(body) {
		ref.State = "invalid"
		return payloadMarker(ref)
	}
	ref.Key = payloadcache.Digest(body)
	expiresAt, err := s.debug.Put(ref.Key, body)
	if err != nil {
		log.Warn(ctx, "Debug payload was not retained", log.Cause(err))
		ref.State, ref.Key = "unavailable", ""
	} else {
		ref.ExpiresAt = expiresAt
	}
	return payloadMarker(ref)
}

func (s *RequestPayloadService) loadDebug(ctx context.Context, body []byte) (objects.JSONRawMessage, bool) {
	ref, ok := parsePayloadMarker(body)
	if !ok {
		return nil, false
	}
	if ref.State == "cached" {
		if !time.Now().Before(ref.ExpiresAt) {
			ref.State = "expired"
		} else {
			data, err := s.debug.Get(ref.Key)
			if err == nil {
				return data, true
			}
			ref.State = "evicted"
			if !errors.Is(err, payloadcache.ErrMissing) {
				log.Warn(ctx, "Unable to read debug payload", log.Cause(err))
				ref.State = "unavailable"
			}
		}
	}
	// Internal file keys are never exposed to clients.
	ref.Key = ""
	return payloadMarker(ref), true
}

func (s *RequestService) debugResponsePayload(ctx context.Context, body any) objects.JSONRawMessage {
	policy, err := s.SystemService.StoragePolicy(ctx)
	if err != nil {
		log.Warn(ctx, "Unable to read response storage policy", log.Cause(err))
		return payloadMarker(requestPayloadReference{State: "unavailable"})
	}
	if !policy.StoreResponseBody {
		return payloadMarker(requestPayloadReference{State: "disabled"})
	}
	data, err := xjson.Marshal(body)
	if err != nil {
		log.Warn(ctx, "Unable to serialize response debug payload", log.Cause(err))
		return payloadMarker(requestPayloadReference{State: "invalid"})
	}
	return s.PayloadService.saveDebug(ctx, data)
}

func (s *RequestService) debugStreamPayload(ctx context.Context, chunks []*httpclient.StreamEvent) []objects.JSONRawMessage {
	if len(chunks) == 0 {
		return nil
	}
	enabled, err := s.SystemService.StoreChunks(ctx)
	if err != nil || !enabled {
		return nil
	}
	var stored []objects.JSONRawMessage
	size := 2
	for _, chunk := range chunks {
		if shouldSkipStoredStreamChunk(chunk) {
			continue
		}
		data, err := marshalStreamEventForStorage(chunk)
		if err != nil {
			return []objects.JSONRawMessage{payloadMarker(requestPayloadReference{State: "invalid"})}
		}
		size += len(data) + 1
		if size > debugPayloadMaxBytes {
			return []objects.JSONRawMessage{payloadMarker(requestPayloadReference{State: "too_large", Size: size})}
		}
		stored = append(stored, data)
	}
	if len(stored) == 0 {
		return nil
	}
	data, _ := json.Marshal(stored)
	return []objects.JSONRawMessage{s.PayloadService.saveDebug(ctx, data)}
}

func (s *RequestService) loadDebugStreamPayload(ctx context.Context, chunks []objects.JSONRawMessage) ([]objects.JSONRawMessage, bool) {
	if len(chunks) != 1 {
		return nil, false
	}
	body, managed := s.PayloadService.loadDebug(ctx, chunks[0])
	if !managed {
		return nil, false
	}
	if _, missing := parsePayloadMarker(body); missing {
		return []objects.JSONRawMessage{body}, true
	}
	var result []objects.JSONRawMessage
	if json.Unmarshal(body, &result) != nil {
		return nil, true
	}
	return result, true
}

func (s *RequestPayloadService) RegisterScheduledTasks(ctx context.Context, sched *scheduler.Scheduler) error {
	return sched.Register(ctx, scheduler.TaskSpec{
		Name: "request-payload-expiry", Description: "清理过期的请求调试正文和续聊缓存", CronExpr: "*/1 * * * *", Timezone: "UTC",
		PerInstance: true,
	}, func(ctx context.Context) {
		if err := errors.Join(s.debug.Sweep(), s.session.Sweep()); err != nil {
			log.Warn(ctx, "Unable to expire request payloads", log.Cause(err))
		}
	})
}

func responsesContextKey(ctx context.Context, responseID string) (string, bool) {
	apiKey, ok := contexts.GetAPIKey(ctx)
	if !ok || apiKey == nil || responseID == "" {
		return "", false
	}
	projectID, _ := contexts.GetProjectID(ctx)
	return payloadcache.Digest([]byte(fmt.Sprintf("%d:%d:%s", projectID, apiKey.ID, responseID))), true
}

// SaveResponsesContext stores only the input/output needed for continuation.
// Turning either body switch off also disables disk continuation copies; the
// existing bounded in-memory session cache remains independent of debug data.
func (s *RequestService) SaveResponsesContext(ctx context.Context, requestBody, responseBody []byte) {
	policy, err := s.SystemService.StoragePolicy(ctx)
	if err != nil || !policy.StoreRequestBody || !policy.StoreResponseBody {
		return
	}
	var input struct {
		Input              json.RawMessage `json:"input"`
		PreviousResponseID string          `json:"previous_response_id,omitempty"`
	}
	var output struct {
		ID                string          `json:"id"`
		Status            string          `json:"status"`
		Output            json.RawMessage `json:"output"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details,omitempty"`
	}
	if json.Unmarshal(requestBody, &input) != nil || json.Unmarshal(responseBody, &output) != nil {
		return
	}
	// 网关中断保留已完成的输出项；普通失败和上游意外截断仍不能作为完整续聊。
	interrupted := output.Status == "incomplete" && output.IncompleteDetails != nil && output.IncompleteDetails.Reason == "interrupted"
	if output.Status != "completed" && !interrupted {
		return
	}
	key, ok := responsesContextKey(ctx, output.ID)
	if !ok {
		return
	}
	data, err := responses.MarshalWireJSON(struct {
		Request  any `json:"request"`
		Response any `json:"response"`
	}{input, output})
	if err != nil {
		return
	}
	if _, err := s.PayloadService.session.Put(key, data); err != nil {
		log.Warn(ctx, "Responses continuation was not retained on disk", log.Cause(err))
	}
}

func (s *RequestService) loadResponsesContext(ctx context.Context, responseID string) ([]byte, []byte, bool) {
	key, ok := responsesContextKey(ctx, responseID)
	if !ok {
		return nil, nil, false
	}
	data, err := s.PayloadService.session.Get(key)
	if err != nil {
		if !errors.Is(err, payloadcache.ErrMissing) {
			log.Warn(ctx, "Unable to load Responses continuation", log.Cause(err))
		}
		return nil, nil, false
	}
	var stored struct {
		Request  json.RawMessage `json:"request"`
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(data, &stored) != nil {
		return nil, nil, false
	}
	return stored.Request, stored.Response, true
}
