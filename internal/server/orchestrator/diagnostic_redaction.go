package orchestrator

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// A rule match needs only a short excerpt in the execution diagnostics.
func replyRuleExcerpt(text, secret string) (string, bool) {
	const limit = 1024
	value, truncated := sanitizedDiagnosticBody([]byte(text), secret)
	value = emailRegex.ReplaceAllString(value, "[EMAIL REDACTED]")
	if len(value) <= limit {
		return value, truncated
	}
	end := limit
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end], true
}

const maxDiagnosticBodyBytes = 64 * 1024

var diagnosticSecretPattern = regexp.MustCompile(`(?i)((?:api[_-]?key|access[_-]?token|refresh[_-]?token|password|authorization|cookie|secret)["']?\s*[:=]\s*["']?)[^\s"',}&]+`)

// 上游可能把内联音频、帧或临时上传地址直接拼在错误说明里。
var diagnosticMediaPattern = regexp.MustCompile(`(?i)data:(?:audio|video|image)/|(?:audio_url|image_url|upload_url|download_url)["']?\s*[:=]|https://[^\s/]+\.blob\.core\.windows\.net/`)

func redactDiagnosticMedia(value string) string {
	if diagnosticMediaPattern.MatchString(value) {
		return "[REDACTED MEDIA]"
	}
	return value
}

func sanitizeDiagnosticText(value string, secret string) string {
	value = redactDiagnosticMedia(value)
	if secret != "" {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	value = tokenRegex.ReplaceAllString(value, "${1}[REDACTED]")
	return diagnosticSecretPattern.ReplaceAllString(value, "${1}[REDACTED]")
}

func sanitizedDiagnosticBody(body []byte, secret string) (string, bool) {
	var value any
	var redact func(any) any
	redact = func(value any) any {
		switch item := value.(type) {
		case map[string]any:
			for key, child := range item {
				switch strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key)) {
				case "audiourl", "imageurl", "uploadurl", "downloadurl", "frames", "key", "apikey", "authorization", "password", "accesstoken", "refreshtoken", "token", "secret", "cookie", "setcookie":
					item[key] = "[REDACTED]"
				default:
					item[key] = redact(child)
				}
			}
		case []any:
			for i := range item {
				item[i] = redact(item[i])
			}
		case string:
			return sanitizeDiagnosticText(item, secret)
		}
		return value
	}
	text := string(body)
	if json.Unmarshal(body, &value) == nil {
		encoded, _ := json.MarshalIndent(redact(value), "", "  ")
		text = string(encoded)
	} else {
		text = sanitizeDiagnosticText(text, secret)
	}
	truncated := len(text) > maxDiagnosticBodyBytes
	if truncated {
		text = text[:maxDiagnosticBodyBytes]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text, truncated
}
