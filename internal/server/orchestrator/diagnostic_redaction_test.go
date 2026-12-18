package orchestrator

import (
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDiagnosticRedactionAndBoundedBody(t *testing.T) {
	text, truncated := sanitizedDiagnosticBody([]byte(`{"error":{"code":"insufficient_quota","message":"rejected fixture-secret"},"headers":{"Authorization":"Bearer hidden","api_key":"other-secret"}}`), "fixture-secret")
	require.False(t, truncated)
	require.Contains(t, text, "insufficient_quota")
	for _, value := range []string{"fixture-secret", "hidden", "other-secret"} {
		require.NotContains(t, text, value)
	}
	text, truncated = sanitizedDiagnosticBody([]byte(strings.Repeat("错", 30000)), "")
	require.True(t, truncated)
	require.LessOrEqual(t, len(text), maxDiagnosticBodyBytes)
	require.True(t, utf8.ValidString(text))
	require.NotContains(t, sanitizeDiagnosticText("api_key=fixture-value authorization=fixture-auth", ""), "fixture-")
}

func TestResponsesMediaErrorRedaction(t *testing.T) {
	err := &httpclient.Error{StatusCode: 400, Body: []byte(`{"error":{"code":"bad_media","message":"bad data:audio/wav;base64,c2VjcmV0","frames":[{"image_url":"data:image/png;base64,QUJD"}],"audio_url":"https://example.invalid/private","upload_url":"https://example.invalid/upload"}}`)}
	info := ExtractErrorInfo(err)
	require.Equal(t, "bad_media", info.Failure.Code)
	for _, field := range []string{info.Failure.Body, ExtractErrorMessage(err)} {
		require.NotContains(t, field, "c2VjcmV0")
		require.NotContains(t, field, "QUJD")
		require.NotContains(t, field, "example.invalid")
	}
}
