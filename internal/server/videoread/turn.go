package videoread

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/transformer/openai/responses"
)

type Segment struct {
	Start float64 `json:"start_seconds"`
	End   float64 `json:"end_seconds"`
	FPS   float64 `json:"fps"`
}
type Reader interface {
	Frames(context.Context, Segment, int) ([]string, error)
}

type Turn struct {
	PublicModel string
	LocalID     string
	Model       string
	input       []json.RawMessage
	reads       []json.RawMessage
	seen        map[string]bool
	bytes       int
	usage       responses.Usage
}

func validateOptions(doc gjson.Result) error {
	for _, key := range []string{"previous_response_id", "conversation", "functions", "function_call", "additional_tools", "prompt", "background", "audio", "modalities"} {
		if v := doc.Get(key); v.Exists() && !(key == "background" && v.Type == gjson.False) {
			return fmt.Errorf("%s is unsupported for local video", key)
		}
	}
	if choice := doc.Get("tool_choice"); choice.Exists() && choice.Str != "auto" && !(choice.IsObject() && choice.Get("type").Str == "video_read") {
		return errors.New("unsupported tool_choice for local video")
	}
	tools := doc.Get("tools").Array()
	if len(tools) != 1 || tools[0].Get("type").Str != "video_read" || tools[0].Get("execution").Str != "server" {
		return errors.New("tools must contain only server video_read")
	}
	if tools[0].Get("modalities").Exists() {
		return errors.New("video_read.modalities unsupported: frames only")
	}
	return nil
}

func Validate(body []byte, localID string) error {
	doc := gjson.ParseBytes(body)
	if stream := doc.Get("stream"); stream.Exists() && stream.Type != gjson.False {
		return errors.New("local video requires stream=false")
	}
	if err := validateOptions(doc); err != nil {
		return err
	}
	items := doc.Get("input").Array()
	if len(items) != 1 || items[0].Get("role").Str != "user" {
		return errors.New("input must be one user message")
	}
	_, err := localContent(items[0], localID)
	return err
}

func localContent(item gjson.Result, id string) ([]map[string]string, error) {
	var parts []map[string]string
	text, video := false, false
	for _, p := range item.Get("content").Array() {
		switch p.Get("type").Str {
		case "input_text":
			if strings.TrimSpace(p.Get("text").Str) != "" {
				text = true
			}
			parts = append(parts, map[string]string{"type": "input_text", "text": p.Get("text").Str})
		case "input_video_reference":
			if video || p.Get("execution").Str != "server" || p.Get("file_id").Str != id || p.Get("modalities").Exists() {
				return nil, errors.New("expected one local video reference (frames only)")
			}
			video = true
			parts = append(parts, map[string]string{"type": "input_text", "text": "One video is available via video_read. Only visual frames are available. No audio is provided."})
		default:
			return nil, errors.New("unsupported input content for local video")
		}
	}
	if !text || !video {
		return nil, errors.New("input requires text and a video reference")
	}
	return parts, nil
}

const toolJSON = `[{"type":"function","name":"video_read","description":"Read up to 12 frames from the video, without audio.","strict":true,"parameters":{"type":"object","properties":{"start_seconds":{"type":"number","minimum":0},"end_seconds":{"type":"number"},"fps":{"type":"number","exclusiveMinimum":0}},"required":["start_seconds","end_seconds","fps"],"additionalProperties":false}}]`

func (t *Turn) Request(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	doc := gjson.ParseBytes(body)
	if err := validateOptions(doc); err != nil {
		return nil, err
	}
	if doc.Get("model").Str != t.Model {
		return nil, errors.New("video model or tools changed before dispatch")
	}
	if t.input == nil {
		found := false
		for _, item := range doc.Get("input").Array() {
			switch item.Get("role").Str {
			case "system", "developer":
				t.input = append(t.input, json.RawMessage(item.Raw))
			case "user":
				if found {
					return nil, errors.New("multiple video inputs")
				}
				parts, err := localContent(item, t.LocalID)
				if err != nil {
					return nil, err
				}
				user, err := json.Marshal(map[string]any{"type": "message", "role": "user", "content": parts})
				if err != nil {
					return nil, err
				}
				t.input = append(t.input, user)
				found = true
			default:
				return nil, errors.New("unexpected local video history")
			}
		}
		if !found {
			return nil, errors.New("video input missing after conversion")
		}
	}
	input, err := json.Marshal(t.input)
	if err != nil {
		return nil, err
	}
	fields["input"] = input
	fields["tools"] = json.RawMessage(toolJSON)
	fields["parallel_tool_calls"] = json.RawMessage("false")
	fields["store"] = json.RawMessage("false")
	fields["stream"] = json.RawMessage("true")
	fields["include"] = json.RawMessage(`["reasoning.encrypted_content"]`)
	choice := `"auto"`
	if len(t.reads) == 0 {
		choice = `{"type":"function","name":"video_read"}`
	} else if len(t.reads) >= 4 {
		choice = `"none"`
	}
	fields["tool_choice"] = json.RawMessage(choice)
	wire, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(wire, []byte(t.LocalID)) {
		return nil, errors.New("local file ID cannot leave the gateway")
	}
	return wire, nil
}

