package responses

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

func isVideoCall(kind string) bool {
	return kind == "video_read_call" || kind == "video_metadata_call"
}

func isVideoItem(kind string) bool {
	switch kind {
	case "video_metadata_call", "video_read_call", "video_metadata_call_output", "video_read_call_output":
		return true
	}
	return false
}

type mediaInput struct {
	llm.ResponsesMedia
	inlineBytes int64
	pcmBytes    int64
	videos      map[string]bool
	calls       map[string]gjson.Result
	outputs     map[string]bool
}

func (m *mediaInput) execution(mode string) error {
	if mode != "client" && mode != "server" {
		return errors.New("execution must be client or server")
	}
	if m.VideoExecution != "" && m.VideoExecution != mode {
		return errors.New("execution conflicts with video_read")
	}
	m.VideoExecution = mode
	return nil
}

func inspectMedia(input Input, tools []Tool, previous, compact bool) (llm.ResponsesMedia, error) {
	var m mediaInput
	for i, tool := range tools {
		if tool.Type != "video_read" {
			continue
		}
		if m.VideoExecution != "" {
			return m.ResponsesMedia, fmt.Errorf("tools[%d]: duplicate video_read", i)
		}
		if err := m.execution(tool.Execution); err != nil {
			return m.ResponsesMedia, fmt.Errorf("tools[%d].%w", i, err)
		}
	}
	m.VideoTool = m.VideoExecution != ""
	for i := range input.Items {
		item := &input.Items[i]
		if isVideoItem(item.Type) {
			m.ItemDigests = append(m.ItemDigests, mediaDigest(item.Raw))
			if err := m.videoItem(gjson.ParseBytes(item.Raw), previous); err != nil {
				return m.ResponsesMedia, fmt.Errorf("input[%d].%w", i, err)
			}
			continue
		}
		if item.Type == "input_file" && item.FileID != nil && strings.HasPrefix(*item.FileID, "file-axon-video-") {
			return m.ResponsesMedia, fmt.Errorf("input[%d].file_id requires input_video_reference", i)
		}
		if item.Type == "input_audio" || item.Type == "input_video_reference" {
			return m.ResponsesMedia, fmt.Errorf("input[%d]: %s requires user content", i, item.Type)
		}
		content := item.Content
		if item.Type == "function_call_output" {
			content = item.Output
		}
		if content == nil {
			continue
		}
		userMessage := (item.Type == "message" || item.Type == "") && item.Role == "user"
		hasMedia := false
		for j := range content.Items {
			p := &content.Items[j]
			if p.Type == "input_file" && p.FileID != nil && strings.HasPrefix(*p.FileID, "file-axon-video-") {
				return m.ResponsesMedia, fmt.Errorf("input[%d].content[%d].file_id requires input_video_reference", i, j)
			}
			if p.Type != "input_audio" && p.Type != "input_video_reference" {
				continue
			}
			if !userMessage && !(item.Type == "function_call_output" && p.Type == "input_audio") {
				return m.ResponsesMedia, fmt.Errorf("input[%d]: invalid %s placement", i, p.Type)
			}
			hasMedia = true
			m.ItemDigests = append(m.ItemDigests, mediaDigest(p.Raw))
			if err := m.part(gjson.ParseBytes(p.Raw)); err != nil {
				return m.ResponsesMedia, fmt.Errorf("input[%d].content[%d].%w", i, j, err)
			}
		}
		if hasMedia && userMessage && item.isOutputMessageContent() {
			return m.ResponsesMedia, fmt.Errorf("input[%d]: media cannot be mixed with output_text", i)
		}
	}
	if !compact && m.VideoExecution != "" && !m.VideoTool {
		return m.ResponsesMedia, errors.New("tools: missing video_read")
	}
	if m.VideoExecution == "client" {
		for id := range m.calls {
			if !m.outputs[id] {
				return m.ResponsesMedia, errors.New("input: missing client video result for call_id")
			}
		}
	}
	return m.ResponsesMedia, nil
}

// 协议重建会压缩 JSON 空白，原始数值精度和媒体内容须保持不变。
func mediaDigest(raw []byte) [32]byte {
	if bytes.ContainsAny(raw, " \t\n\r") {
		var buf bytes.Buffer
		if json.Compact(&buf, raw) == nil {
			raw = buf.Bytes()
		}
	}
	return sha256.Sum256(raw)
}

