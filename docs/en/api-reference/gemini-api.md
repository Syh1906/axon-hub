# Gemini API Reference

## Overview

AxonHub provides native support for the Gemini API, enabling access to Gemini's powerful multi-modal capabilities. You can use the Gemini SDK to access not only Gemini models but also OpenAI, Anthropic, and other supported models.

GenerateContent requests also accept `system_instruction`, `inline_data`, and `mime_type` as aliases for `systemInstruction`, `inlineData`, and `mimeType`. When both spellings supply values, the camelCase value takes precedence. Gemini output continues to use the standard camelCase field names.

Same-protocol conversion preserves reasoning part boundaries and signatures on
their original text, image, file-reference, or function-call parts. Signed parts are not merged
into other parts. Non-streaming responses, stream events, and aggregation follow
the same constraints. Internal metadata stores positions and signatures without
duplicating image payloads, and text edits from prompt processing remain effective.
File references retain their URI and MIME type. Standalone signature and finish
chunks are emitted even when they contain no text.
Unsigned mixtures of text and function-call parts also retain their order;
ordinary text-only messages keep the existing lightweight representation.

Cross-protocol conversion is limited to implemented equivalents. Google
`codeExecution` and `urlContext` remain on Gemini; ordinary text and function
tools can still cross protocols. Text-generation support alone does not imply
support for the same hosted tools. The current surface remains
`generateContent`/`streamGenerateContent`; this does not add the Interactions API
or change default pass-through settings.

## Key Benefits

- **API Interoperability**: Use Gemini API to call OpenAI, Anthropic, and other supported models
- **Zero Code Changes**: Continue using your existing Gemini client SDK without modification
- **Automatic Translation**: AxonHub automatically converts between API formats when needed
- **Multi-modal Support**: Access text and image capabilities through the Gemini API format

## Supported Endpoints

**Endpoints:**
- `POST /gemini/v1beta/models/{model}:generateContent` - Text and multi-modal content generation
- `POST /v1beta/models/{model}:generateContent` - Text and multi-modal content generation (alternative)
- `GET /gemini/v1beta/models` - List available models
- `GET /v1beta/models` - List available models (alternative)
- `GET /gemini/v1beta/v1/models` or `GET /v1beta/v1/models` - Return the models visible to the calling key in OpenAI's `data[]` format. Native lists still return `models[]`.
- `GET /gemini/v1beta/models/{model}` or `GET /v1beta/models/{model}` - Append the listed `name` (for example, `models/my-alias`) to the same version prefix to retrieve that key's catalog entry. Hidden and unknown models both return 404. The lookup incurs no inference charges.

For OMP's Contents provider, set `api: google-generative-ai` and `discovery.type: openai-models-list`. Use an inference `baseUrl` ending in `/gemini/v1beta` or `/v1beta`. OMP appends `/v1/models`. The list includes known context and output limits, input types, and reasoning support. Reasoning levels reflect eligible Contents routes.

**Example Request:**
```go
import (
    "context"
    "google.golang.org/genai"
)

// Create Gemini client with AxonHub configuration
ctx := context.Background()
client, err := genai.NewClient(ctx, &genai.ClientConfig{
    APIKey:  "your-axonhub-api-key",
    Backend: genai.Backend(genai.APIBackendUnspecified), // Use default backend
    HTTPOptions: genai.HTTPOptions{
			BaseURL: "http://localhost:8090/gemini",
	},
})
if err != nil {
    // Handle error appropriately
    panic(err)
}

// Call OpenAI model using Gemini API format
modelName := "gpt-4o"  // OpenAI model accessed via Gemini API format
content := &genai.Content{
    Parts: []*genai.Part{
        {Text: genai.Ptr("Hello, GPT!")},
    },
}

// Optional: Configure generation parameters
config := &genai.GenerateContentConfig{
    Temperature: genai.Ptr(float32(0.7)),
    MaxOutputTokens: genai.Ptr(int32(1024)),
}

response, err := client.Models.GenerateContent(ctx, modelName, []*genai.Content{content}, config)
if err != nil {
    // Handle error appropriately
    panic(err)
}

// Extract text from response
if len(response.Candidates) > 0 &&
   len(response.Candidates[0].Content.Parts) > 0 {
    responseText := response.Candidates[0].Content.Parts[0].Text
    fmt.Println(*responseText)
}
```

