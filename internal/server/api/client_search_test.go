package api

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/llm/transformer/anthropic"
)

func TestClientSearchGateway(t *testing.T) {
	var calls atomic.Int32
	wires := make(chan []byte, 3)
	upstream := responsesIntegrationServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := readRequestBody(r)
		if err != nil {
			t.Error(err)
			return
		}
		wires <- body
		i := calls.Add(1)
		output := `{"type":"tool_search_call","execution":"client","call_id":"search-1","arguments":{"query":"mail"},"status":"completed","id":"ts"}`
		if i == 2 {
			output = `{"type":"function_call","call_id":"mail-1","name":"mail","arguments":"{}","status":"completed","id":"fc"}`
		}
		if i == 3 {
			output = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"search-%d","status":"completed","model":"gpt-6.3-astra","output":[%s],"usage":{"input_tokens":6,"output_tokens":3,"total_tokens":9}}`, i, output)
	}))
	db, h, project := newResponsesIntegrationFixture(t, upstream.URL, func(c *ent.ChannelCreate) {
		c.SetSupportedModels([]string{"gpt-6.3-astra"}).SetDefaultTestModel("gpt-6.3-astra").
			SetSettings(&objects.ChannelSettings{ModelMappings: []objects.ModelMapping{{From: "synthetic-model", To: "gpt-6.3-astra"}}, TransformOptions: objects.TransformOptions{CodexToolSearch: true}})
	})
	handler := *h.ChatCompletionHandlers
	orchestrator := *handler.ChatCompletionOrchestrator
	orchestrator.Inbound = anthropic.NewInboundTransformer()
	handler.ChatCompletionOrchestrator = &orchestrator
	messages := &AnthropicHandlers{ChatCompletionHandlers: &handler}
	router := responsesFixtureRouter(db, project)
	router.POST("/anthropic/v1/messages", messages.CreateMessage)
	gateway := responsesIntegrationServer(t, router)
	body := `{"model":"synthetic-model","max_tokens":100,"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}},{"name":"read","input_schema":{"type":"object"}},{"name":"mail","input_schema":{"type":"object"},"defer_loading":true},{"name":"calendar","input_schema":{"type":"object"},"defer_loading":true}],"messages":[{"role":"user","content":"find mail"}`
	var tools string
	for i, result := range []string{`[{"type":"tool_reference","tool_name":"mail"}]`, `"ok"`, ""} {
		status, reply := responsesIntegrationPost(t, gateway, "/anthropic/v1/messages", body+`]}`)
		require.Equal(t, 200, status, string(reply))
		require.EqualValues(t, i+1, calls.Load())
		wire := <-wires
		require.NotContains(t, string(wire), "calendar")
		if i == 0 {
			tools = gjson.GetBytes(wire, "tools").Raw
			require.Equal(t, "tool_search", gjson.GetBytes(wire, "tools.0.type").Str)
			require.Equal(t, "ToolSearch", gjson.GetBytes(reply, "content.0.name").Str, string(reply))
		} else {
			require.Equal(t, tools, gjson.GetBytes(wire, "tools").Raw)
			require.Equal(t, "mail", gjson.GetBytes(wire, "input.2.tools.0.name").Str)
		}
		if i == 2 {
			require.Equal(t, "done", gjson.GetBytes(reply, "content.0.text").Str)
			require.Equal(t, "mail-1", gjson.GetBytes(wire, "input.4.call_id").Str)
			break
		}
		require.Equal(t, "tool_use", gjson.GetBytes(reply, "stop_reason").Str)
		body += fmt.Sprintf(`,{"role":"assistant","content":%s},{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%s}]}`, gjson.GetBytes(reply, "content").Raw, gjson.GetBytes(reply, "content.0.id").Str, result)
	}
}