// MatchesMedia 只核对最终请求内的授权范围，不重复解码音频和帧。
func MatchesMedia(body []byte, expected llm.ResponsesMedia) bool {
	var got llm.ResponsesMedia
	doc := gjson.ParseBytes(body)
	bad := false
	video := func(mode string) {
		if mode == "" || mode != expected.VideoExecution {
			bad = true
		}
		got.VideoExecution = mode
	}
	var extra llm.OpenAIResponsesRequestExtensions
	if recordToolTypes(&extra, doc.Get("additional_tools")) != nil {
		return false
	}
	doc.Get("tools").ForEach(func(_, tool gjson.Result) bool {
		if tool.Get("type").Str == "namespace" && recordToolTypes(&extra, tool.Get("tools")) != nil {
			bad = true
			return false
		}
		if tool.Get("type").Str == "video_read" {
			if got.VideoTool {
				bad = true
				return false
			}
			got.VideoTool = true
			video(tool.Get("execution").Str)
		}
		return !bad
	})
	doc.Get("input").ForEach(func(_, item gjson.Result) bool {
		kind := item.Get("type").Str
		if kind == "additional_tools" && recordToolTypes(&extra, item.Get("tools")) != nil {
			bad = true
			return false
		}
		if kind == "input_audio" || kind == "input_video_reference" || kind == "input_file" && strings.HasPrefix(item.Get("file_id").Str, "file-axon-video-") {
			bad = true
			return false
		}
		if isVideoItem(kind) {
			got.ItemDigests = append(got.ItemDigests, mediaDigest([]byte(item.Raw)))
			video(item.Get("execution").Str)
			return !bad
		}
		field := "content"
		if kind == "function_call_output" {
			field = "output"
		}
		parts := item.Get(field)
		if !parts.IsArray() {
			return true
		}
		parts.ForEach(func(_, part gjson.Result) bool {
			switch part.Get("type").Str {
			case "input_file":
				if strings.HasPrefix(part.Get("file_id").Str, "file-axon-video-") {
					bad = true
				}
				return !bad
			case "input_audio":
				got.Audio = true
			case "input_video_reference":
				video(part.Get("execution").Str)
			default:
				return true
			}
			if item.Get("role").Str != "user" && !(kind == "function_call_output" && part.Get("type").Str == "input_audio") {
				bad = true
				return false
			}
			got.ItemDigests = append(got.ItemDigests, mediaDigest([]byte(part.Raw)))
			if file := part.Get("file_id"); file.Exists() {
				got.Files = append(got.Files, file.Str)
			}
			return !bad
		})
		return !bad
	})
	return !bad && got.Audio == expected.Audio && got.VideoTool == expected.VideoTool && got.VideoExecution == expected.VideoExecution && slices.Equal(got.Files, expected.Files) && slices.Equal(got.ItemDigests, expected.ItemDigests)
}

// PendingClientVideo 只检查本轮上游调用，快照被淘汰后仍需拒绝缺少回执的续聊。
func PendingClientVideo(body []byte) bool {
	if !bytes.Contains(body, []byte("video_")) {
		return false
	}
	doc := gjson.ParseBytes(body)
	pending := func(item gjson.Result) bool {
		return isVideoCall(item.Get("type").Str) && item.Get("execution").Str == "client"
	}
	if pending(doc.Get("item")) {
		return true
	}
	if resp := doc.Get("response"); resp.Exists() {
		doc = resp
	}
	found := false
	doc.Get("output").ForEach(func(_, item gjson.Result) bool { found = pending(item); return !found })
	return found
}

