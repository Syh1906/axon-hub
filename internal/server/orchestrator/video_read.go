package orchestrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/biz/upstream"
	"github.com/looplj/axonhub/internal/server/videoread"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/pipeline"
	"github.com/looplj/axonhub/llm/transformer"
	"github.com/looplj/axonhub/llm/transformer/openai/codex"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
	"github.com/looplj/axonhub/llm/transformer/shared"
)

const directCodexURL = "https://chatgpt.com/backend-api/codex/responses"

func VideoReadEnabled(ch *ent.Channel, policy *biz.SystemChannelSettings) bool {
	if policy.CodexVideoReadSuspended || !(&biz.Channel{Channel: ch}).CodexVideoReadEligible() {
		return false
	}
	if ch.Settings != nil {
		if v := ch.Settings.TransformOptions.CodexVideoRead; v != nil {
			return *v
		}
	}
	return policy.CodexVideoRead
}

// 在负载均衡按重试次数截断候选之前排除无法读取视频的渠道。
type videoChannelSelector struct {
	CandidateSelector
	policy *biz.SystemChannelSettings
}

func (s *videoChannelSelector) Select(ctx context.Context, req *llm.Request) ([]*ChannelModelsCandidate, error) {
	candidates, err := s.CandidateSelector.Select(ctx, req)
	if err != nil {
		return nil, err
	}
	candidates = slices.DeleteFunc(slices.Clone(candidates), func(c *ChannelModelsCandidate) bool {
		return !VideoReadEnabled(c.Channel.Channel, s.policy)
	})
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: local video requires an enabled direct Codex OAuth channel", transformer.ErrInvalidRequest)
	}
	return candidates, nil
}

type videoRequest struct {
	turn        videoread.Turn
	data, final []byte
	release     func()
	remote      *videoread.Remote
	channelID   int
	identity    string
	system      *biz.SystemService
}

func (v *videoRequest) close(ctx context.Context) {
	defer v.release()
	if v.remote != nil {
		if err := v.remote.Close(ctx); err != nil {
			log.Warn(ctx, "close video read session", log.Cause(err))
		}
	}
}

func (p *ChatCompletionOrchestrator) startVideo(ctx context.Context, state *PersistenceState, req *llm.Request) (*videoRequest, error) {
	if state.RawRequest == nil || state.RawRequest.Path != "/v1/responses" || req.APIFormat != llm.APIFormatOpenAIResponse || shared.IsResponsesWebSocket(ctx) || req.RequestType != llm.RequestTypeChat || p.VideoFiles == nil || len(req.ResponsesMedia.Files) != 1 || state.APIKey == nil {
		return nil, fmt.Errorf("%w: local video requires one file and non-streaming POST /v1/responses", transformer.ErrInvalidRequest)
	}
	id := req.ResponsesMedia.Files[0]
	if err := videoread.Validate(state.RawRequest.Body, id); err != nil {
		return nil, fmt.Errorf("%w: %w", transformer.ErrInvalidRequest, err)
	}
	key := state.APIKey
	data, release, err := p.VideoFiles.Acquire(videoread.Owner{Project: key.ProjectID, User: key.UserID, Key: key.ID}, id)
	if err != nil {
		if errors.Is(err, videoread.ErrMissing) {
			return nil, &llm.ResponseError{StatusCode: 404, Detail: llm.ErrorDetail{Message: "file not found", Type: "file_error"}}
		}
		return nil, &llm.ResponseError{StatusCode: 503, Detail: llm.ErrorDetail{Message: "video processing busy", Type: "file_error"}}
	}
	return &videoRequest{system: p.SystemService, turn: videoread.Turn{LocalID: id, PublicModel: gjson.GetBytes(state.RawRequest.Body, "model").Str}, data: data, release: release}, nil
}

