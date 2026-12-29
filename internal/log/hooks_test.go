package log

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
)

func TestWebSocketContextFieldsOmitUnavailableRouting(t *testing.T) {
	for _, tc := range []struct {
		name string
		turn contexts.ResponsesWebSocketTurn
	}{
		{"connection_only", contexts.ResponsesWebSocketTurn{ConnectionID: "connection"}},
		{"default_stream", contexts.ResponsesWebSocketTurn{ConnectionID: "connection", Sequence: 1}},
		{"named_stream", contexts.ResponsesWebSocketTurn{ConnectionID: "connection", Sequence: 2, StreamIDHash: "anonymous-stream"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, output := createTestLogger(DebugLevel)
			ctx := contexts.WithResponsesWebSocketTurn(t.Context(), tc.turn)
			logger.Info(ctx, "routing")
			entries := output.GetOutput()
			require.Len(t, entries, 1)
			entry := entries[0]
			require.Equal(t, "connection", entry["downstream_ws_connection_id"])
			if tc.turn.Sequence == 0 {
				require.NotContains(t, entry, "downstream_ws_turn_seq")
			} else {
				require.Equal(t, float64(tc.turn.Sequence), entry["downstream_ws_turn_seq"])
			}
			if tc.turn.StreamIDHash == "" {
				require.NotContains(t, entry, "downstream_ws_stream_id_hash")
			} else {
				require.Equal(t, tc.turn.StreamIDHash, entry["downstream_ws_stream_id_hash"])
			}
			require.NotContains(t, entry, "context_error")
		})
	}
}

func TestWebSocketContextFieldsKeepRealCancellation(t *testing.T) {
	logger, output := createTestLogger(DebugLevel)
	ctx, cancel := context.WithCancel(contexts.WithResponsesWebSocketTurn(t.Context(), contexts.ResponsesWebSocketTurn{ConnectionID: "connection", Sequence: 1}))
	cancel()
	logger.Warn(ctx, "canceled by caller")
	entries := output.GetOutput()
	require.Len(t, entries, 1)
	require.Equal(t, "connection", entries[0]["downstream_ws_connection_id"])
	require.Contains(t, entries[0], "context_error")
}