// ValidateVideoDelta 原生续聊只发送本轮回执，用父响应的调用核对编号和回执类型。
func ValidateVideoDelta(parent []json.RawMessage, body []byte) error {
	var pending map[string]gjson.Result
	for _, raw := range parent {
		item := gjson.ParseBytes(raw)
		kind := item.Get("type").Str
		if isVideoCall(kind) && item.Get("execution").Str == "client" {
			id := item.Get("call_id").Str
			if pending == nil {
				pending = make(map[string]gjson.Result)
			}
			if id == "" || pending[id].Exists() {
				return errors.New("invalid parent video call_id")
			}
			pending[id] = item
		}
	}
	var m mediaInput
	for _, item := range gjson.GetBytes(body, "input").Array() {
		kind := item.Get("type").Str
		if !isVideoItem(kind) {
			continue
		}
		id := item.Get("call_id").Str
		call := pending[id]
		if !call.Exists() || call.Get("type").Str+"_output" != kind || item.Get("execution").Str != "client" {
			return errors.New("call_id has no matching parent video call")
		}
		if kind == "video_read_call_output" && item.Get("output").IsObject() {
			if err := m.segment(item.Get("output"), call); err != nil {
				return err
			}
		}
		delete(pending, id)
	}
	if len(pending) > 0 {
		return errors.New("missing client video result for parent call_id")
	}
	return nil
}

func (m *mediaInput) part(p gjson.Result) error {
	file := p.Get("file_id")
	if p.Get("type").Str == "input_audio" {
		m.Audio = true
		if !file.Exists() {
			return m.audio(p, false)
		}
		if p.Get("audio_url").Exists() {
			return errors.New("audio_url and file_id are mutually exclusive")
		}
	} else {
		if err := m.execution(p.Get("execution").Str); err != nil {
			return err
		}
		id := p.Get("video_id")
		if m.VideoExecution == "client" {
			if file.Exists() || strings.TrimSpace(id.Str) == "" {
				return errors.New("video_id required without file_id for client execution")
			}
			if m.videos == nil {
				m.videos = make(map[string]bool)
			}
			m.videos[id.Str] = true
			return nil
		}
		if id.Exists() {
			return errors.New("video_id is not allowed with server execution")
		}
	}
	if strings.TrimSpace(file.Str) == "" {
		return errors.New("file_id required")
	}
	if strings.HasPrefix(file.Str, "file-axon-video-") {
		if p.Get("type").Str != "input_video_reference" {
			return errors.New("file_id cannot reference a local video in audio input")
		}
		m.LocalVideo = true
	}
	m.Files = append(m.Files, file.Str)
	return nil
}

func positiveNumber(n gjson.Result) bool {
	return n.Type == gjson.Number && n.Num > 0 && !math.IsInf(n.Num, 0)
}

func (m *mediaInput) videoItem(item gjson.Result, previous bool) error {
	if err := m.execution(item.Get("execution").Str); err != nil {
		return err
	}
	id := item.Get("call_id").Str
	kind := item.Get("type").Str
	if strings.TrimSpace(id) == "" {
		return errors.New("call_id required for video item")
	}
	if status := item.Get("status"); status.Exists() && status.Str != "completed" {
		return errors.New("status must be completed for replay")
	}
	if m.calls == nil {
		m.calls = make(map[string]gjson.Result)
		m.outputs = make(map[string]bool)
	}
	call, exists := m.calls[id]
	if m.outputs[id] {
		return errors.New("duplicate video call_id")
	}
	if !strings.HasSuffix(kind, "_output") {
		if exists {
			return errors.New("duplicate video call_id")
		}
		if m.VideoExecution == "client" && (!previous && !m.videos[item.Get("video_id").Str] || item.Get("video_id").Str == "") {
			return errors.New("video_id has no matching video reference")
		}
		if kind == "video_read_call" {
			start, end := item.Get("start_seconds"), item.Get("end_seconds")
			if start.Type != gjson.Number || start.Num < 0 || !positiveNumber(end) || end.Num <= start.Num {
				return errors.New("end_seconds must exceed nonnegative start_seconds")
			}
			if fps := item.Get("frames.fps"); fps.Exists() && !positiveNumber(fps) {
				return errors.New("frames.fps must be positive")
			}
		}
		m.calls[id] = item
		return nil
	}
	if !exists && !previous || exists && call.Get("type").Str+"_output" != kind {
		return errors.New("call_id has no matching video call")
	}
	m.outputs[id] = true
	out := item.Get("output")
	if out.Type == gjson.String && strings.TrimSpace(out.Str) != "" {
		return nil
	}
	if !out.IsObject() {
		return errors.New("output must be an object or diagnostic string")
	}
	if kind == "video_metadata_call_output" {
		for _, field := range []string{"duration_seconds", "width", "height", "source_fps"} {
			n := out.Get(field)
			if !positiveNumber(n) || (field == "width" || field == "height") && math.Trunc(n.Num) != n.Num {
				return fmt.Errorf("output.%s is invalid", field)
			}
		}
		if b := out.Get("has_audio").Type; b != gjson.True && b != gjson.False {
			return errors.New("output.has_audio must be boolean")
		}
		return nil
	}
	return m.segment(out, call)
}

