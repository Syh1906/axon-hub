# v1.0.0-rc1-fork.48

- 修复客户端和上游都使用 Responses WebSocket 时，部分上游因会话标识冲突返回 `invalid_request` 的问题。握手中已有的 `Session-Id` 和 `X-Session-Id` 现在与当前流的 `Session_id` 一致，重复值和大小写不同的同名请求头会合并为一个值。
- 不同流仍使用独立的会话标识。HTTP 客户端转接 WebSocket 和握手失败回退 HTTP 时，网关保留原出站请求的会话头。

本地已验证 WebSocket 握手、多流隔离、断开后的续接和 HTTP 回退。精简正式版提供 Linux amd64、arm64 镜像和固定摘要清单 `release.json`。从 fork.47 升级无需数据库迁移或新增必填配置。回退至 fork.47 后，严格校验会话标识的上游可能再次拒绝握手。
