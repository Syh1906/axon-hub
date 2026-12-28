package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

// 中断在网关结束当前调用；上游只支持 HTTP 时也不需要转发 WS 控制消息。
// 默认等正在输出的项目完成，避免将半个工具调用作为下一轮的历史。
type responsesWebSocketResponse struct {
	mu         sync.Mutex
	dispatcher *responsesWebSocketDispatcher
	lane       *responsesWebSocketLane
	streamID   string
	cancel     context.CancelFunc
	id         string
	response   json.RawMessage
	output     map[int]json.RawMessage
	outputSize int
	open       map[int]bool
	sequence   int
	requested  bool
	discard    bool
	codexMode  bool
	terminal   bool
}

func (d *responsesWebSocketDispatcher) handleInterrupt(message []byte) error {
	var interrupt struct {
		ResponseID          string `json:"response_id"`
		Mode                string `json:"mode"`
		DiscardPartialItems bool   `json:"discard_partial_items"`
	}
	if json.Unmarshal(message, &interrupt) != nil || interrupt.ResponseID == "" {
		return writeResponsesWebSocketError(d.writer, invalidResponsesWebSocketRequest("response.interrupt requires a response_id; optional mode must be a string and discard_partial_items must be a boolean", "response_id"), "")
	}
	if interrupt.Mode != "" && interrupt.Mode != "discard_partial_items" {
		return writeResponsesWebSocketError(d.writer, invalidResponsesWebSocketRequest("unsupported response.interrupt mode", "mode"), "")
	}
	d.responsesMu.Lock()
	response := d.responses[interrupt.ResponseID]
	d.responsesMu.Unlock()
	if response == nil {
		return writeResponsesWebSocketError(d.writer, responsesWebSocketRequestError("The response is not available on this WebSocket connection", "response_id", "response_not_found"), "")
	}

	response.mu.Lock()
	defer response.mu.Unlock()
	// 先确认再唤醒流，保证合成的结束事件不会抢在确认之前发送。
	err := writeResponsesWebSocketJSON(d.writer, responsesWebSocketEvent(response.streamID, gin.H{
		"type":            "response.interrupt.accepted",
		"response_id":     interrupt.ResponseID,
		"sequence_number": response.sequence,
	}))
	response.sequence++
	if err != nil || response.terminal {
		// 完成与中断交错时仍确认，不重放已经完成的请求。
		return err
	}
	response.requested = true
	response.codexMode = response.codexMode || interrupt.Mode == "discard_partial_items"
	response.discard = response.discard || response.codexMode || interrupt.DiscardPartialItems
	if response.canInterrupt() {
		response.cancel()
	}
	return nil
}

func (r *responsesWebSocketResponse) canInterrupt() bool {
	return r.requested && !r.terminal && (r.discard || len(r.open) == 0)
}

