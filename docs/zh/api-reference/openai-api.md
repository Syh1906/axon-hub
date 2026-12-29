# OpenAI API 参考

## 概述

AxonHub 提供 OpenAI 兼容接口，可通过 OpenAI 客户端 SDK 访问多个提供商的模型。可用参数和工具取决于具体协议、转换器及上游能力。

## 核心优势

- **API 互操作性**：使用 OpenAI Chat Completions API 调用 Anthropic、Gemini 和其他支持的模型
- **零代码变更**：继续使用现有的 OpenAI 客户端 SDK，无需修改
- **自动转换**：默认在需要时转换 API 格式；渠道可限制客户端协议并关闭跨协议转换
- **提供商灵活性**：使用 OpenAI API 格式访问任何支持的 AI 提供商

## 支持的端点

### 豆包 Seedance 视频任务

- 创建：`POST /v1/videos` 返回供应商任务 ID。如果供应商可能已受理，但网关未取得可用结果，AxonHub 停止重试并返回 HTTP 502 和 `error.code=video_create_outcome_unknown`。保留这笔请求以便核对，避免自动重新提交或按拒绝结算。
- 查询和下载：使用原项目的凭据调用 `GET /v1/videos/{id}`。成功时请保存 `usage.completion_tokens`、`usage.total_tokens`，并从 `video_url` 下载成品。方舟视频链接有效期为 24 小时，请及时转存。AxonHub 采用结果 URL 交付，未提供 `/v1/videos/{id}/content` 文件代理。[方舟查询接口](https://docs.volcengine.com/docs/ark/get-video-generation-task-api)
- 终态：标准查询保留 `cancelled`、`expired` 和 `failed`。在管理记录中，取消记为 `canceled`，过期和失败记为 `failed`。管理记录保留已确认的终态，即使较早的排队或运行中响应随后到达。后台预算轮询在确认终态后结束并处理预留，客户端仍可主动查询。失败响应包含供应商提供的 `error.code` 和受上游错误显示策略控制的 `error.message`。
- 取消与删除：`DELETE /v1/videos/{id}` 成功返回 204。方舟在执行时决定操作：排队中会取消，运行中拒绝（上游返回 409 时标准接口也返回 409），已结束则删除记录。即使刚查到排队中，删除时也可能已经完成。204 无法证明任务已取消，删除后也可能再查不到用量。需要按实际用量计费时，请先轮询到终态、保存用量并结算，再交付成品或删除记录。[方舟取消与删除契约](https://docs.volcengine.com/docs/ark/cancel-or-delete-video-generation-tasks-api)

### 旧版文本 Completions API

`POST /v1/completions` 使用支持原生 `openai/completions` 的渠道。`prompt` 保留
字符串、字符串数组、Token ID 数组或 Token ID 数组列表的原始形状，一次请求直接交给
供应商；不把多个提示词合成一条聊天消息。普通响应和 SSE 保留 `choices[].index`，
渠道要求流式、客户端请求普通 JSON 时，网关将各条结果及其结束原因分别放在响应顶层的 `choices` 数组中。

只有供应商同时提供输入与输出 Token 计数时，才作为已知用量；明确的两项零值仍然
有效。缺省、部分缺失或非法用量保持未知，有效答案仍然返回，响应省略 `usage`。这个区别在开启或
关闭原样透传时都应保留，以便下游识别缺失计量。实际模型、供应商选项及费用仍需按
所选渠道验证。

### 流式语音合成

渠道支持时，`POST /v1/audio/speech` 可用 `stream_format: "audio"` 逐段接收原始音频，或用 `"sse"` 接收语音事件。接收二进制音频时请检查正文是否完整读完：首片后的供应商故障会中断 HTTP 传输，即使响应已经返回成功状态也不能使用截断文件。首片前仍可收到 JSON 错误。

SSE 结束事件必须完整且与正文类型一致。上游在已经发出音频后发送矛盾的结束事件时，客户端会收到流错误；原样透传也不会将该事件作为成功结束发送。

### OpenAI Chat Completions API

**端点：**
- `POST /v1/chat/completions` - 文本生成
- `GET /v1/models` - 列出可用模型

Chat 的 `n` 仅支持省略或 `1`，其他值明确拒绝。带 `stop` 的请求不能转换到 Responses；`logprobs` 不会静默丢弃到未实现其映射的出口；DeepSeek Chat 不支持的 `json_schema` 会明确拒绝。管理员可在“协议路由”查看配置层面的模型与渠道关系，详见[渠道协议策略与转换边界](../guides/channel-management.md#允许的客户端协议与转换策略)。

**示例请求：**
```go
import (
    "github.com/openai/openai-go/v3"
    "github.com/openai/openai-go/v3/option"
)

// 使用 AxonHub 配置创建 OpenAI 客户端
client := openai.NewClient(
    option.WithAPIKey("your-axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/v1"),
    
)

// 使用 OpenAI API 格式调用 Anthropic 模型
completion, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
    Messages: []openai.ChatCompletionMessageParamUnion{
        openai.UserMessage("Hello, Claude!"),
    },
    Model: openai.ChatModel("claude-3-5-sonnet"),
},
    option.WithHeader("AH-Trace-Id", "trace-example-123"),
    option.WithHeader("AH-Thread-Id", "thread-example-abc"))
if err != nil {
    // 适当处理错误
    panic(err)
}

// 访问响应内容
responseText := completion.Choices[0].Message.Content
fmt.Println(responseText)
```

### OpenAI Responses API

AxonHub 支持通过 HTTP 和 WebSocket 使用 OpenAI Responses API。两种渠道端点格式分别为
HTTP 的 `openai/responses` 和 WebSocket 的 `openai/responses-ws`。两者使用相同的
Responses 协议，只是传输封装不同。

**端点：**
- `POST /v1/responses` - 生成响应
- WebSocket `/v1/responses` - 通过 WebSocket 创建 Responses 流

**能力：**
- ✅ 支持基本响应生成和流式响应
- ✅ 同一渠道内会先选择与入站传输匹配的端点格式
- ✅ 没有匹配格式时，支持 HTTP 与 WebSocket Responses 之间的转换
- ✅ 当来源上下文和身份可以验证时，支持通过 `previous_response_id` 继续对话

### 端点选择与传输转换

当一个渠道支持两种传输方式时，请将 `openai/responses` 和
`openai/responses-ws` 配置为两个独立端点。AxonHub 会在同一渠道内优先选择与入站
格式完全匹配的端点。如果没有允许的同格式端点，则按配置顺序选择第一个允许的端点，
并转换 HTTP 或 WebSocket 的 Responses 封装。转换会保留 Responses item、提供商的
response 和 item ID、工具数据、图像操作与结果，以及支持的未知字段。它不会把
`/v1/images/generations`、`/v1/images/edits` 或 `/v1/models` 转换为 Responses 工具调用。

模型协议覆盖必须引用渠道中已经存在的端点格式。例如：

```json
{
  "model": "gpt-5",
  "apiFormats": ["openai/responses", "openai/responses-ws"],
  "enabled": true
}
```

### 连续对话与恢复

`previous_response_id` 不是可以跨渠道使用的全局令牌。AxonHub 会检查其渠道、端点来源、
模型、认证身份，以及原生 WebSocket 续接所需的上游连接代次。原生 WebSocket 下一轮会在
匹配的上游会话中发送增量内容。切换渠道或传输方式时，必须具备经过确认的完整输入历史。

如果所需历史缺失、过期、超出预算或属于其他来源，AxonHub 会在发送上游请求前停止处理，
返回 HTTP 400，或返回类似下面的 WebSocket 错误：

```json
{
  "type": "error",
  "status": 400,
  "error": {
    "type": "invalid_request_error",
    "code": "previous_response_not_found",
    "message": "Continuation context is unavailable; resend the full input without previous_response_id."
  }
}
```

此恢复错误不会进入普通渠道故障转移。恢复时，请删除 `previous_response_id` 并重新发送
完整输入。当前有界默认值为：每条 HTTP 保留记录或流捕获 16 MiB、保留载荷总量 64 MiB、
每个下游连接的单帧或排队帧 128 MiB。这些数值描述网关的恢复行为，不代表提供商的上下文窗口上限。

原生 Images 始终使用 HTTP 边界。图像生成和编辑使用 OpenAI 兼容的
`/v1/images/generations` 与 `/v1/images/edits`，模型发现使用 `/v1/models`；这些请求
不会包装成 Responses `image_generation` 调用。原生 Images 的请求和响应约定请参阅
[图像生成 API](image-generation.md)。

**跨协议能力边界：**

路由会优先选择能保留请求能力的协议。Responses 的 `file_search`、`mcp`、自定义工具、
未建模的原生输入，以及 `conversation`、`prompt`、`context_management`、`moderation`
等服务器状态或处理选项，在没有等价实现时保持在 Responses 协议族内。
普通函数及纯函数 namespace 仍可转换。目标不支持的内置工具、输出约束或原生状态会
明确拒绝，不会删掉这些内容再发送；最终发送协议也会检查，防止渠道回退丢失能力。
仅含 `custom_tool_call_output` 的增量请求也受同样限制，内部序列化不会丢失其类型。
同渠道同时提供 Responses HTTP 与 WebSocket 时，携带原生工具或状态的请求仍优先匹配
客户端使用的传输方式。
没有合适端点时按现有无候选渠道流程处理。此检查不证明任一 Responses 供应商支持全部
OpenAI 原生工具，仍需配置实际支持这些能力的渠道。

**原生思考记录：**

两端均使用 Responses 时，关闭请求体透传也会保留思考记录 `content[]` 中的
`reasoning_text` 正文、独立的 `summary`、分段和不透明的 `encrypted_content`。
原生 Responses 数据不需要先通过 OpenAI 密文外观识别才能回传，因此支持 DeepSeek
等直接返回明文思考内容的 Responses 服务。普通响应解析和续聊数据序列化同样保留这些字段。
转发为 Chat Completions 时使用完整思考正文；没有正文才使用摘要，不拼接两者。
其他协议的思考签名仍沿用原有供应商过滤，不能仅因是字符串就作为 Responses 密文发送。
此行为不改变全局／渠道透传开关、路由或模型目录配置。

**智能体消息与加密参数：**

Responses 函数调用的 `encrypted_function_args` 在普通响应、流式响应和历史回传中保留。
字段缺失、空数组 `[]` 与非空数组有不同含义；AxonHub 不会因为字段缺失而推定参数是明文。

当同一次请求中较早的 `collaboration.spawn_agent`、`send_message` 或 `followup_task`
函数调用明确带有 `encrypted_function_args: []`，且它的 `message` 参数与后续
`agent_message.content[]` 中误标为 `encrypted_content` 的值完全相同，且目标是同一接收者的
完整路径或相对发送者的子路径时，AxonHub 将该内容块
恢复为 `input_text`。消息 ID、发送者、接收者、顺序和其他内容保持；只修正当次发往上游的
副本，不改写客户端或数据库历史。此规则也用于请求体透传及 `/v1/responses/compact` 的输入。
缺少上述证据或只有无法确定路径的代理 ID／别名时保留原内容，不依据密文前缀或文字外观
猜测；已有受影响会话不保证自动恢复。

上游返回 `invalid_encrypted_content` 时，不在同一渠道重复发送，也不计为渠道健康或熔断故障；
请求日志仍记录实际失败。没有 HTTP 状态码的此类 Responses 错误，以及 `response.failed`
中的此类结构化失败，在输出开始前按 HTTP 400 返回。流已经开始时保留失败事件和错误字段，
不改变已经发出的 HTTP 状态；已有显式 HTTP 错误状态及原错误字段保留。真实密文仍可能依赖原上游，
允许的备用渠道选择沿用现有续聊与权限规则，不保证跨来源解密成功。

**示例请求：**
```go
import (
    "context"
    "fmt"

    "github.com/openai/openai-go/v3"
    "github.com/openai/openai-go/v3/option"
    "github.com/openai/openai-go/v3/responses"
    "github.com/openai/openai-go/v3/shared"
)

// 使用 AxonHub 配置创建 OpenAI 客户端
client := openai.NewClient(
    option.WithAPIKey("your-axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/v1"),
)

ctx := context.Background()

// 生成响应（支持同一上游 channel 的 previous_response_id 透传）
params := responses.ResponseNewParams{
    Model: shared.ResponsesModel("gpt-4o"),
    PreviousResponseID: openai.String("resp_prev_123"),
    Input: responses.ResponseNewParamsInputUnion{
        OfString: openai.String("你好，最近怎么样？"),
    },
}

response, err := client.Responses.New(ctx, params,
        option.WithHeader("AH-Trace-Id", "trace-example-123"),
        option.WithHeader("AH-Thread-Id", "thread-example-abc"))
if err != nil {
    panic(err)
}

fmt.Println(response.OutputText())
```

**示例：流式响应**
```go
import (
    "context"
    "fmt"
    "strings"

    "github.com/openai/openai-go/v3"
    "github.com/openai/openai-go/v3/option"
    "github.com/openai/openai-go/v3/responses"
    "github.com/openai/openai-go/v3/shared"
)

client := openai.NewClient(
    option.WithAPIKey("your-axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/v1"),
)

ctx := context.Background()

params := responses.ResponseNewParams{
    Model: shared.ResponsesModel("gpt-4o"),
    Input: responses.ResponseNewParamsInputUnion{
        OfString: openai.String("给我讲一个关于机器人的短故事。"),
    },
}

stream := client.Responses.NewStreaming(ctx, params,
        option.WithHeader("AH-Trace-Id", "trace-example-123"),
        option.WithHeader("AH-Thread-Id", "thread-example-abc"))

var fullContent strings.Builder
for stream.Next() {
    event := stream.Current()
    if event.Type == "response.output_text.delta" && event.Delta != "" {
        fullContent.WriteString(event.Delta)
        fmt.Print(event.Delta) // 边传输边打印
    }
}

if err := stream.Err(); err != nil {
    panic(err)
}

fmt.Println("\n完整响应:", fullContent.String())
```

### OpenAI Decisions API

AxonHub 以原生方式支持 OpenAI Decisions 协议，并提供独立的非流式端点。
请求发送到 `POST /v1/decisions`，保留 Decisions JSON 结构，不会转换为 Chat
Completions、Responses 或 SystemOne。

**端点：**

- `POST /v1/decisions` - 使用带类型的问题评估共享输入

**渠道端点配置：**

在需要接收 Decisions 请求的渠道中添加自定义端点，并设置
`api_format: openai/decisions`。端点可以继承渠道的 `base_url`，也可以提供
自己的 `base_url`。可选的 `path` 会替换默认路径，且必须以 `/` 开头，例如
`/v1/decisions`。Decisions 不会回退到 Chat 端点。渠道必须配置兼容的
`openai/decisions` 端点，才能接收此类请求。

```json
{
  "api_format": "openai/decisions",
  "base_url": "https://decisions.example.test/api",
  "path": "/v1/decisions"
}
```

**请求协议：**

原生请求必须包含 `model`、`input` 和非空的 `questions` 数组。`input` 可以是
非空字符串，也可以是受支持的消息项数组。文本部分使用 `input_text`，图片
部分使用 `input_image`；`message` 项可以包含文本或嵌套内容部分。问题和答案
对象保持原生 JSON 结构，包括未知字段和带类型的 choice 值。

```json
{
  "model": "example-decisions-model",
  "input": "一条虚构的客户报告称包裹完好送达。",
  "questions": [
    {
      "type": "choice",
      "name": "route",
      "instructions": "选择最合适的虚构路由标签。",
      "choices": [
        { "value": "review", "description": "需要人工审核。" },
        { "value": "complete", "description": "不需要后续处理。" }
      ]
    }
  ]
}
```

**响应和限制：**

- 成功响应以原生 Decisions JSON 返回，并包含 `answers` 数组。答案可以是
  `choice`、`predicate` 或 `score` 等带类型结果，也可以包含 `refusal` 答案。
- 第一阶段的 Decisions 仅支持非流式请求。请设置 `stream` 为 `false` 或省略
  该字段。带有 `"stream": true` 的请求会在本地被拒绝，并返回无效请求错误。
  此端点不支持 SSE 客户端和 SDK 的流式辅助方法。
- 如果响应包含 `usage`，只有 `usage.input_tokens` 会映射为 AxonHub 的 prompt
  用量。output、total、cache 和 reasoning token 字段不会由此协议映射。缺少
  `usage` 或其值为 null 时，相关用量保持缺失。
- 提示词保护会按请求应用已配置的提示词保护规则：匹配的规则可以遮盖命中的文本，
  也可以直接拒绝请求。遮盖分为主路径和条件性的原始回放路径：
  - 主路径：字符串形式的 `input`，以及 `input[].content[]` 中 `type` 为
    `input_text` 的部分的 `text`。
  - 条件性原始回放路径：仅当请求体透传已启用且实际应用、主路径命中的遮盖规则
    可用，并且额外字段本身也匹配这些规则及其作用域时，遮盖才会作用于独立的
    `input[].text` 和字符串形式的 `message.content`。透传禁用时，仅遮盖主路径的
    字符串 `input` 和嵌套 `input_text` 字段。额外形式单独出现时不会产生主路径
    命中，因而会原样返回。
  内联图片值和无关的上游字段会保留，但追踪数据不会暴露内联图片字节。
- 原生 Decisions 请求和响应不会转换为 SystemOne。SystemOne 端点配置属于独立
  的协议边界，不是 `/v1/decisions` 的回退或兼容路径。

**虚构响应示例：**

```json
{
  "model": "example-decisions-model",
  "answers": [
    { "type": "choice", "name": "route", "choice": "complete" },
    { "type": "refusal", "name": "safety_check", "refusal": "not evaluated" }
  ],
  "usage": { "input_tokens": 12, "output_tokens": 99 }
}
```

**虚构错误示例：**

```json
{
  "error": {
    "message": "decision rate limit",
    "type": "rate_limit_error",
    "code": "rate_limit",
    "x_beta": null
  }
}
```

**虚构的条件性提示词保护示例：**

遮盖 `secret-*` 的规则命中了嵌套的 `input_text` 部分，因此主路径会遮盖它。
如果请求体透传已启用且实际应用、该命中的遮盖规则可用于原始回放，并且独立的
`input[].text` 本身也匹配该规则及其作用域，条件性原始回放路径才会同时遮盖它：

```json
{
  "input": [
    {
      "type": "message",
      "role": "user",
      "content": [{ "type": "input_text", "text": "secret-nested" }]
    },
    { "type": "input_text", "text": "secret-standalone" }
  ]
}
```

满足这些条件时，两处 `secret-*` 都会被遮盖。透传禁用时，仅遮盖嵌套的
`input_text` 字段。如果只存在独立的 `input[].text`，则没有任何主路径
字段命中，请求会原样返回。

## API 转换能力

AxonHub 自动在 API 格式之间进行转换，实现以下强大场景：

### 使用 OpenAI SDK 调用 Anthropic 模型
```go
// OpenAI SDK 调用 Anthropic 模型
completion, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
    Messages: []openai.ChatCompletionMessageParamUnion{
        openai.UserMessage("请解释什么是机器学习"),
    },
    Model: openai.ChatModel("claude-3-5-sonnet"),  // Anthropic 模型
})

// 访问响应
responseText := completion.Choices[0].Message.Content
fmt.Println(responseText)
// AxonHub 自动转换 OpenAI 格式 → Anthropic 格式
```

### 使用 OpenAI SDK 调用 Gemini 模型
```go
// OpenAI SDK 调用 Gemini 模型
completion, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
    Messages: []openai.ChatCompletionMessageParamUnion{
        openai.UserMessage("解释神经网络"),
    },
    Model: openai.ChatModel("gemini-2.5"),  // Gemini 模型
})

// 访问响应
responseText := completion.Choices[0].Message.Content
fmt.Println(responseText)
// AxonHub 自动转换 OpenAI 格式 → Gemini 格式
```

## Moderations API

AxonHub 通过独立端点提供 OpenAI 兼容的内容审核（Moderations）能力。

**端点：**
- `POST /v1/moderations` - 对文本和/或图片输入进行分类，支持 `omni-moderation-latest` 等模型

**请求参数：**

| 参数 | 类型 | 必填 | 说明 |
|------|------|------|------|
| `input` | string \| string[] \| 多模态对象数组 | ✅ | 待分类内容。多模态项为 `{ "type": "text", "text": "..." }` 或 `{ "type": "image_url", "image_url": { "url": "..." } }`。 |
| `model` | string | ❌ | 审核模型。省略时 AxonHub 默认使用 `omni-moderation-latest`。该模型需配置在具备 `openai/moderations` 端点的渠道上。 |

**独立请求示例：**

```json
{
  "model": "omni-moderation-latest",
  "input": "...text to classify goes here..."
}
```

也支持多模态输入（文本 + 图片）：

```json
{
  "model": "omni-moderation-latest",
  "input": [
    { "type": "text", "text": "...text to classify goes here..." },
    {
      "type": "image_url",
      "image_url": { "url": "https://example.com/image.png" }
    }
  ]
}
```

**说明：**
- Chat Completions / Responses 不建模可选的内联 `moderation` 请求字段，请改用本独立端点。
- OpenAI 及部分 OpenAI 兼容渠道类型默认包含 `openai/moderations` 端点。若上游不支持 `/moderations`，可能返回上游错误；可按需移除或覆盖该端点。
- 开启请求体透传且入站/出站 format 一致时，moderations 请求仍会修补顶层 `model` 字段以支持模型映射。

## Codex Alpha Search API

AxonHub 可透明转发 Codex/CPA 兼容的 Alpha Search 端点，不解析上游自定义的搜索请求和响应结构。

**端点：**
- `POST /v1/alpha/search`

请求必须包含 `model`，以便 AxonHub 选择渠道。除模型映射会修改顶层 `model` 外，其余 JSON（包括 `commands.search_query`）原样转发；上游响应也原样返回。该端点不属于公开 OpenAI API，只应为确实实现了 `/alpha/search` 的上游（例如 CPA）配置 `openai/alpha_search` endpoint。只有内置 Codex 渠道默认包含该端点；其他渠道（包括 Fenno、OpenAI 和 OpenAI Responses）都需要显式加入。

若当前项目和密钥允许的渠道匹配了模型及本次请求条件，但均未配置可用的 Alpha Search 端点，AxonHub 在请求发往上游前返回 HTTP 422，`error.code` 为 `no_compatible_endpoint`。管理员可核实这些渠道的上游是否提供搜索接口，再为支持它的渠道配置端点。模型未知或超出密钥可见范围时，返回 `invalid_model_error`。

## 嵌入 API

AxonHub 通过 OpenAI 兼容 API 提供全面的文本和多模态嵌入生成支持。

**端点：**
- `POST /v1/embeddings` - OpenAI 兼容嵌入 API

**支持的输入类型：**
- 单个文本字符串
- 文本字符串数组
- 令牌数组（整数）
- 多个令牌数组

**支持的编码格式：**
- `float` - 默认，返回嵌入向量为浮点数组
- `base64` - 返回嵌入为 base64 编码字符串

### 请求格式

```json
{
  "input": "要嵌入的文本",
  "model": "text-embedding-3-small",
  "encoding_format": "float",
  "dimensions": 1536,
  "user": "user-id"
}
```

**参数：**

| 参数 | 类型 | 必需 | 描述 |
|------|------|------|------|
| `input` | string \| string[] \| number[] \| number[][] | ✅ | 要嵌入的文本。可以是单个字符串、字符串数组、令牌数组或多个令牌数组。 |
| `model` | string | ✅ | 用于嵌入生成的模型。 |
| `encoding_format` | string | ❌ | 返回嵌入的格式。可以是 `float` 或 `base64`。默认：`float`。 |
| `dimensions` | integer | ❌ | 输出嵌入的维度数。 |
| `user` | string | ❌ | 最终用户的唯一标识符。 |

### 响应格式

```json
{
  "object": "list",
  "data": [
    {
      "object": "embedding",
      "embedding": [0.123, 0.456, ...],
      "index": 0
    }
  ],
  "model": "text-embedding-3-small",
  "usage": {
    "prompt_tokens": 4,
    "total_tokens": 4
  }
}
```

### 示例

**OpenAI SDK (Python)：**
```python
import openai

client = openai.OpenAI(
    api_key="your-axonhub-api-key",
    base_url="http://localhost:8090/v1"
)

response = client.embeddings.create(
    input="你好，世界！",
    model="text-embedding-3-small"
)

print(response.data[0].embedding[:5])  # 前 5 个维度
```

**OpenAI SDK (Go)：**
```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/openai/openai-go"
    "github.com/openai/openai-go/option"
)

func main() {
    client := openai.NewClient(
        option.WithAPIKey("your-axonhub-api-key"),
        option.WithBaseURL("http://localhost:8090/v1"),
    )

    embedding, err := client.Embeddings.New(context.TODO(), openai.EmbeddingNewParams{
        Input: openai.Union[string](openai.String("你好，世界！")),
        Model: openai.String("text-embedding-3-small"),
        option.WithHeader("AH-Trace-Id", "trace-example-123"),
        option.WithHeader("AH-Thread-Id", "thread-example-abc"),
    })
    if err != nil {
        log.Fatal(err)
    }

    fmt.Printf("嵌入维度: %d\n", len(embedding.Data[0].Embedding))
    fmt.Printf("前 5 个值: %v\n", embedding.Data[0].Embedding[:5])
}
```

**多个文本：**
```python
response = client.embeddings.create(
    input=["你好，世界！", "你好吗？"],
    model="text-embedding-3-small"
)

for i, data in enumerate(response.data):
    print(f"文本 {i}: {data.embedding[:3]}...")
```

## 模型 API

AxonHub 提供增强的 `/v1/models` 端点，可列出可用模型并选择性地显示扩展元数据。

### 支持的端点

**端点：**
- `GET /v1/models` - 列出可用模型
- `GET /v1/models/{model}` - 查询单个模型

### 查询参数

| 参数 | 类型 | 必填 | 描述 |
|-----------|------|----------|-------------|
| `include` | 字符串 | 否 | 用逗号分隔字段名，或传 `all` 选择全部扩展字段 |
| `include_protocols` | 布尔值 | 否 | 仅 `GET /v1/models` 支持。传 `1` 或 `true`（不区分大小写）获取[跨协议模型目录](#跨协议模型目录) |

### 可用字段

| 字段 | 类型 | 描述 |
|-------|------|-------------|
| `name` | 字符串 | 模型的显示名称 |
| `description` | 字符串 | 模型描述 |
| `context_length` | 整数 | 最大上下文长度（以令牌计） |
| `max_output_tokens` | 整数 | 最大输出令牌数 |
| `modalities` | 对象 | 模型支持的输入输出类型（input, output） |
| `capabilities` | 对象 | 模型能力（vision, tool_call, reasoning） |
| `input_modalities` | 字符串数组 | 模型卡声明的输入类型 |
| `reasoning` | 布尔值 | 已声明的推理支持；旧卡未明确关闭时省略未知值 |
| `supported_reasoning_levels` | 字符串数组 | 经渠道映射后，当前密钥的所有[匹配路由](#跨协议模型目录)都能传递的已配置推理档位。任一路由使用无法传递档位的 Ollama Chat 出口时省略 |
| `protocols` | 字段组 | `supported_protocols` 和 `supported_endpoints` 列出无条件可用的协议和端点。`conditional_protocols` 列出仅在特定条件下可用的协议，`protocol_conditions` 列出可公开的条件 |
| `pricing` | 对象 | 定价信息（input, output, cache_read, cache_write） |
| `icon` | 字符串 | 模型图标 URL |
| `type` | 字符串 | 模型类型（`chat`、`embedding`、`image_generation`、`rerank`、`video_generation`） |

### 跨协议模型目录

`GET /v1/models?include_protocols=1` 只列出有模型卡、且在当前密钥可见的渠道中至少有一条匹配路由的聊天模型。条件路由也计入。目录不保证账号有推理权限、配额充足或上游实时可用。

| 协议标识 | 端点 |
| --- | --- |
| `chat_completions` | `/v1/chat/completions` |
| `responses` | `/v1/responses` |
| `messages` | `/v1/messages` |
| `gemini` | `/v1beta/models` |

聊天模型的 `input_modalities`、`reasoning` 和 `supported_reasoning_levels` 需要有匹配路由才会返回。跨协议目录检查以上四种协议。普通列表和单模型详情只检查 Chat Completions 和 Responses，即使选择 `protocols` 或 `include=all` 也一样。`GET /v1/models/{model}` 忽略 `include_protocols`。

- 目录默认返回协议、可用的定价、上下文长度、输出上限、`capabilities`、`modalities` 和上述三项已知能力。
- 传 `include=all`，或开启「/v1/models 默认返回完整模型信息」且省略 `include` 时，目录返回全部可用的扩展字段。
- 显式选择字段时，目录只额外附带协议和可用的定价。例如 `?include_protocols=1&include=reasoning` 不会附带输入类型和推理档位。

### 默认模型列表

`GET /v1/models` 省略 `include` 或传空值时，默认返回基础字段和已知的模型发现字段。OMP 的 `openai-models-list` 可直接读取这些字段。

- 开启「/v1/models 默认返回完整模型信息」后，默认列表等同于 `?include=all`。指定字段名时仅附加所选字段。
- 开启「列表中隐藏不可路由模型」后，生图模型需要在当前密钥可用的渠道上有兼容接口才会显示。若渠道没有专用图片接口，且该模型的首选接口是 Gemini `generateContent`，模型仍会列出。
- `GET /v1/models/{model}` 默认只返回基础字段。需要扩展信息时传 `?include=all` 或字段名。

```json
{
  "object": "list",
  "data": [
    {
      "id": "example-chat",
      "object": "model",
      "created": 1686935002,
      "owned_by": "configured",
      "context_length": 128000,
      "max_output_tokens": 8192,
      "input_modalities": ["text", "image"],
      "reasoning": true,
      "supported_reasoning_levels": ["low", "high"]
    }
  ]
}
```

**字段：**
- `id` - 模型标识符
- `object` - 始终为 "model"
- `created` - 模型创建的 Unix 时间戳
- `owned_by` - 拥有该模型的组织

### 响应格式（扩展）

使用 `?include=all` 或选择字段时，响应包含扩展元数据：

```json
{
  "object": "list",
  "data": [
    {
      "id": "gpt-4",
      "object": "model",
      "created": 1686935002,
      "owned_by": "openai",
      "name": "GPT-4",
      "description": "GPT-4 model with advanced reasoning capabilities",
      "context_length": 8192,
      "max_output_tokens": 4096,
      "modalities": {
        "input": ["text", "image"],
        "output": ["text"]
      },
      "capabilities": {
        "vision": false,
        "tool_call": true,
        "reasoning": true
      },
      "pricing": {
        "input": 30.0,
        "output": 60.0,
        "cache_read": 15.0,
        "cache_write": 30.0,
        "unit": "per_1m_tokens",
        "currency": "USD"
      },
      "icon": "https://example.com/icon.png",
      "type": "chat"
    }
  ]
}
```

**扩展字段：**
- `name` - 人类可读的模型名称
- `description` - 详细的模型描述
- `context_length` - 上下文窗口的最大令牌数
- `max_output_tokens` - 响应中的最大令牌数
- `modalities` - 模型支持的输入输出模态类型：
  - `input` - 支持的输入类型数组（如 `text`、`image`、`audio`、`video`、`pdf`）
  - `output` - 支持的输出类型数组（如 `text`）
- `capabilities` - 包含布尔标志的对象：
  - `vision` - 支持图像输入
  - `tool_call` - 支持函数调用
  - `reasoning` - 支持高级推理
- `pricing` - 包含定价详情的对象：
  - `input` - 每 100 万令牌的输入价格
  - `output` - 每 100 万令牌的输出价格
  - `cache_read` - 每 100 万令牌的缓存读取价格
  - `cache_write` - 每 100 万令牌的缓存写入价格
  - `unit` - 始终为 "per_1m_tokens"
  - `currency` - 始终为 "USD"
  - `items` - 使用文字／图片分项价时提供完整价格条目，包含 `itemCode` 和 `pricing`。无法表达单一输入价或缓存价时，`input`／`cache_read` 为 `null`，不是零价。详见[分项计费](../guides/cost-tracking.md#文字与图片输入分项计费)。
- `icon` - 模型图标图像的 URL
- `type` - 注册的模型类型。筛选生图模型时使用 `image_generation`。

### 示例

**基础请求（默认）：**
```bash
curl -s http://localhost:8090/v1/models \
  -H "Authorization: Bearer your-api-key" | jq
```

**包含所有扩展字段：**
```bash
curl -s "http://localhost:8090/v1/models?include=all" \
  -H "Authorization: Bearer your-api-key" | jq
```

**仅选择字段：**
```bash
curl -s "http://localhost:8090/v1/models?include=name,pricing" \
  -H "Authorization: Bearer your-api-key" | jq
```

**OpenAI SDK（Python）：**
```python
import openai

client = openai.OpenAI(
    api_key="your-axonhub-api-key",
    base_url="http://localhost:8090/v1"
)

# 获取带扩展元数据的模型
models = client.models.list()
for model in models.data:
    print(f"Model: {model.id}")
    # 如果可用，访问扩展字段
    if hasattr(model, 'name'):
        print(f"  Name: {model.name}")
    if hasattr(model, 'pricing'):
        print(f"  Input price: ${model.pricing.input}/1M tokens")
```

### 错误响应

**401 未授权 - API 密钥无效：**
```json
{
  "error": {
    "message": "Invalid API key",
    "type": "invalid_request_error",
    "code": "invalid_api_key"
  }
}
```

**500 内部服务器错误：**
```json
{
  "error": {
    "message": "Internal server error",
    "type": "internal_error",
    "code": "internal_error"
  }
}
```

### 字段可用性说明

未声明的输入类型、推理支持和推理档位会省略。`reasoning: false` 表示模型卡明确声明不支持推理。聊天模型的推理档位还要满足当前密钥可用的渠道限制。

## 认证

OpenAI API 格式使用 Bearer 令牌认证：

- **头部**：`Authorization: Bearer <your-api-key>`

API 密钥通过 AxonHub 的 API 密钥管理系统进行管理。

## 流式支持

OpenAI API 格式支持流式响应：

```go
// OpenAI SDK 流式传输
completion, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
    Messages: []openai.ChatCompletionMessageParamUnion{
        openai.UserMessage("写一篇关于人工智能的短篇故事"),
    },
    Model:  openai.ChatModel("claude-3-5-sonnet"),
    Stream: openai.Bool(true),
})
if err != nil {
    panic(err)
}

// 遍历流式数据块
for completion.Next() {
    chunk := completion.Current()
    if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
        fmt.Print(chunk.Choices[0].Delta.Content)
    }
}

if err := completion.Err(); err != nil {
    panic(err)
}
```

## 错误处理

OpenAI 格式错误响应：

```json
{
  "error": {
    "message": "Invalid API key",
    "type": "invalid_request_error",
    "code": "invalid_api_key"
  }
}
```

## 工具支持

AxonHub 通过 OpenAI API 格式支持**函数工具**（自定义函数调用）。但是，**不支持**各提供商特有的工具：

| 工具类型 | 支持状态 | 说明 |
| -------- | -------- | ---- |
| **函数工具（Function Tools）** | ✅ 支持 | 自定义函数定义可跨所有提供商使用 |
| **网页搜索（Web Search）** | ❌ 不支持 | 提供商特有功能（OpenAI、Anthropic 等） |
| **代码解释器（Code Interpreter）** | ❌ 不支持 | 提供商特有功能（OpenAI、Anthropic 等） |
| **文件搜索（File Search）** | ❌ 不支持 | 提供商特有功能 |
| **计算机使用（Computer Use）** | ❌ 不支持 | Anthropic 特有功能 |

> **注意**：仅支持可跨提供商转换的通用函数工具。网页搜索、代码解释器、计算机使用等提供商特有工具需要直接访问提供商的基础设施，无法通过 AxonHub 代理。

## 最佳实践

1. **使用追踪头部**：包含 `AH-Trace-Id` 和 `AH-Thread-Id` 头部以获得更好的可观测性
2. **模型选择**：在请求中明确指定目标模型
3. **错误处理**：为 API 响应实现适当的错误处理
4. **流式处理**：对于长响应使用流式处理以获得更好的用户体验
5. **使用函数工具**：进行工具调用时，请使用通用函数工具而非提供商特有工具

## 迁移指南

### 从 OpenAI 迁移到 AxonHub
```go
// 之前：直接 OpenAI
client := openai.NewClient(
    option.WithAPIKey("openai-key"),
)

// 之后：使用 OpenAI API 的 AxonHub
client := openai.NewClient(
    option.WithAPIKey("axonhub-api-key"),
    option.WithBaseURL("http://localhost:8090/v1"),
)
// 您的现有代码继续工作！
```
