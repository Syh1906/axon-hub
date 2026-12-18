package videoread

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/llm"
)

type frameReader struct {
	frames []string
	err    error
	count  int
}

func (f *frameReader) Frames(ctx context.Context, seg Segment, remaining int) ([]string, error) {
	f.count++
	return f.frames, f.err
}
func TestVideoReadTurnLimits(t *testing.T) {
	const body = `{"model":"actual","tools":[{"type":"video_read","execution":"server"}],"input":[{"role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_video_reference","execution":"server","file_id":"local-id"}]}]}`
	makeCall := func(i int, args string) []byte {
		return []byte(fmt.Sprintf(`{"status":"completed","usage":{"total_tokens":1},"output":[{"type":"function_call","call_id":"c%d","name":"video_read","arguments":%q}]}`, i, args))
	}
	const args = `{"start_seconds":1,"end_seconds":2,"fps":2}`
	reader := &frameReader{frames: []string{"one"}}
	turn := Turn{Model: "actual", LocalID: "local-id"}
	require.NoError(t, Validate([]byte(body), turn.LocalID))
	for _, override := range []string{`"functions":[]`, `"background":true`, `"tool_choice":"none"`, `"previous_response_id":"previous"`} {
		_, err := turn.Request([]byte("{" + override + "," + body[1:]))
		require.Error(t, err)
	}
	for i := range 5 {
		wire, err := turn.Request([]byte(body))
		require.NoError(t, err)
		require.NotContains(t, string(wire), turn.LocalID)
		if i == 0 {
			require.Equal(t, "video_read", gjson.GetBytes(wire, "tool_choice.name").Str)
		} else {
			require.Equal(t, fmt.Sprintf("c%d", i-1), gjson.GetBytes(wire, "input.@reverse.0.call_id").Str)
		}
		if i == 4 {
			require.Equal(t, "none", gjson.GetBytes(wire, "tool_choice").Str)
		}
		_, err = turn.Next(t.Context(), makeCall(i, args), reader, &llm.Usage{TotalTokens: 1})
		if i == 4 {
			require.ErrorContains(t, err, "limit")
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, 4, reader.count)
	for i, bad := range []string{strings.Replace(args, "fps\":2", "fps\":13", 1), `{}`, `{"start_seconds":-1,"end_seconds":2,"fps":1}`, `{"start_seconds":1,"end_seconds":2,"fps":1,"url":"invalid"}`} {
		_, err := new(Turn).Next(t.Context(), makeCall(i, bad), reader, &llm.Usage{TotalTokens: 1})
		require.Error(t, err)
	}
	require.Equal(t, 4, reader.count)
	reader.frames = make([]string, 13)
	_, err := new(Turn).Next(t.Context(), makeCall(0, args), reader, &llm.Usage{TotalTokens: 1})
	require.ErrorContains(t, err, "count")
	reader.frames = []string{"abc"}
	_, err = (&Turn{bytes: MaxFramesBytes - 2}).Next(t.Context(), makeCall(0, args), reader, &llm.Usage{TotalTokens: 1})
	require.ErrorContains(t, err, "budget")
	reader.err = errors.New("service failed")
	_, err = new(Turn).Next(t.Context(), makeCall(0, args), reader, &llm.Usage{TotalTokens: 1})
	require.ErrorIs(t, err, reader.err)
}
