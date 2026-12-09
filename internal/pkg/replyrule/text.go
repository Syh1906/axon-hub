package replyrule

import (
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

// TextPart identifies visible assistant text without touching reasoning, tool arguments or media.
type TextPart struct {
	Path, Text string
	Choice     int
}

func TextParts(data []byte) []TextPart {
	root := gjson.ParseBytes(data)
	if !root.IsObject() {
		return nil
	}
	var parts []TextPart
	add := func(path string, index int) {
		v := root.Get(path)
		if v.Type == gjson.String && v.Str != "" {
			parts = append(parts, TextPart{path, v.Str, index})
		}
	}
	if root.Get("message.role").Str == "assistant" {
		add("message.content", 0)
		for i, part := range root.Get("message.content").Array() {
			if part.Get("type").Str == "text" {
				add(fmt.Sprintf("message.content.%d.text", i), 0)
			}
		}
	}
	geminiPath := "candidates"
	if root.Get("response.candidates").IsArray() {
		geminiPath = "response.candidates"
	}
	for i, c := range root.Get(geminiPath).Array() {
		index := i
		if n := c.Get("index"); n.Exists() {
			index = int(n.Int())
		}
		for j, p := range c.Get("content.parts").Array() {
			if !p.Get("thought").Bool() {
				add(fmt.Sprintf("%s.%d.content.parts.%d.text", geminiPath, i, j), index)
			}
		}
	}
	for i, c := range root.Get("choices").Array() {
		index := i
		if n := c.Get("index"); n.Exists() {
			index = int(n.Int())
		}
		base := fmt.Sprintf("choices.%d.", i)
		for _, k := range []string{"message.content", "delta.content", "text"} {
			add(base+k, index)
			for j, p := range c.Get(k).Array() {
				if p.Get("type").Str == "text" {
					add(fmt.Sprintf("%s%s.%d.text", base, k, j), index)
				}
			}
		}
	}
	switch root.Get("type").Str {
	case "response.output_text.delta":
		add("delta", int(root.Get("output_index").Int()))
	case "content_block_delta":
		if root.Get("delta.type").Str == "text_delta" {
			add("delta.text", 0)
		}
	case "content_block_start":
		if root.Get("content_block.type").Str == "text" {
			add("content_block.text", 0)
		}
	}
	for i, p := range root.Get("content").Array() {
		if p.Get("type").Str == "text" {
			add(fmt.Sprintf("content.%d.text", i), 0)
		}
	}
	for i, m := range root.Get("output").Array() {
		if m.Get("type").Str == "message" {
			for j, p := range m.Get("content").Array() {
				if p.Get("type").Str == "output_text" {
					add(fmt.Sprintf("output.%d.content.%d.text", i, j), i)
				}
			}
		}
	}
	return parts
}

// EventTextParts includes Responses snapshots which repeat text after its deltas.
func EventTextParts(data []byte) []TextPart {
	parts := TextParts(data)
	root := gjson.ParseBytes(data)
	index := int(root.Get("output_index").Int())
	add := func(path string, choice int) {
		if v := root.Get(path); v.Type == gjson.String && v.Str != "" {
			parts = append(parts, TextPart{Path: path, Text: v.Str, Choice: choice})
		}
	}
	item := func(base string, value gjson.Result, choice int) {
		if value.Get("type").Str != "message" {
			return
		}
		for j, part := range value.Get("content").Array() {
			if part.Get("type").Str == "output_text" {
				add(fmt.Sprintf("%s.content.%d.text", base, j), choice)
			}
		}
	}
	switch root.Get("type").Str {
	case "response.output_text.done":
		add("text", index)
	case "response.content_part.done", "response.content_part.added":
		if root.Get("part.type").Str == "output_text" {
			add("part.text", index)
		}
	case "response.output_item.done", "response.output_item.added":
		item("item", root.Get("item"), index)
	case "response.completed", "response.done", "response.failed", "response.incomplete":
		for i, entry := range root.Get("response.output").Array() {
			item(fmt.Sprintf("response.output.%d", i), entry, i)
		}
	}
	return parts
}

func TextByChoice(parts []TextPart) map[int]string {
	texts := make(map[int]*strings.Builder)
	for _, p := range parts {
		b := texts[p.Choice]
		if b == nil {
			b = new(strings.Builder)
			texts[p.Choice] = b
		}
		b.WriteString(p.Text)
	}
	out := make(map[int]string, len(texts))
	for i, b := range texts {
		out[i] = b.String()
	}
	return out
}
