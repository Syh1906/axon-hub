package contexts

import "context"

// ResponsesWebSocketTurn identifies a create frame on one physical downstream
// connection. StreamIDHash is empty for the default stream; named streams never
// expose the client's raw routing identifier to logs.
type ResponsesWebSocketTurn struct {
	ConnectionID string
	Sequence     uint64
	StreamIDHash string
}

type responsesWebSocketTurnKey struct{}

// WithResponsesWebSocketTurn keeps concurrent lanes independent of the mutable
// request container inherited from the upgrade request.
func WithResponsesWebSocketTurn(ctx context.Context, turn ResponsesWebSocketTurn) context.Context {
	return context.WithValue(ctx, responsesWebSocketTurnKey{}, turn)
}

func GetResponsesWebSocketTurn(ctx context.Context) (ResponsesWebSocketTurn, bool) {
	turn, ok := ctx.Value(responsesWebSocketTurnKey{}).(ResponsesWebSocketTurn)
	return turn, ok
}