func (m *mediaInput) segment(out, call gjson.Result) error {
	frames, audio := out.Get("frames"), out.Get("audio")
	if frames.Exists() && !frames.IsArray() {
		return errors.New("output.frames must be an array")
	}
	start, end := call.Get("start_seconds").Num, call.Get("end_seconds").Num
	last := -1.0
	var frameErr error
	frames.ForEach(func(k, f gjson.Result) bool {
		ts := f.Get("timestamp_seconds")
		if ts.Type != gjson.Number || math.IsInf(ts.Num, 0) || ts.Num <= last || ts.Num < start || end > 0 && ts.Num >= end {
			frameErr = errors.New("output.frames timestamps must increase within the requested interval")
			return false
		}
		last = ts.Num
		url := f.Get("image_url").Str
		if !strings.HasPrefix(url, "data:image/jpeg;base64,") && !strings.HasPrefix(url, "data:image/png;base64,") {
			frameErr = errors.New("output.frames requires inline JPEG or PNG")
			return false
		}
		if _, err := m.inline(url, true); err != nil {
			frameErr = fmt.Errorf("output.frames[%d]: %w", k.Int(), err)
		}
		return frameErr == nil
	})
	if frameErr != nil {
		return frameErr
	}
	if audio.Exists() {
		ts := audio.Get("start_seconds")
		if ts.Type != gjson.Number || math.IsInf(ts.Num, 0) || ts.Num < 0 || call.Exists() && ts.Num != start {
			return errors.New("output.audio.start_seconds does not match call")
		}
		return m.audio(audio, true)
	}
	if last < 0 {
		return errors.New("output requires frames or audio")
	}
	return nil
}

func (m *mediaInput) audio(part gjson.Result, clip bool) error {
	url := part.Get("audio_url").Str
	kind, _, _ := strings.Cut(url, ",")
	switch kind {
	case "data:audio/wav;base64", "data:audio/mp4;base64":
	case "data:audio/mpeg;base64", "data:audio/webm;base64", "data:audio/ogg;base64", "data:audio/pcm;base64":
		if clip {
			return errors.New("output.audio requires WAV or M4A")
		}
	default:
		return errors.New("audio_url requires a supported inline audio data URL")
	}
	n, err := m.inline(url, false)
	if err != nil {
		return err
	}
	if kind == "data:audio/pcm;base64" {
		rate := part.Get("format.sample_rate")
		if rate.Type != gjson.Number || rate.Num < 8000 || rate.Num > 48000 || math.Trunc(rate.Num) != rate.Num || part.Get("format.type").Str != "audio/pcm" || n%2 != 0 || n > rate.Int()*2*1200 {
			return errors.New("invalid PCM format, sample_rate or length")
		}
		m.pcmBytes += n
		if m.pcmBytes > 64<<20 {
			return errors.New("decoded PCM exceeds 64 MiB")
		}
	}
	return nil
}

// 只流式检查编码和字节数。压缩音频的实际时长及解码量由媒体服务核验。
func (m *mediaInput) inline(url string, image bool) (int64, error) {
	m.inlineBytes += int64(len(url))
	if m.inlineBytes >= 512<<20 || !image && len(url) > 50<<20 {
		return 0, errors.New("inline media exceeds byte limit")
	}
	_, data, _ := strings.Cut(url, ",")
	if image && len(data) > base64.StdEncoding.EncodedLen(50<<20) {
		return 0, errors.New("image exceeds 50 MiB")
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data)))
	if err != nil || n == 0 || n > 50<<20 {
		return 0, errors.New("invalid base64 media or size")
	}
	return n, nil
}
