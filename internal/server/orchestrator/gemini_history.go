package orchestrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/pkg/clientsession"
	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/httpclient"
)

type geminiHistoryKey struct {
	project, caller int
	model           string
	input, reply    [sha256.Size]byte
}

const (
	geminiHistoryMaxBody  = 8 << 20
	geminiHistoryCapacity = 4096
	geminiHistoryTTL      = 30 * time.Minute
)

type geminiHistoryEntry struct {
	channel int
	expires time.Time
}

type geminiHistory struct {
	mu      sync.Mutex
	replies *simplelru.LRU[geminiHistoryKey, geminiHistoryEntry]
}

type geminiTurn struct {
	store           *geminiHistory
	key             geminiHistoryKey
	previousChannel int
}

type geminiTurnKey struct{}

func geminiTurnFrom(ctx context.Context) *geminiTurn {
	turn, _ := ctx.Value(geminiTurnKey{}).(*geminiTurn)
	return turn
}

func (h *geminiHistory) begin(ctx context.Context, req *httpclient.Request) *geminiTurn {
	if contexts.StreamFormat(ctx) != llm.APIFormatGeminiContents || req == nil || len(req.Body) > geminiHistoryMaxBody {
		return nil
	}
	thread, trace := contexts.RoutingSessionIDs(ctx)
	caller, ok := contexts.GetAPIKey(ctx)
	project, scoped := contexts.GetProjectID(ctx)
	if thread != 0 || trace != 0 || clientsession.FromContext(ctx) != "" || !ok || caller.ID == 0 || !scoped || project == 0 {
		return nil
	}
	_, path, ok := strings.Cut(req.Path, "/models/")
	model, action, _ := strings.Cut(path, ":")
	if !ok || model == "" || (action != "generateContent" && action != "streamGenerateContent") {
		return nil
	}
	// 历史输入按原始字节匹配，客户端重新序列化的上一轮回复单独比较。
	envelope := make(map[string]any)
	var list gjson.Result
	gjson.ParseBytes(req.Body).ForEach(func(k, v gjson.Result) bool {
		switch {
		case k.Str == "contents":
			list = v
		case k.Str == "generationConfig" && v.IsObject():
			if config := geminiHistoryGenerationConfig(v); len(config) > 0 {
				envelope[k.Str] = config
			}
		default:
			envelope[k.Str] = json.RawMessage(req.Body[v.Index : v.Index+len(v.Raw)])
		}
		return true
	})
	if !list.IsArray() || envelope["cachedContent"] != nil || envelope["cached_content"] != nil {
		return nil
	}
	settings, err := json.Marshal(envelope)
	if err != nil {
		return nil
	}
	hash := sha256.New()
	hash.Write(settings)
	key := geminiHistoryKey{project: project, caller: caller.ID, model: model}
	var prior, previous, last gjson.Result
	list.ForEach(func(_, message gjson.Result) bool {
		prior, previous, last = previous, last, message
		return true
	})
	if !last.IsObject() || (last.Get("role").Exists() && last.Get("role").Str != "user") {
		return nil
	}
	turn := &geminiTurn{store: h, key: key}
	offset := list.Index
	if prior.Exists() && previous.Get("role").Str == "model" {
		end := prior.Index + len(prior.Raw)
		hash.Write(req.Body[offset:end])
		hash.Sum(key.input[:0])
		offset = end
		if digest, valid := geminiReplyDigest(req.Body[previous.Index : previous.Index+len(previous.Raw)]); valid {
			key.reply = digest
			h.mu.Lock()
			if h.replies != nil {
				if entry, found := h.replies.Get(key); found && time.Now().Before(entry.expires) {
					turn.previousChannel = entry.channel
				}
			}
			h.mu.Unlock()
		}
	}
	hash.Write(req.Body[offset : last.Index+len(last.Raw)])
	hash.Sum(turn.key.input[:0])
	return turn
}

// 客户端可能逐轮调整输出上限。只在匹配历史时忽略它，转发时仍使用原请求。
func geminiHistoryGenerationConfig(config gjson.Result) map[string]json.RawMessage {
	fields := make(map[string]json.RawMessage)
	config.ForEach(func(k, v gjson.Result) bool {
		if k.Str != "maxOutputTokens" {
			fields[k.Str] = json.RawMessage(v.Raw)
		}
		return true
	})
	return fields
}

func geminiReplyDigest(content []byte) ([sha256.Size]byte, bool) {
	var message map[string]any
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	if decoder.Decode(&message) != nil || message == nil {
		return [sha256.Size]byte{}, false
	}
	parts, ok := message["parts"].([]any)
	if !ok || len(parts) == 0 {
		return [sha256.Size]byte{}, false
	}
	if message["role"] == nil {
		message["role"] = "model"
	}
	if message["role"] != "model" {
		return [sha256.Size]byte{}, false
	}
	wire, err := json.Marshal(message)
	return sha256.Sum256(wire), err == nil
}

func (t *geminiTurn) remember(channel int, response []byte) {
	if channel == 0 || len(response) > geminiHistoryMaxBody {
		return
	}
	candidates := gjson.GetBytes(response, "candidates").Array()
	if len(candidates) != 1 || candidates[0].Get("finishReason").Str == "" {
		return
	}
	reply, valid := geminiReplyDigest([]byte(candidates[0].Get("content").Raw))
	if !valid {
		return
	}
	key := t.key
	key.reply = reply
	h := t.store
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.replies == nil {
		h.replies, _ = simplelru.NewLRU[geminiHistoryKey, geminiHistoryEntry](geminiHistoryCapacity, nil)
	}
	now := time.Now()
	if old, found := h.replies.Peek(key); found && now.Before(old.expires) {
		// Two completed requests produced exactly the same transcript.
		channel = 0
	}
	h.replies.Add(key, geminiHistoryEntry{channel: channel, expires: now.Add(geminiHistoryTTL)})
}
