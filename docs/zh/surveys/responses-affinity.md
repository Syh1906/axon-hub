# Responses 长上下文缓存调查

> Parent: [中文文档索引](../index.md)
> Audience: developer — 开发和演进项目的人或 agent
> Genre: survey — 记录当时的证据与判断
> Persistence: one-off — 只记录本次调查
> Describes: snapshot — 不按后来的情况改写
> Visibility: public — 只列脱敏汇总
> Maintain: frozen 2027-01-02 — 已定稿，正文与定稿日期不改

少数大请求主导未命中量。新建 WebSocket（WS）连接既不是提示词缓存失效的充分条件，也不是必要条件。

## 样本与证据

- 北京时间 2027-01-02 02:44 至 05:10，单一 Responses 渠道主模型的 2,415 条用量按执行 ID 关联请求，读取缓存量除以输入总量为 91.13%。输入至少 30 万且命中不足 10% 的 58 条占未缓存输入的 53.39%。
- 执行记录的密钥引用和上游地址各只有一种。另抽查 130 对短期调试正文，十个会话的显式缓存键在各自会话内稳定，出入站相同。历史正文保留有限，抽查不能代表整个窗口。
- [fork.70 握手处理](https://github.com/Syh1906/axon-hub/blob/7ffc0485/llm/transformer/openai/responses/websocket_executor.go#L2030)在原生 WS 上用流 ID 统一会话头。重连后它可能改变，即使正文键没变。
- 传输日志抽样中，47 次因上一轮输出不匹配而新建 WS 并全量发送的请求仍有 99.76% 加权命中。纯 HTTP 也出现过相邻三轮命中约 99.8%、0%、99.9%。[提示词缓存](https://developers.openai.com/api/docs/guides/prompt-caching)与[连接本地续聊](https://developers.openai.com/api/docs/guides/websocket-mode)是两套机制。

## 未决项

缺少上游分配账号的记录、亲和头约定和失配项原文，无法确定账号是否轮换或历史差异能否忽略。独立的可选亲和头能保留流隔离，但依赖上游支持。直接改写流 ID 会改变现有并发协议，关闭 WS 则增加全量上传，两个时段的流量构成也不足以证明后者更优。
