package xregexp

import (
	"fmt"
	"strings"

	"github.com/dlclark/regexp2/v2"

	"github.com/looplj/axonhub/internal/pkg/xmap"
)

type patternCache struct {
	regex      *regexp2.Regexp
	exactMatch bool
	compileErr bool
	matchAll   bool
}

var globalCache = xmap.New[string, *patternCache]()

func MatchString(pattern string, str string) bool {
	cached := getOrCreatePattern(pattern)

	if cached.compileErr {
		return false
	}

	if cached.exactMatch {
		return pattern == str
	}

	if cached.matchAll {
		return true
	}

	match, _ := cached.regex.MatchString(str)

	return match
}

func Filter(items []string, pattern string) []string {
	if pattern == "" {
		return []string{}
	}

	cached := getOrCreatePattern(pattern)

	if cached.compileErr {
		return []string{}
	}

	matched := make([]string, 0)

	if cached.exactMatch {
		for _, item := range items {
			if pattern == item {
				matched = append(matched, item)
			}
		}
	} else if cached.matchAll {
		return append(matched, items...)
	} else {
		for _, item := range items {
			if match, _ := cached.regex.MatchString(item); match {
				matched = append(matched, item)
			}
		}
	}

	return matched
}

func getOrCreatePattern(pattern string) *patternCache {
	if cached, ok := globalCache.Load(pattern); ok {
		return cached
	}

	cached := &patternCache{}

	if pattern == "*" {
		cached.matchAll = true
		globalCache.Store(pattern, cached)

		return cached
	}

	if !containsRegexChars(pattern) {
		cached.exactMatch = true
		globalCache.Store(pattern, cached)

		return cached
	}

	compiled, err := regexp2.Compile(ensureAnchored(pattern), regexp2.None)
	if err != nil {
		cached.compileErr = true
	} else {
		cached.regex = compiled
	}

	globalCache.Store(pattern, cached)

	return cached
}

func ensureAnchored(pattern string) string {
	modifier, body := splitInlineModifier(pattern)
	body = strings.TrimPrefix(body, "^")
	body = strings.TrimSuffix(body, "$")

	return modifier + "^(?:" + body + ")$"
}

func ValidateRegex(pattern string) error {
	if pattern == "" {
		return nil
	}

	cached := getOrCreatePattern(pattern)
	if cached.compileErr {
		return fmt.Errorf("invalid regex pattern: %s", pattern)
	}

	return nil
}

func containsRegexChars(pattern string) bool {
	return strings.ContainsAny(pattern, "*?+[]{}()^$.|\\")
}

func splitInlineModifier(pattern string) (string, string) {
	if !strings.HasPrefix(pattern, "(?") {
		return "", pattern
	}

	end := strings.Index(pattern, ")")
	if end <= 2 {
		return "", pattern
	}

	modifier := pattern[:end+1]
	body := pattern[end+1:]

	if strings.ContainsAny(modifier[2:end], ":=!<") {
		return "", pattern
	}

	return modifier, body
}

// Captures lets callers read multiple groups from the same anchored match.
type Captures struct {
	match *regexp2.Match
}

func FindCaptures(pattern, value string) Captures {
	cached := getOrCreatePattern(pattern)
	if cached.regex == nil || cached.compileErr {
		return Captures{}
	}
	match, err := cached.regex.FindStringMatch(value)
	if err != nil {
		return Captures{}
	}
	return Captures{match: match}
}

// Get distinguishes a captured empty string from a group that did not participate.
func (c Captures) Get(name string) (string, bool) {
	if c.match == nil {
		return "", false
	}
	group := c.match.GroupByName(name)
	if group == nil || len(group.Captures) == 0 {
		return "", false
	}
	return group.String(), true
}

func NamedCapture(pattern, value, name string) (string, bool) {
	return FindCaptures(pattern, value).Get(name)
}

func HasNamedGroup(pattern, name string) bool {
	cached := getOrCreatePattern(pattern)
	if cached.regex == nil || cached.compileErr {
		return false
	}
	for _, group := range cached.regex.GetGroupNames() {
		if group == name {
			return true
		}
	}
	return false
}
