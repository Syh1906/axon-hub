package plugin

import (
	"reflect"

	"github.com/samber/lo"

	"github.com/looplj/axonhub/llm"
)

// preserveRequestPayload retains private data when onRequest replaces its public
// projection. JS never receives these buffers, so retain them without cloning.
// This does not copy or isolate requests between upstream attempts.
func preserveRequestPayload(dst, src *llm.Request) {
	before, after, _ := hookMessages(src, dst)
	preserveResponsesHistory(after, before)
	if src.ResponsesMedia.Feature() != "" {
		dst.ResponsesMedia = src.ResponsesMedia
		for i, msg := range before {
			for j, part := range msg.Content.MultipleContent {
				after[i].Content.MultipleContent[j].ResponsesMedia = part.ResponsesMedia
			}
		}
	}
	if src.Image != nil {
		if dst.Image == nil {
			dst.Image = &llm.ImageRequest{}
		}
		dst.Image.ModelSpecified = src.Image.ModelSpecified
		dst.Image.Mask = src.Image.Mask
		dst.Image.Images = src.Image.Images
	}
	if src.Transcription != nil {
		if dst.Transcription == nil {
			dst.Transcription = &llm.TranscriptionRequest{}
		}
		dst.Transcription.File = src.Transcription.File
		dst.Transcription.FileName = src.Transcription.FileName
	}
	if src.Translation != nil {
		if dst.Translation == nil {
			dst.Translation = &llm.TranslationRequest{}
		}
		dst.Translation.File = src.Translation.File
		dst.Translation.FileName = src.Translation.FileName
	}
	if src.AlphaSearch != nil {
		if dst.AlphaSearch == nil {
			dst.AlphaSearch = &llm.AlphaSearchRequest{}
		}
		dst.AlphaSearch.Body = src.AlphaSearch.Body
	}
	if src.Decisions != nil {
		if dst.Decisions == nil {
			dst.Decisions = &llm.DecisionsRequest{}
		}
		dst.Decisions.Body = src.Decisions.Body
	}
}

// 插件返回的公开字段不含 RequestType，消息位置由原请求决定。
func hookMessages(src, dst *llm.Request) ([]llm.Message, []llm.Message, string) {
	if src.RequestType == llm.RequestTypeCompact && src.Compact != nil {
		if dst.Compact == nil {
			return src.Compact.Input, nil, "compact.input"
		}
		return src.Compact.Input, dst.Compact.Input, "compact.input"
	}
	return src.Messages, dst.Messages, "messages"
}

// 插件可插入、移除或重排消息。只对能确定来源的消息恢复私有字段，正文沿用插件的改写。
func preserveResponsesHistory(dst, src []llm.Message) {
	byID := make(map[string]*llm.Message)
	for i := range src {
		msg := &src[i]
		if msg.ResponsesPhase == "" && (msg.ResponsesToolOutput == nil || len(msg.ResponsesToolOutput.ContextFields) == 0) {
			continue
		}
		if msg.ID == "" {
			if len(src) == len(dst) && dst[i].ID == "" && reflect.DeepEqual(msg.Content, dst[i].Content) {
				restoreMessageFields(&dst[i], msg)
			}
			continue
		}
		if _, exists := byID[msg.ID]; exists {
			byID[msg.ID] = nil
		} else {
			byID[msg.ID] = msg
		}
	}
	for i := range dst {
		if original := byID[dst[i].ID]; original != nil {
			restoreMessageFields(&dst[i], original)
		}
	}
}

func restoreMessageFields(dst, src *llm.Message) {
	if dst.Role != src.Role {
		return
	}
	dst.ResponsesPhase = src.ResponsesPhase
	before, after := src.ResponsesToolOutput, dst.ResponsesToolOutput
	if before != nil && after != nil && before.Type == after.Type && before.ID == after.ID && before.Namespace == after.Namespace &&
		dst.ToolCallID == nil && lo.FromPtr(src.ToolCallName) == lo.FromPtr(dst.ToolCallName) {
		after.ContextFields = before.ContextFields
	}
}

func sameMediaLayout(before, after []llm.Message) bool {
	if len(before) != len(after) {
		return false
	}
	for i, msg := range before {
		a, b := msg.Content.MultipleContent, after[i].Content.MultipleContent
		if msg.Role != after[i].Role || len(a) != len(b) {
			return false
		}
		for j := range a {
			if a[j].Type != b[j].Type {
				return false
			}
		}
	}
	return true
}