func (r *responsesWebSocketResponse) write(ctx context.Context, writer *responsesWebSocketWriter, source *httpclient.StreamEvent) (bool, error) {
	var event map[string]json.RawMessage
	if err := json.Unmarshal(source.Data, &event); err != nil {
		return false, err
	}
	if event == nil {
		return false, errors.New("invalid Responses WebSocket event")
	}
	kind := responseWebSocketStringField(event, "type")
	// Policy lookup may consult the database. Do it outside the interrupt lock.
	var errorStatus int
	if kind == "error" {
		// Inspect the values we will actually serialize. The map keeps the
		// last duplicate key, while a lookup on the original wire sees the first.
		detail := gjson.ParseBytes(event["error"])
		ambiguous := responses.AmbiguousContinuationError(source.Data)
		errorStatus = responses.ErrorStatus(0, source.Data, detail)
		if ambiguous || responseWebSocketStringField(event, "code") == "previous_response_not_found" || detail.Get("code").Str == "previous_response_not_found" {
			if ambiguous {
				errorStatus = 502
				event["status"] = json.RawMessage("502")
				delete(event, "status_code")
			} else if errorStatus == 0 {
				errorStatus = 400
			}
			replacement, err := r.maskedContinuationError(ctx, 0)
			if err != nil {
				return false, err
			}
			if replacement != nil {
				event = map[string]json.RawMessage{"error": replacement, "type": json.RawMessage(`"error"`)}
				event["status"], _ = json.Marshal(errorStatus)
			}
			// An HTTP event cannot certify non-execution of a WS delta. Carry
			// only an anonymous barrier, never private response or usage data.
			if replacement == nil && detail.IsObject() && (detail.Get("response").Exists() || detail.Get("usage").Exists()) {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(event["error"], &fields); err != nil {
					return false, err
				}
				delete(fields, "response")
				delete(fields, "usage")
				event["error"], err = responses.MarshalWireJSON(fields)
				if err != nil {
					return false, err
				}
			}
			delete(event, "usage")
			event["response"] = json.RawMessage("null")
		}
	} else if kind == "response.failed" || (kind == "response.completed" || kind == "response.done") && gjson.GetBytes(event["response"], "status").Str == "failed" {
		detail := gjson.GetBytes(event["response"], "error")
		ambiguous := responses.AmbiguousContinuationError(source.Data)
		if ambiguous || detail.Get("code").Str == "previous_response_not_found" {
			status := responses.ErrorStatus(0, source.Data, detail)
			if ambiguous {
				status = 502
			}
			replacement, err := r.maskedContinuationError(ctx, status)
			if err != nil {
				return false, err
			}
			if replacement != nil {
				// Rebuild the object so no second error survives a single-path
				// replacement. Preserve the provider's ID, usage and output.
				response := make(map[string]json.RawMessage)
				if raw := event["response"]; len(raw) != 0 && raw[0] == '{' {
					if err := json.Unmarshal(raw, &response); err != nil {
						return false, err
					}
				}
				response["error"] = replacement
				event["response"], err = responses.MarshalWireJSON(response)
				if err != nil {
					return false, err
				}
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.canInterrupt() {
		// Deliver 已经通过取消检查也可能尚未写入，不能把跳过的终态确认为已交付。
		return false, context.Canceled
	}
	var index int
	if raw := event["output_index"]; raw != nil {
		_ = json.Unmarshal(raw, &index)
	}
	switch kind {
	case "response.output_item.added":
		if r.open == nil {
			r.open = make(map[int]bool)
		}
		r.open[index] = true
	case "response.output_item.done":
		delete(r.open, index)
		r.recordOutput(index, event["item"])
	case "response.cancelled", "response.canceled":
		// Codex has no standalone cancellation event. Keep the provider's
		// status and details, changing only the downstream envelope.
		event["type"] = json.RawMessage(`"response.failed"`)
		r.terminal = true
	case "response.completed", "response.done", "response.failed", "response.incomplete":
		r.terminal = true
	case "error":
		r.terminal = true
		r.lane.rejectContinuation(errorStatus)
	}
	completed := false
	if raw := event["response"]; raw != nil || kind == "response.completed" || kind == "response.done" {
		var header struct {
			ID     string  `json:"id"`
			Status *string `json:"status"`
		}
		valid := json.Unmarshal(raw, &header) == nil
		if kind == "response.completed" || kind == "response.done" {
			// Codex interprets the envelope type, not the nested status. A
			// delivered explicit completion need not repeat response.created's
			// ID, but a statusless event or a done alias needs its own ID.
			success := header.Status != nil && *header.Status == "completed"
			completed = valid && (source.Type == "" || source.Type == kind) &&
				(success && kind == "response.completed" || header.ID != "" && (success || header.Status == nil))
			switch {
			case completed:
				event["type"] = json.RawMessage(`"response.completed"`)
				if header.ID == "" && r.id != "" {
					// Codex requires the ID again on completion. Never patch the
					// original provider event used for history certification.
					patched, err := sjson.SetBytes(raw, "id", r.id)
					if err != nil {
						return false, err
					}
					event["response"] = patched
				}
			case header.Status != nil && *header.Status == "incomplete":
				event["type"] = json.RawMessage(`"response.incomplete"`)
			default:
				event["type"] = json.RawMessage(`"response.failed"`)
			}
		}
		if valid && header.ID != "" {
			r.id = header.ID
			if completed {
				r.lane.publishing.Store(&header.ID)
			}
			if !r.terminal {
				// 只有中断才需要这些字段，正常终态只留 ID 以确认迟到的中断。
				r.response = raw
			}
			d := r.dispatcher
			d.responsesMu.Lock()
			if previous := d.lastResponse[r.streamID]; previous != r.id {
				delete(d.responses, previous)
			}
			d.lastResponse[r.streamID] = r.id
			d.responses[r.id] = r
			d.responsesMu.Unlock()
		}
	}
	event["sequence_number"], _ = json.Marshal(r.sequence)
	r.sequence++
	if r.streamID != "" {
		event["stream_id"], _ = json.Marshal(r.streamID)
	}
	if r.canInterrupt() {
		r.cancel()
	}
	encoded, err := responses.MarshalWireJSON(event)
	if err != nil {
		return false, err
	}
	if err := writeResponsesWebSocketMessage(writer, websocket.TextMessage, encoded); err != nil {
		return false, err
	}
	contexts.GetRequestClock(ctx).WroteResponsesEvent(&httpclient.StreamEvent{Data: encoded})
	return completed, nil
}

func (r *responsesWebSocketResponse) maskedContinuationError(ctx context.Context, status int) (json.RawMessage, error) {
	cache := r.dispatcher.cache
	if cache == nil || cache.system == nil {
		return nil, nil
	}
	policy := loadUpstreamErrorPolicy(ctx, cache.system)
	if policy.Mode == "" || policy.Mode == biz.UpstreamErrorModePassthrough {
		return nil, nil
	}
	// A raw terminal bypasses the normal error callback. Replace the whole
	// detail, including provider extensions, without dropping a nested status.
	return json.Marshal(struct {
		Code    string `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
		Status  int    `json:"status,omitempty"`
	}{"previous_response_not_found", "invalid_request_error", maskedUpstreamErrorMessage(policy), status})
}

func (r *responsesWebSocketResponse) recordOutput(index int, item json.RawMessage) {
	if r.outputSize > responsesWebSocketEventLimit {
		return
	}
	if item == nil {
		item = json.RawMessage("null")
	}
	if previous, ok := r.output[index]; ok {
		r.outputSize -= len(previous)
	} else if len(r.output) > 0 {
		r.outputSize++ // separator
	}
	r.outputSize += len(item)
	if r.outputSize > responsesWebSocketEventLimit {
		// 单个事件仍能正常转发；只有客户端要求合成中断时才报告超限。
		r.output = nil
		return
	}
	if r.output == nil {
		r.output = make(map[int]json.RawMessage)
	}
	r.output[index] = item
}

func (r *responsesWebSocketResponse) writeInterruption(ctx context.Context, writer *responsesWebSocketWriter, result orchestrator.ChatCompletionResult, transformError responsesWebSocketErrorFunc) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.canInterrupt() || r.id == "" {
		return false, nil
	}
	r.terminal = true
	r.cancel()
	if r.outputSize > responsesWebSocketEventLimit {
		return true, errResponsesMessageTooLarge
	}
	indices := make([]int, 0, len(r.output))
	for index := range r.output {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	output := make([]json.RawMessage, 0, len(indices))
	for _, index := range indices {
		output = append(output, r.output[index])
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(r.response, &fields); err != nil {
		return true, err
	}
	response := make(map[string]any, len(fields)+3)
	for key, value := range fields {
		response[key] = value
	}
	response["status"] = "incomplete"
	response["incomplete_details"] = json.RawMessage(`{"reason":"interrupted"}`)
	response["output"] = output
	body, err := responses.MarshalWireJSON(response)
	if err != nil {
		return true, err
	}
	// Codex 依据事件类型识别中断；旧布尔客户端仍等 response.completed。
	kind := "response.completed"
	if r.codexMode {
		kind = "response.incomplete"
	}
	event := responsesWebSocketEvent(r.streamID, gin.H{
		"type":            kind,
		"sequence_number": r.sequence,
		"response":        json.RawMessage(body),
	})
	encoded, err := responses.MarshalWireJSON(event)
	if err != nil {
		return true, err
	}
	if len(encoded) > responsesWebSocketEventLimit {
		return true, errResponsesMessageTooLarge
	}
	r.sequence++
	if result.RetainResponsesContinuation != nil {
		if err := result.RetainResponsesContinuation(body); err != nil {
			return true, r.writeError(writer, transformResponsesWebSocketError(ctx, err, transformError))
		}
	}
	return true, writeResponsesWebSocketMessage(writer, websocket.TextMessage, encoded)
}

func (r *responsesWebSocketResponse) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.terminal = true
	r.response = nil
	r.output = nil
	r.open = nil
}
