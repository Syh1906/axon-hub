package replyrule

import (
	"encoding/json"
	"slices"
	"sort"

	"github.com/tidwall/gjson"
)

func Preview(cfg Config, input Sample) Result {
	cfg = Effective(cfg, Config{})
	if input.Attempt == 0 {
		input.Attempt = 1
	}
	if input.Status == 0 && (input.Stage == First || input.Stage == Event || input.Stage == Received) {
		input.Status = 200
	}
	if input.Text != "" || len(input.Body) == 0 {
		return cfg.Evaluate(input)
	}
	raw := gjson.ParseBytes(input.Body)
	events := []json.RawMessage{input.Body}
	if raw.IsArray() {
		events = nil
		for _, v := range raw.Array() {
			events = append(events, json.RawMessage(v.Raw))
		}
	}
	all := map[int]string{}
	result := Result{Matched: []string{}}
	initial := input
	for _, event := range events {
		input = initial
		input.Body = event
		if rawEvent := gjson.GetBytes(event, "type"); rawEvent.Exists() {
			input.Event = rawEvent.Str
		}
		if msg := gjson.GetBytes(event, "error.message"); msg.Exists() {
			input.Error = msg.Str
		}
		var parts []TextPart
		if input.Stage == Event {
			parts = EventTextParts(event)
		} else {
			parts = TextParts(event)
		}
		texts := TextByChoice(parts)
		if input.Stage == First {
			for id, t := range texts {
				all[id] += t
			}
			texts = all
		}
		ids := make([]int, 0, len(texts))
		for id := range texts {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		if len(ids) == 0 {
			ids = append(ids, 0)
		}
		for _, id := range ids {
			input.Text = texts[id]
			r := cfg.Evaluate(input)
			for _, name := range r.Matched {
				if !slices.Contains(result.Matched, name) {
					result.Matched = append(result.Matched, name)
				}
			}
			if r.Terminal != nil {
				r.Matched = result.Matched
				return r
			}
		}
	}
	return result
}
