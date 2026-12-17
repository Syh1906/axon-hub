# Anthropic API Reference

## Overview

AxonHub supports the native Anthropic Messages API for applications that prefer Anthropic's specific features and response format. You can use the Anthropic SDK to access not only Claude models but also OpenAI, Gemini, and other supported models.

Compatibility is limited to the target model and API's supported capabilities.
Same-protocol reconstruction preserves `thinking.block_binding`, `container`, and
`output_config.format`. Thinking binding controls add the required
`thinking-binding-controls-2026-08-01` beta header. JSON Schema output constraints
map through the shared representation to OpenAI Chat, Responses, and Gemini.
Schema-less `json_object` requests are explicitly rejected for Anthropic instead
of silently ignored. Thinking binding controls and server containers cannot move
to another protocol; only requests carrying these options are constrained.
`container: null` does not require container-state preservation.

Unmodeled native tool definitions retain their original options and order for
Anthropic-only forwarding. Server-tool history without an implemented mapping
cannot become client function calls. Anthropic inbound routing excludes channels
whose current converters lack native-tool support, including Vertex; it does not
drop tools and fall back when no compatible candidate exists. This guarantees
payload preservation, not provider support for every tool. The Claude Code wrapper
merges required beta headers and retains native tool-choice names; ordinary
functions keep the existing name-prefix handling.

Non-streaming responses, streaming responses, and stream aggregation preserve
the native `pause_turn`, `stop_sequence`, and `model_context_window_exceeded`
reasons, stop-sequence text, and container information. Clients should replay
the assistant content and container ID to continue a paused server-tool turn;
the gateway does not automatically issue another model request. Support for a
requested option on a particular model/provider remains subject to its API.

## Token counting

`POST /v1/messages/count_tokens` and `POST /anthropic/v1/messages/count_tokens`
accept native counting fields such as `model`, `messages`, `system`, and `tools`,
and return `{"input_tokens":27}`. Generation-only `max_tokens` is not required;
streaming is rejected.

Caller API keys retain project, model, channel protocol, and concurrency checks.
Only native Anthropic Messages channels are eligible. The gateway calls their
`/messages/count_tokens` endpoint without converting to generation or returning
a fixed/local estimate. Providers without native counting return an error;
Bedrock Messages endpoints are skipped, leaving other eligible endpoints for the
same model available. Vertex uses its dedicated counting endpoint.

Native fields and Anthropic beta headers are preserved. The provider receives the
mapped model name and text subject to the enabled prompt protection rules, even
with body pass-through. Project generation prompts are not injected.
The count estimates the payload sent to the provider, not necessarily a later generation
request after prompt injection or tool processing. Request diagnostics are retained,
but no inference usage log or debit is created. Missing, negative, or invalid
`input_tokens` is an upstream error.

## Key Benefits

- **API Interoperability**: Use Anthropic Messages API to call OpenAI, Gemini, and other supported models
- **Zero Code Changes**: Continue using your existing Anthropic client SDK without modification
- **Automatic Translation**: AxonHub automatically converts between API formats when needed
- **Provider Flexibility**: Access any supported AI provider using the Anthropic API format

## Supported Endpoints

**Endpoints:**
- `POST /anthropic/v1/messages` - Text generation
- `POST /v1/messages` - Text generation (alternative)
- `GET /anthropic/v1/models` - List available models
- `GET /anthropic/v1/models/{id}` - Retrieve a visible public ID or alias

Models are ordered by descending release date, then by public ID. The default page size is 20; `limit` accepts 1–1000. Use the last ID as `after_id` for the next page or the first ID as `before_id` for the previous page. `has_more` refers to the requested direction. Project and key visibility apply before pagination.

OMP's `openai-models-list` reads one page. Set this header on the Messages provider to fetch every model visible to the calling key in one request. An explicit `limit` or cursor still selects a page. Invalid parameters still return 400.

```yaml
headers:
  X-AxonHub-Model-List: all
```

Chat models available through Messages include known values for `context_length`, `max_output_tokens`, `input_modalities`, `reasoning` and `supported_reasoning_levels`. Reasoning levels reflect eligible Messages routes.

`created_at` uses the model card's release day or timestamp. A month-only or missing date yields the Unix epoch. The legacy `created` field retains the registration time.

Chat models with a Messages route available to the calling key report known `max_input_tokens` and `max_tokens` independently. Unknown limits are null. Discovery checks each upstream model's protocol override and the association's request-format conditions. An association restricted to Responses cannot supply limits or capabilities for Messages.

The `capabilities` object requires a complete native Anthropic declaration and native Messages on every eligible route. A converted route or an incomplete declaration yields null. If any native route cannot carry server tools, `server_tools` and `code_execution` report no support. Ordinary Messages request reconstruction cannot preserve PDF document blocks, document citation settings or context edit directives, so `pdf_input`, `citations` and `context_management` report no support. Search tools can still return source citations.