**Example: Multi-turn Conversation**
```go
// Create a chat session with conversation history
modelName := "claude-3-5-sonnet"
config := &genai.GenerateContentConfig{
    Temperature: genai.Ptr(float32(0.5)),
}

chat, err := client.Chats.Create(ctx, modelName, config, nil)
if err != nil {
    panic(err)
}

// First message
response1, err := chat.SendMessage(ctx, genai.Part{Text: genai.Ptr("My name is Alice")})
if err != nil {
    panic(err)
}

// Follow-up message (model remembers context)
response2, err := chat.SendMessage(ctx, genai.Part{Text: genai.Ptr("What is my name?")})
if err != nil {
    panic(err)
}

// Extract response
if len(response2.Candidates) > 0 {
    text := response2.Candidates[0].Content.Parts[0].Text
    fmt.Println(*text)  // Should contain "Alice"
}
```

## Channel reuse across turns

For native Gemini requests without a session ID, the gateway can recognize a continuation on the same project, API key and model. Keep the preceding input, system instruction and tools intact and append the complete model reply followed by the new user message. A unique match lets the routing policy prefer the previous channel when it remains eligible. The request log shows **Session unidentified** when there is no unique match.

You can change or omit `generationConfig.maxOutputTokens` on each turn. The gateway ignores this field when matching history and preserves the current turn's output limit when forwarding the request. Keep other generation settings, such as `temperature`, unchanged.

Each gateway process retains up to 4,096 matches for 30 minutes. Send the same `AH-Trace-Id` across turns to identify a conversation across restarts, replicas or requests larger than 8 MiB. Cached token usage comes from the provider's `usageMetadata.cachedContentTokenCount`. Consecutive requests to the same channel can still report zero.

## Explicit caching for CodeGateway

Create caches with a single-segment public model ID such as `models/gemini-2.5-flash`. The gateway records the provider's confirmed expiration and positive token count. An existing cache keeps its original enabled address and credential when address priorities change. A definitive missing-resource response from the owner removes the cache from the local listing.

Set `server.gemini_explicit_cache.api_key_ids` to the database IDs of dedicated AxonHub keys and `channel_ids` to the IDs of cache-capable native `gemini` channels. Restart with the updated configuration. Both lists default to empty. The integration key needs `write_requests` and access to the model. This integration supports AI Studio API keys and compatible native v1beta endpoints. Vertex and OAuth channels are outside its scope.

Configure the corresponding Gemini API key account in sub2api for explicit caching on a custom upstream and configure storage pricing and TTL limits there. Sub2api bills customers for cache storage. AxonHub records ordinary generation usage, including the provider's cached input tokens.

| Operation | Public API |
|---|---|
| Create | Send `model`, `contents` and an optional `ttl` or `expireTime` to `POST /v1beta/cachedContents`. Use the returned public `name`, provider expiration and `usageMetadata.totalTokenCount`. |
| List and read | `GET /v1beta/cachedContents` lists active resources owned by the project and key. Pass `nextPageToken` as `pageToken` on the next request. `GET /v1beta/{name}` reads upstream metadata. |
| Renew and delete | Send `{"ttl":"120s"}` to `PATCH /v1beta/{name}?updateMask=ttl`, or update `expireTime`. Use `DELETE /v1beta/{name}` to delete the resource. |
| Generate | Supply the returned name in `cachedContent` on the same model's `generateContent` or `streamGenerateContent` request. Cache reads appear in `usageMetadata.cachedContentTokenCount`. |

The same operations are available under `/gemini/v1beta`. A key outside the integration allowlist receives 403 from cache management endpoints. An integration key receives 404 when reading another key's resource or a deleted or expired resource. An eligible route without declared cache support returns 501. An unavailable route or original account returns 503. The provider holds the cached content.