func prepareVideoRound(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("video-read-round", func(ctx context.Context, r *httpclient.Request) (*httpclient.Request, error) {
		v := p.state.video
		if v == nil {
			if p.media.LocalVideo {
				return nil, fmt.Errorf("%w: local video requires a new HTTP request", transformer.ErrInvalidRequest)
			}
			if p.media.Feature() == "" && isResponsesFormat(llm.APIFormat(r.APIFormat)) {
				if (p.state.PluginHooks.Attempt != nil || len(p.GetCurrentChannel().GetBodyOverrideOperations()) > 0) && !responses.MatchesMedia(r.Body, p.media) {
					return nil, fmt.Errorf("%w: media cannot be introduced by request overrides", transformer.ErrInvalidRequest)
				}
			}
			if p.media.Feature() != "" {
				if err := p.validateNativeMedia(r); err != nil {
					return nil, err
				}
			}
			return r, nil
		}
		ch := p.GetCurrentChannel()
		if _, ok := p.wrapped.(*codex.OutboundTransformer); !ok || r.APIFormat != string(llm.APIFormatOpenAIResponse) || ch.ResponsesTransportMode() == objects.ResponsesTransportWSOnly || r.URL != directCodexURL || r.Headers.Get("Authorization") == "" || ch.HTTPClient == nil || p.state.Proxy != nil {
			return nil, fmt.Errorf("%w: video_read requires direct Codex OAuth", transformer.ErrInvalidRequest)
		}
		identity := responses.WebSocketCredentialIdentity(r) + "|" + r.Headers.Get("Chatgpt-Account-Id")
		if v.channelID == 0 {
			v.channelID = ch.ID
			v.identity = identity
			v.turn.Model = p.GetCurrentModelID()
		}
		if v.channelID != ch.ID || v.identity != identity || v.turn.Model != p.GetCurrentModelID() {
			return nil, errors.New("video upstream identity changed")
		}
		body, err := v.turn.Request(r.Body)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", transformer.ErrInvalidRequest, err)
		}
		if p.state.PromptProtecter != nil {
			parsed, err := responses.NewInboundTransformer().TransformRequest(ctx, &httpclient.Request{Body: body})
			if err != nil {
				return nil, err
			}
			before := promptProtectionTexts(parsed)
			protected, rules, err := protectPromptRequest(ctx, p.state.PromptProtecter, parsed)
			if err != nil || len(rules) > 0 || protected != nil && !slices.Equal(before, promptProtectionTexts(protected)) {
				return nil, fmt.Errorf("%w: %s", transformer.ErrInvalidRequest, promptProtectionRejectedMessage)
			}
		}
		r.Body, r.JSONBody = body, body
		r.Headers.Del("Content-Length")
		return r, nil
	})
}

// 连接失效后，最终请求从增量变为完整历史。先检查本轮输入，再按恢复的全部媒体重新验权。
func (p *PersistentOutboundTransformer) restoreMedia(delta, body []byte, snapshot *shared.ResponsesSnapshot) error {
	if p.media.Feature() == "" && !bytes.Contains(body, []byte(`"input_audio"`)) && !bytes.Contains(body, []byte(`"input_video_reference"`)) {
		return nil
	}
	if !responses.MatchesMedia(delta, p.media) {
		return fmt.Errorf("%w: media changed before recovery", transformer.ErrInvalidRequest)
	}
	restored, err := responses.RestoredRequest(body, snapshot.ItemCount())
	if err != nil {
		return err
	}
	p.media = restored.ResponsesMedia
	return nil
}

func (c *responsesContinuation) mediaOriginError() error {
	if c.capture.restoredBytes > 0 {
		// The pipeline normalizes recovery errors before any execution exists.
		// The capture belongs to this attempt and is replaced on retry.
		c.capture.reason = "rejected"
	}
	return shared.ResponsesRecoveryError()
}

func (p *PersistentOutboundTransformer) validateNativeMedia(r *httpclient.Request) error {
	if llm.CodexModelFamily(gjson.GetBytes(r.Body, "model").Str) != "gpt-6.3-astra" {
		return fmt.Errorf("%w: unsupported model for %s", transformer.ErrInvalidRequest, p.media.Feature())
	}
	ch := p.GetCurrentChannel()
	c := p.state.ResponsesContinuation
	if c != nil && (c.previous != "" || c.owner != nil) {
		if c.owner == nil {
			return shared.ResponsesRecoveryError()
		}
		if c.owner.Origin.ChannelID != ch.ID || c.owner.Origin.Model != p.GetCurrentModelID() || c.owner.Origin.Auth != "" && c.owner.Origin.Auth != responses.ContinuationAuthIdentity(r) {
			return c.mediaOriginError()
		}
	}
	if p.media.LocalVideo {
		return shared.ResponsesRecoveryError()
	}
	if c != nil && c.previous != "" && gjson.GetBytes(r.Body, "previous_response_id").Exists() && p.media.VideoExecution == "client" {
		if c.owner.Snapshot == nil {
			return shared.ResponsesRecoveryError()
		}
		if err := responses.ValidateVideoDelta(c.owner.Snapshot.Output, r.Body); err != nil {
			return fmt.Errorf("%w: %w", transformer.ErrInvalidRequest, err)
		}
	}
	if c != nil && c.owner != nil {
		req := &llm.Request{Model: p.GetCurrentModelID(), APIFormat: llm.APIFormatOpenAIResponse, ResponsesMedia: p.media}
		if channelProtocolRejection(ch, req, llm.APIFormat(r.APIFormat)) != "" || c.owner.Origin.Endpoint != "" && biz.ResponsesUpstreamRef(c.owner.Origin.Endpoint, r.Headers) != biz.ResponsesUpstreamRef(r.URL, r.Headers) {
			return c.mediaOriginError()
		}
	}
	if !responses.MatchesMedia(r.Body, p.media) {
		return fmt.Errorf("%w: media inputs or execution mode changed before dispatch", transformer.ErrInvalidRequest)
	}
	if len(p.media.Files) == 0 {
		return nil
	}
	ref := biz.ResponsesUpstreamRef(r.URL, r.Headers)
	var keyRef string
	if ch.Credentials.IsOAuth() {
		if r.Headers.Get("Chatgpt-Account-Id") == "" {
			ref = ""
		}
	} else if r.Auth != nil && r.Auth.Type == httpclient.AuthTypeBearer && r.Auth.APIKey != "" && r.Headers.Get("Authorization") == "" && r.Headers.Get("X-Api-Key") == "" {
		keyRef = upstream.KeyRef(r.Auth.APIKey)
	} else {
		ref = ""
	}
	key := p.state.APIKey
	for _, id := range p.media.Files {
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
		if key == nil || ref == "" || !slices.ContainsFunc(p.state.fileGrants, func(g videoread.Grant) bool {
			return g.Project == key.ProjectID && g.User == key.UserID && g.Key == key.ID && g.Channel == ch.ID && g.KeyRef == keyRef && g.Upstream == ref && g.Digest == digest
		}) {
			return &llm.ResponseError{StatusCode: 404, Detail: llm.ErrorDetail{Message: "file not found", Type: "file_error"}, Cause: transformer.ErrInvalidRequest}
		}
	}
	return nil
}

