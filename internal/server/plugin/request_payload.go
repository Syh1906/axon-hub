package plugin

import "github.com/looplj/axonhub/llm"

// preserveRequestPayload retains private data when onRequest replaces its public
// projection. JS never receives these buffers, so retain them without cloning.
// This does not copy or isolate requests between upstream attempts.
func preserveRequestPayload(dst, src *llm.Request) {
	if src.ResponsesMedia.Feature() != "" {
		dst.ResponsesMedia = src.ResponsesMedia
		for i, msg := range src.Messages {
			for j, part := range msg.Content.MultipleContent {
				dst.Messages[i].Content.MultipleContent[j].ResponsesMedia = part.ResponsesMedia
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
