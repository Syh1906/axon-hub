# v1.0.0-rc1-fork.43

- OMP 可通过 OpenAI、Anthropic Messages 和 Gemini Contents 获取当前密钥可见的模型及已知能力。Messages 客户端可用 `X-AxonHub-Model-List: all` 一次读取全部模型，显式分页参数仍优先。
- Gemini 按渠道映射后的实际型号选择思考预算或档位。流式转换保留引用、签名和独立用量帧，修复无参数工具调用的收尾，并兼容嵌套工具定义和空文本块。
- Responses 逐段发送思考摘要。多段思考与工具交错时，晚到的签名仍归入原来的思考项。Anthropic Messages 保留 `redacted_thinking`，下一轮可按原顺序回传。
- 客户端中断按 Token 计费的 New API Gemini 原生流后，网关可从原连接继续读取最终用量，最长 60 秒。确认用量后只结算一次，请求仍显示已取消。

从 fork.42 升级无需数据库迁移或新增必填配置。正式版提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。
