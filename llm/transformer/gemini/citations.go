package gemini

import (
	"sort"
	"unicode/utf8"

	"github.com/looplj/axonhub/llm"
)

const (
	TransformerMetadataKeyGroundingMetadata = "gemini_grounding_metadata"
	citationMetadataKey                     = "gemini_citation_metadata"
)

// 引用可能比正文和来源晚到。ASCII 片段只需累计长度。
type citationState struct {
	bytes, runes    int64
	partStarts      []int64
	lastPlainText   bool
	lastThought     bool
	multibyte       []citationText
	groundingChunks []*GroundingChunk
}

type citationText struct {
	startByte, startRune int64
	text                 string
}

func (s *streamState) trackCitations(candidate *Candidate) []llm.Annotation {
	if s.citations == nil {
		s.citations = make(map[int64]*citationState)
	}
	state := s.citations[candidate.Index]
	if state == nil {
		state = &citationState{}
		s.citations[candidate.Index] = state
	}
	if candidate.Content != nil {
		state.appendParts(candidate.Content.Parts)
	}
	if gm := candidate.GroundingMetadata; gm != nil && len(gm.GroundingChunks) > 0 {
		state.groundingChunks = gm.GroundingChunks
	}
	if candidate.CitationMetadata == nil && candidate.GroundingMetadata == nil {
		return nil
	}
	return state.annotations(candidate)
}

func (offsets *citationState) appendParts(parts []*Part) {
	for i, part := range parts {
		// partIndex 对应聚合后的段号。跨帧续写沿用上一段的起点，非文本段也占一个段号。
		plain := isPlainTextPart(part)
		if i != 0 || !plain || !offsets.lastPlainText || part.Thought != offsets.lastThought {
			offsets.partStarts = append(offsets.partStarts, offsets.bytes)
		}
		offsets.lastPlainText, offsets.lastThought = plain, part.Thought
		if part.Thought || part.Text == "" {
			continue
		}
		n := utf8.RuneCountInString(part.Text)
		if n != len(part.Text) {
			offsets.multibyte = append(offsets.multibyte, citationText{offsets.bytes, offsets.runes, part.Text})
		}
		offsets.bytes += int64(len(part.Text))
		offsets.runes += int64(n)
	}
}

func (o *citationState) runeIndex(offset int64) int64 {
	if offset > o.bytes {
		return offset
	}
	i := sort.Search(len(o.multibyte), func(i int) bool { return o.multibyte[i].startByte >= offset })
	if i == 0 {
		return offset
	}
	part := o.multibyte[i-1]
	n := offset - part.startByte
	prefix := min(n, int64(len(part.text)))
	return part.startRune + int64(utf8.RuneCountInString(part.text[:prefix])) + n - prefix
}

func (offsets *citationState) annotations(candidate *Candidate) []llm.Annotation {
	type span struct {
		url        string
		start, end int64
	}
	var annotations []llm.Annotation
	seen := make(map[span]*llm.URLCitation)
	add := func(url, title string, start, end int64) {
		if url == "" {
			return
		}
		key := span{url, start, end}
		if prior := seen[key]; prior != nil {
			if prior.Title == "" {
				prior.Title = title
			}
			return
		}
		source := &llm.URLCitation{URL: url, Title: title}
		seen[key] = source
		annotations = append(annotations, llm.Annotation{
			Type: "url_citation", StartIndex: &start, EndIndex: &end, URLCitation: source,
		})
	}
	if cm := candidate.CitationMetadata; cm != nil {
		for _, c := range cm.CitationSources {
			if c != nil {
				add(c.URI, c.Title, offsets.runeIndex(c.StartIndex), offsets.runeIndex(c.EndIndex))
			}
		}
		for _, c := range cm.Citations {
			if c != nil {
				add(c.URI, c.Title, c.StartIndex, c.EndIndex)
			}
		}
	}

	gm := candidate.GroundingMetadata
	if gm == nil {
		return annotations
	}
	for _, support := range gm.GroundingSupports {
		if support == nil || support.Segment == nil {
			continue
		}
		segment := support.Segment
		var base int64
		if segment.PartIndex >= 0 && int(segment.PartIndex) < len(offsets.partStarts) {
			base = offsets.partStarts[segment.PartIndex]
		}
		start := offsets.runeIndex(base + int64(segment.StartIndex))
		end := offsets.runeIndex(base + int64(segment.EndIndex))
		for _, idx := range support.GroundingChunkIndices {
			if idx < 0 || int(idx) >= len(offsets.groundingChunks) || offsets.groundingChunks[idx] == nil {
				continue
			}
			chunk := offsets.groundingChunks[idx]
			if chunk.Web != nil {
				add(chunk.Web.URI, chunk.Web.Title, start, end)
			} else if chunk.RetrievedContext != nil {
				add(chunk.RetrievedContext.URI, chunk.RetrievedContext.Title, start, end)
			}
		}
	}
	return annotations
}