A renewal can return 502 with `domain=axonhub` and `reason=GEMINI_CACHE_RENEWAL_OUTCOME_UNKNOWN` in `error.details[]`. The provider may already have extended the cache. Callers should retain the pending recovery record and avoid resending the renewal or settling it as rejected. AxonHub uses the last confirmed expiration for reads, listing, and generation. It temporarily retains ownership so the original key can delete the resource. Downstream handling is tracked in [sub2api #1](https://github.com/Syh1906/sub2api/issues/1).

## API Translation Capabilities

### Thinking settings

During conversion, AxonHub selects thinking settings for the actual model after channel mapping. Requests passed through unchanged retain the client's settings.

- Gemini 2.5 text models use `thinkingBudget`. A budget of `0` disables thinking on Flash and Flash-Lite and selects the minimum budget of 128 on Pro. A budget of `-1` preserves dynamic thinking.
- Recognized level-based Gemini 3 and 4 models use `thinkingLevel`. A budget of `0` selects the lowest supported level and may still incur thinking charges. A budget of `-1` leaves level selection to the provider.
- If both a native level and a budget are present, the level takes precedence. Setting only `includeThoughts` controls whether the response includes summaries and leaves the effort unspecified.
- For unrecognized models, AxonHub preserves explicit Google settings and numeric budgets. If only a generic reasoning effort is supplied, AxonHub keeps it for custom names and skips level inference for unlisted `gemini-` and `gemma-` variants.

### Use Gemini SDK with OpenAI Models
```go
// Gemini SDK calling OpenAI model
content := &genai.Content{
    Parts: []*genai.Part{
        {Text: genai.Ptr("Explain neural networks")},
    },
}

response, err := client.Models.GenerateContent(
    ctx,
    "gpt-4o",  // OpenAI model
    []*genai.Content{content},
    nil,
)

// Access response
if len(response.Candidates) > 0 &&
   len(response.Candidates[0].Content.Parts) > 0 {
    text := response.Candidates[0].Content.Parts[0].Text
    fmt.Println(*text)
}
// AxonHub automatically translates Gemini format → OpenAI format
```

### Use Gemini SDK with Anthropic Models
```go
// Gemini SDK calling Anthropic model
content := &genai.Content{
    Parts: []*genai.Part{
        {Text: genai.Ptr("What is artificial intelligence?")},
    },
}

response, err := client.Models.GenerateContent(
    ctx,
    "claude-3-5-sonnet",  // Anthropic model
    []*genai.Content{content},
    nil,
)

// Access response
if len(response.Candidates) > 0 &&
   len(response.Candidates[0].Content.Parts) > 0 {
    text := response.Candidates[0].Content.Parts[0].Text
    fmt.Println(*text)
}
// AxonHub automatically translates Gemini format → Anthropic format
```

## Authentication

The Gemini API format uses the following authentication:

- **Header**: `X-Goog-API-Key: <your-api-key>`

The API keys are managed through AxonHub's API Key management system and provide the same permissions regardless of which API format you use.

## Streaming Support

Gemini API format supports streaming responses for real-time content generation.

## Error Handling

Gemini format error responses follow the standard Gemini API error format.

## Tool Support

AxonHub supports **function tools** (custom function calling) through the Gemini API format. However, provider-specific tools are **not supported**:

| Tool Type | Support Status | Notes |
| --------- | -------------- | ----- |
| **Function Tools** | ✅ Supported | Custom function definitions work across all providers |
| **Web Search** | ❌ Not Supported | Provider-specific |
| **Code Interpreter** | ❌ Not Supported | Provider-specific |
| **File Search** | ❌ Not Supported | Provider-specific |
| **Computer Use** | ❌ Not Supported | Anthropic-specific |

> **Note**: Only generic function tools that can be translated across providers are supported. Provider-specific tools require direct access to the provider's infrastructure and cannot be proxied through AxonHub.

## Best Practices

1. **Use Tracing Headers**: Include `AH-Trace-Id` and `AH-Thread-Id` headers for better observability
2. **Model Selection**: Specify the target model explicitly in your requests
3. **Error Handling**: Implement proper error handling for API responses
4. **Streaming**: Use streaming for better user experience with long responses
5. **Multi-modal Content**: Leverage Gemini API's multi-modal capabilities when working with images

## Migration Guide

### From Gemini to AxonHub
```go
// Before: Direct Gemini
ctx := context.Background()
client, err := genai.NewClient(ctx, &genai.ClientConfig{
    APIKey: "gemini-api-key",
})

// After: AxonHub with Gemini API
ctx := context.Background()
client, err := genai.NewClient(ctx, &genai.ClientConfig{
    APIKey: "your-axonhub-api-key",
    HTTPOptions: genai.HTTPOptions{
        BaseURL: "http://localhost:8090/gemini",
    },
})
// Your existing code continues to work!
```
