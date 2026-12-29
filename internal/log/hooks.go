package log

import (
	"context"

	"github.com/looplj/axonhub/internal/contexts"
)

type Hook interface {
	Apply(ctx context.Context, msg string, fields ...Field) []Field
}

type HookFunc func(context.Context, string, ...Field) []Field

func (h HookFunc) Apply(ctx context.Context, msg string, fields ...Field) []Field {
	return h(ctx, msg, fields...)
}

type fieldsHook struct {
	fields []Field
}

func (f *fieldsHook) Apply(ctx context.Context, msg string, fields ...Field) []Field {
	return append(f.fields, fields...)
}

func contextFields(ctx context.Context, msg string, fields ...Field) []Field {
	if ctx == nil {
		return nil
	}

	if turn, ok := contexts.GetResponsesWebSocketTurn(ctx); ok {
		fields = append(fields, String("downstream_ws_connection_id", turn.ConnectionID))
		if turn.Sequence != 0 {
			fields = append(fields, Uint64("downstream_ws_turn_seq", turn.Sequence))
		}
		if turn.StreamIDHash != "" {
			fields = append(fields, String("downstream_ws_stream_id_hash", turn.StreamIDHash))
		}
	}

	if ctx.Err() != nil {
		fields = append(fields, NamedError("context_error", ctx.Err()))
	}

	if ts, ok := ctx.Deadline(); ok {
		fields = append(fields, Time("context_deadline", ts))
	}

	return fields
}