func (p *PersistentOutboundTransformer) activeVideoChannel(ctx context.Context) (*biz.Channel, error) {
	v := p.state.video
	policy, err := v.system.ChannelSetting(ctx)
	if err != nil {
		return nil, err
	}
	active := p.state.ChannelService.GetEnabledChannel(v.channelID)
	if active == nil || !VideoReadEnabled(active.Channel, policy) || !active.UpdatedAt.Equal(p.GetCurrentChannel().UpdatedAt) {
		return nil, errors.New("video reading disabled or channel changed")
	}
	return active, nil
}

// 首轮推理期间管理员可能已停用视频。每次发起新的抽帧调用前重新检查。
func (p *PersistentOutboundTransformer) Frames(ctx context.Context, seg videoread.Segment, remaining int) ([]string, error) {
	if _, err := p.activeVideoChannel(ctx); err != nil {
		return nil, err
	}
	// 本轮用量已写入，抽下一段前复查次数、token 和费用配额。
	if _, err := p.quotaCheck.OnInboundLlmRequest(ctx, p.state.LlmRequest); err != nil {
		return nil, err
	}
	return p.state.video.remote.Frames(ctx, seg, remaining)
}

// 上传在执行记录、并发、预算及频率准入之后。后续轮次复用同一远端文件。
func uploadVideoOnce(p *PersistentOutboundTransformer) pipeline.Middleware {
	return pipeline.OnRawRequest("video-read-upload", func(ctx context.Context, r *httpclient.Request) (*httpclient.Request, error) {
		v := p.state.video
		if v == nil {
			return r, nil
		}
		active, err := p.activeVideoChannel(ctx)
		if err != nil {
			return nil, err
		}
		if r.URL != directCodexURL {
			return nil, errors.New("video upload requires direct Codex OAuth")
		}
		if v.remote == nil {
			v.remote = videoread.NewRemote(active.HTTPClient.GetNativeClient(), r.Headers)
			if err := v.remote.Upload(ctx, v.data, v.turn.Model); err != nil {
				return nil, fmt.Errorf("upload video: %w", err)
			}
		}
		return r, nil
	})
}

func (p *PersistentOutboundTransformer) nextVideoRound(ctx context.Context, raw *httpclient.Response, reply *llm.Response) (bool, error) {
	state := p.state
	v := state.video
	if state.ResponseTerminalError != nil {
		return false, state.ResponseTerminalError
	}
	if reply.Usage == nil {
		return false, errors.New("video round has no usage")
	}
	if state.BudgetAttempt != nil {
		state.BudgetAttempt.Stop()
		state.BudgetAttempt = nil
	}
	// 本轮已经落账。抽帧失败不能把已完成的模型执行标记为未执行。
	exec := state.RequestExec
	state.RequestExec = nil
	body, err := v.turn.Next(ctx, raw.Body, p, reply.Usage)
	if err != nil {
		return false, err
	}
	if body == nil {
		state.RawProviderResponse = nil
		state.PassThroughApplied = false
		return true, nil
	}
	state.RequestExec = exec
	v.final = body
	reply.Usage = v.turn.Usage()
	return false, nil
}