**Example Request:**
```go
import (
    "github.com/anthropics/anthropic-sdk-go"
    "github.com/anthropics/anthropic-sdk-go/option"
)

// Create Anthropic client with AxonHub configuration
client := anthropic.NewClient(
    option.WithAPIKey("your-axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/anthropic"),
    
)

// Call OpenAI model using Anthropic API format
messages := []anthropic.MessageParam{
    anthropic.NewUserMessage(anthropic.NewTextBlock("Hello, GPT!")),
}

response, err := client.Messages.New(ctx, anthropic.MessageNewParams{
    Model:     anthropic.Model("gpt-4o"),
    Messages:  messages,
    MaxTokens: 1024,
})
if err != nil {
    // Handle error appropriately
    panic(err)
}

// Extract text content from response
responseText := ""
for _, block := range response.Content {
    if textBlock := block.AsText(); textBlock != nil {
        responseText += textBlock.Text
    }
}
fmt.Println(responseText)
```

## API Translation Capabilities

AxonHub automatically translates between API formats, enabling powerful scenarios:

### Use Anthropic SDK with OpenAI Models
```go
// Anthropic SDK calling OpenAI model
messages := []anthropic.MessageParam{
    anthropic.NewUserMessage(anthropic.NewTextBlock("What is machine learning?")),
}

response, err := client.Messages.New(ctx, anthropic.MessageNewParams{
    Model:     anthropic.Model("gpt-4o"),  // OpenAI model
    Messages:  messages,
    MaxTokens: 1024,
})

// Access response
for _, block := range response.Content {
    if textBlock := block.AsText(); textBlock != nil {
        fmt.Println(textBlock.Text)
    }
}
// AxonHub automatically translates Anthropic format → OpenAI format
```

### Use Anthropic SDK with Gemini Models
```go
// Anthropic SDK calling Gemini model
messages := []anthropic.MessageParam{
    anthropic.NewUserMessage(anthropic.NewTextBlock("Explain quantum computing")),
}

response, err := client.Messages.New(ctx, anthropic.MessageNewParams{
    Model:     anthropic.Model("gemini-2.5"),  // Gemini model
    Messages:  messages,
    MaxTokens: 1024,
})

// Access response
for _, block := range response.Content {
    if textBlock := block.AsText(); textBlock != nil {
        fmt.Println(textBlock.Text)
    }
}
// AxonHub automatically translates Anthropic format → Gemini format
```

## Authentication

The Anthropic API format uses the following authentication:

- **Header**: `X-API-Key: <your-api-key>`

The API keys are managed through AxonHub's API Key management system and provide the same permissions regardless of which API format you use.

## Streaming Support

Anthropic API format supports streaming responses:

```go
// Anthropic SDK streaming
messages := []anthropic.MessageParam{
    anthropic.NewUserMessage(anthropic.NewTextBlock("Count to five")),
}

stream := client.Messages.NewStreaming(ctx, anthropic.MessageNewParams{
    Model:     anthropic.Model("gpt-4o"),
    Messages:  messages,
    MaxTokens: 1024,
})

// Collect streamed content
var content string
for stream.Next() {
    event := stream.Current()
    switch event := event.(type) {
    case anthropic.ContentBlockDeltaEvent:
        if event.Type == "content_block_delta" {
            content += event.Delta.Text
            fmt.Print(event.Delta.Text) // Print as it streams
        }
    }
}

if err := stream.Err(); err != nil {
    panic(err)
}

fmt.Println("\nComplete response:", content)
```

## Error Handling

Anthropic format error responses:

```json
{
  "type": "error",
  "error": {
    "type": "invalid_request_error",
    "message": "Invalid API key"
  }
}
```

## Tool Support

AxonHub supports **function tools** (custom function calling) through the Anthropic API format. However, provider-specific tools are **not supported**:

| Tool Type | Support Status | Notes |
| --------- | -------------- | ----- |
| **Function Tools** | ✅ Supported | Custom function definitions work across all providers |
| **Web Search** | ❌ Not Supported | Provider-specific (OpenAI, Anthropic, etc.) |
| **Code Interpreter** | ❌ Not Supported | Provider-specific (OpenAI, Anthropic, etc.) |
| **File Search** | ❌ Not Supported | Provider-specific |
| **Computer Use** | ❌ Not Supported | Anthropic-specific |

> **Note**: Only generic function tools that can be translated across providers are supported. Provider-specific tools like web search, code interpreter, and computer use require direct access to the provider's infrastructure and cannot be proxied through AxonHub.

## Best Practices

1. **Use Tracing Headers**: Include `AH-Trace-Id` and `AH-Thread-Id` headers for better observability
2. **Model Selection**: Specify the target model explicitly in your requests
3. **Error Handling**: Implement proper error handling for API responses
4. **Streaming**: Use streaming for better user experience with long responses
5. **Use Function Tools**: For tool calling, use generic function tools instead of provider-specific tools

## Migration Guide

### From Anthropic to AxonHub
```go
// Before: Direct Anthropic
client := anthropic.NewClient(
    option.WithAPIKey("anthropic-key"),
)

// After: AxonHub with Anthropic API
client := anthropic.NewClient(
    option.WithAPIKey("axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/anthropic"),
)
// Your existing code continues to work!
```