func (t *Turn) Usage() *llm.Usage {
	usage := t.usage.ToUsage()
	usage.Cost = t.usage.Cost
	return usage
}

func (t *Turn) Next(ctx context.Context, body []byte, reader Reader, billed *llm.Usage) ([]byte, error) {
	doc := gjson.ParseBytes(body)
	if doc.Get("status").Str != "completed" || !doc.Get("usage").IsObject() {
		return nil, errors.New("video inference did not complete with usage")
	}
	// 每轮费用已按该轮的价格计算，汇总时不重新计价。
	usage := responses.ConvertLLMUsageToResponsesUsage(billed)
	t.usage.InputTokens += usage.InputTokens
	t.usage.OutputTokens += usage.OutputTokens
	t.usage.TotalTokens += usage.TotalTokens
	t.usage.InputTokenDetails.CachedTokens += usage.InputTokenDetails.CachedTokens
	t.usage.InputTokenDetails.CacheWriteTokens += usage.InputTokenDetails.CacheWriteTokens
	t.usage.InputTokenDetails.AudioTokens += usage.InputTokenDetails.AudioTokens
	t.usage.OutputTokenDetails.ReasoningTokens += usage.OutputTokenDetails.ReasoningTokens
	t.usage.OutputTokenDetails.AudioTokens += usage.OutputTokenDetails.AudioTokens
	if usage.Cost != nil {
		if t.usage.Cost == nil {
			t.usage.Cost = new(float64)
		}
		*t.usage.Cost += *usage.Cost
	}
	if n := usage.InputTokenDetails.ImageTokens; n != nil {
		if t.usage.InputTokenDetails.ImageTokens == nil {
			t.usage.InputTokenDetails.ImageTokens = new(int64)
		}
		*t.usage.InputTokenDetails.ImageTokens += *n
	}
	var call gjson.Result
	var output []json.RawMessage
	answer := false
	for _, item := range doc.Get("output").Array() {
		switch item.Get("type").Str {
		case "function_call":
			if call.Exists() || item.Get("name").Str != "video_read" || item.Get("call_id").Str == "" || len(t.reads) >= 4 {
				return nil, errors.New("unexpected video function call or round limit exceeded")
			}
			call = item
		case "message":
			for _, part := range item.Get("content").Array() {
				if part.Get("text").Str != "" || part.Get("refusal").Str != "" {
					answer = true
				}
			}
		case "reasoning":
		default:
			return nil, errors.New("unexpected video inference output")
		}
		output = append(output, json.RawMessage(item.Raw))
	}
	if !call.Exists() {
		if len(t.reads) == 0 || !answer {
			return nil, errors.New("no video read or final answer")
		}
		body, err := sjson.SetBytes(body, "output", slices.Concat(t.reads, output))
		if err != nil {
			return nil, err
		}
		body, err = sjson.SetBytes(body, "usage", t.usage)
		if err != nil {
			return nil, err
		}
		body, err = sjson.SetRawBytes(body, "tools", []byte(`[{"type":"video_read","execution":"server"}]`))
		if err != nil {
			return nil, err
		}
		body, err = sjson.DeleteBytes(body, "tool_choice")
		if err != nil {
			return nil, err
		}
		return sjson.SetBytes(body, "model", t.PublicModel)
	}
	id := call.Get("call_id").Str
	if t.seen == nil {
		t.seen = make(map[string]bool)
	}
	if t.seen[id] {
		return nil, errors.New("duplicate video_read call_id")
	}
	t.seen[id] = true
	var seg Segment
	args := call.Get("arguments").Str
	dec := json.NewDecoder(strings.NewReader(args))
	dec.DisallowUnknownFields()
	if !json.Valid([]byte(args)) || gjson.Get(args, "start_seconds").Type != gjson.Number || dec.Decode(&seg) != nil || seg.Start < 0 || seg.End <= seg.Start || seg.FPS <= 0 || math.Ceil((seg.End-seg.Start)*seg.FPS) > 12 {
		return nil, errors.New("invalid video_read range or frame count")
	}
	if t.bytes >= MaxFramesBytes {
		return nil, errors.New("video frame budget exceeded")
	}
	frames, err := reader.Frames(ctx, seg, MaxFramesBytes-t.bytes)
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 || len(frames) > 12 {
		return nil, errors.New("invalid video frame count")
	}
	images := make([]map[string]string, 0, len(frames))
	for _, frame := range frames {
		t.bytes += len(frame)
		if t.bytes > MaxFramesBytes {
			return nil, errors.New("video frame budget exceeded")
		}
		images = append(images, map[string]string{"type": "input_image", "image_url": frame, "detail": "auto"})
	}
	reply, err := json.Marshal(map[string]any{"type": "function_call_output", "call_id": id, "output": images})
	if err != nil {
		return nil, err
	}
	t.input = append(t.input, output...)
	t.input = append(t.input, reply)
	read, err := json.Marshal(map[string]any{"type": "video_read_call", "id": call.Get("id").Str, "call_id": id, "execution": "server", "status": "completed", "start_seconds": seg.Start, "end_seconds": seg.End, "frames": map[string]float64{"fps": seg.FPS}, "modalities": []string{"frames"}})
	if err != nil {
		return nil, err
	}
	t.reads = append(t.reads, read)
	return nil, nil
}
