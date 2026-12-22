package biz

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xregexp"
)

func associationVersionPattern(assoc *objects.ModelAssociation) string {
	switch assoc.Type {
	case "regex":
		if assoc.Regex != nil {
			return assoc.Regex.Pattern
		}
	case "channel_regex":
		if assoc.ChannelRegex != nil {
			return assoc.ChannelRegex.Pattern
		}
	case "channel_tags_regex":
		if assoc.ChannelTagsRegex != nil {
			return assoc.ChannelTagsRegex.Pattern
		}
	}
	return ""
}

func validateAssociationVersionOrder(assoc *objects.ModelAssociation) error {
	if assoc == nil || !assoc.PreferLatestVersion {
		return nil
	}
	if !xregexp.HasNamedGroup(associationVersionPattern(assoc), "version") {
		return fmt.Errorf("version ordering requires a regex association with a named version group (?<version>...)")
	}
	return nil
}

// Keep one zero so a numeric suffix of zero sorts ahead of an absent suffix.
func normalizeVersionNumber(value string) string {
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return ""
		}
	}
	for len(value) > 1 && value[0] == '0' {
		value = value[1:]
	}
	return value
}

func numericModelVersion(value string) []string {
	parts := strings.Split(value, ".")
	for i, part := range parts {
		parts[i] = normalizeVersionNumber(part)
		if parts[i] == "" {
			return nil
		}
	}
	return parts
}

func captureModelVersion(pattern, id string) (version []string, suffix string) {
	captures := xregexp.FindCaptures(pattern, id)
	rawVersion, ok := captures.Get("version")
	if !ok {
		return nil, ""
	}
	if rawSuffix, captured := captures.Get("versionSuffix"); captured {
		suffix = normalizeVersionNumber(rawSuffix)
		if suffix == "" {
			return nil, ""
		}
	}
	return numericModelVersion(rawVersion), suffix
}

// Compare normalized decimal strings without converting them to fixed-width integers.
func compareVersionNumbers(a, b string) int {
	if c := cmp.Compare(len(a), len(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func compareModelVersions(a, b []string) int {
	for i := 0; i < max(len(a), len(b)); i++ {
		x, y := "0", "0"
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if c := compareVersionNumbers(x, y); c != 0 {
			return c
		}
	}
	return 0
}

func matchVersionedEntries(assoc *objects.ModelAssociation, pattern string, entries map[string]ChannelModelEntry, tracker *DuplicateKeyTracker, channelID int) []ChannelModelEntry {
	if !assoc.PreferLatestVersion {
		var result []ChannelModelEntry
		for id, entry := range entries {
			if xregexp.MatchString(pattern, id) && tracker.Add(channelID, id) {
				result = append(result, entry)
			}
		}
		return result
	}
	type ranked struct {
		entry   ChannelModelEntry
		version []string
		suffix  string
	}
	matches := make([]ranked, 0)
	for id, entry := range entries {
		version, suffix := captureModelVersion(pattern, id)
		if version != nil && tracker.Add(channelID, id) {
			matches = append(matches, ranked{entry, version, suffix})
		}
	}
	slices.SortFunc(matches, func(a, b ranked) int {
		if order := compareModelVersions(a.version, b.version); order != 0 {
			return -order
		}
		if order := compareVersionNumbers(a.suffix, b.suffix); order != 0 {
			return -order
		}
		if order := strings.Compare(a.entry.RequestModel, b.entry.RequestModel); order != 0 {
			return order
		}
		return strings.Compare(a.entry.ActualModel, b.entry.ActualModel)
	})
	result := make([]ChannelModelEntry, len(matches))
	for i, match := range matches {
		result[i] = match.entry
	}
	return result
}

// appendVersionPreviewWarnings preserves valid matches and reports excluded IDs locally.
func appendVersionPreviewWarnings(result []*ModelChannelConnection, associations []*objects.ModelAssociation, channels []*Channel) []*ModelChannelConnection {
	for _, assoc := range associations {
		if assoc == nil || assoc.Disabled || !assoc.PreferLatestVersion {
			continue
		}
		copy := *assoc
		copy.PreferLatestVersion = false
		pattern := associationVersionPattern(assoc)
		for _, connection := range matchSingleAssociation(&copy, channels, NewDuplicateKeyTracker(), "") {
			var excluded []string
			for _, entry := range connection.Models {
				if version, _ := captureModelVersion(pattern, entry.RequestModel); version == nil {
					excluded = append(excluded, entry.RequestModel)
				}
			}
			if len(excluded) == 0 {
				continue
			}
			slices.Sort(excluded)
			var target *ModelChannelConnection
			for _, existing := range result {
				if existing.Channel.ID == connection.Channel.ID && existing.Priority == assoc.Priority {
					target = existing
					break
				}
			}
			if target == nil {
				target = &ModelChannelConnection{Channel: connection.Channel, Priority: assoc.Priority, PreferLatestVersion: true}
				result = append(result, target)
			}
			target.UnrankedModelIDs = append(target.UnrankedModelIDs, excluded...)
		}
	}
	return result
}
