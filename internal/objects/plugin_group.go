package objects

import (
	"fmt"
	"slices"
	"strings"
)

const (
	GroupActionSlot  = "key-group.actions"
	GroupSummarySlot = "key-group.usage.summary"
	GroupColumnsSlot = "leaderboard.key-group.columns"
)

type PluginGroupReport struct {
	Title  PluginTitle        `json:"title"`
	Fields []PluginGroupField `json:"fields"`
}

type PluginGroupField struct {
	Key    string      `json:"key"`
	Title  PluginTitle `json:"title"`
	Type   string      `json:"type"`
	Slots  []string    `json:"slots"`
	Export bool        `json:"export,omitempty"`
}

func (r *PluginGroupReport) HasSlot(slot string) bool {
	if r != nil {
		for _, field := range r.Fields {
			if slices.Contains(field.Slots, slot) {
				return true
			}
		}
	}
	return false
}

func (r *PluginGroupReport) validate() error {
	if r == nil {
		return nil
	}
	if err := r.Title.Validate(); err != nil {
		return fmt.Errorf("ui.groupReport.title: %w", err)
	}
	if len(r.Fields) == 0 || len(r.Fields) > 16 {
		return fmt.Errorf("ui.groupReport requires 1 to 16 fields")
	}
	seen := map[string]bool{}
	for _, f := range r.Fields {
		if !pageKeyPattern.MatchString(f.Key) || seen[f.Key] {
			return fmt.Errorf("invalid or duplicate group report field %q", f.Key)
		}
		seen[f.Key] = true
		if err := f.Title.Validate(); err != nil {
			return fmt.Errorf("group report field %s: %w", f.Key, err)
		}
		if f.Type != "money" && f.Type != "number" && f.Type != "text" {
			return fmt.Errorf("unsupported group field type %q", f.Type)
		}
		if len(f.Slots) == 0 && !f.Export {
			return fmt.Errorf("group field %q has no destination", f.Key)
		}
		for i, slot := range f.Slots {
			if (slot != GroupSummarySlot && slot != GroupColumnsSlot) || slices.Contains(f.Slots[:i], slot) {
				return fmt.Errorf("invalid or duplicate group report slot %q", slot)
			}
		}
		if f.Export && !r.HasSlot(GroupColumnsSlot) {
			return fmt.Errorf("group export requires a leaderboard column")
		}
	}
	return nil
}

// Localize follows the same language fallback as the plugin UI.
func (t PluginTitle) Localize(locale string) string {
	if !t.object {
		return t.text
	}
	language, _, _ := strings.Cut(locale, "-")
	var fallback string
	for _, v := range t.langs {
		if v.Lang == locale {
			return v.Text
		}
		if language == "zh" && v.Lang == "zh-CN" {
			return v.Text
		}
		if v.Lang == language || (v.Lang == "en" && fallback == "") {
			fallback = v.Text
		}
	}
	return fallback
}
