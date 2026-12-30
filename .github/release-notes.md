# v1.0.0-rc1-fork.67

## 渠道与模型缓存命中率及有效时长只读查询（Issue #14）

- 在 `/admin/graphql` 新增只读查询 `channelModelCacheRetentionStats`，按「渠道 × 实际执行模型」汇总全量缓存命中率（64 位 `Int64` Token 计数）及同会话续轮缓存有效时长，同时输出 `rawDataAvailableFrom` 与 `partialRawCoverage` 区分无记录与历史明细已清理。
- 服务账号需同时持有 `read_requests` 与 `read_channels` 且严格按所属 `project_id` 隔离聚合事实、硬删渠道快照回填、跨窗口回溯与 60 秒结果缓存，拒绝 `personal` 密钥与越权 `projectID`；管理员用户按系统/项目级权限查询，绝不暴露密钥、内部 `key_ref` 或 `base_url`。
- 在 OpenAI Chat/Images/Responses、Anthropic、Gemini 及 OpenRouter、NanoGPT、Cline、Copilot、Sub2API 等出站路径记录显式缓存读量上报标记，经 `usage_logs.prompt_cached_tokens_reported` 与 `budget_charges.usage_cached_tokens_reported` 持久化并纳入在线备份与恢复，区分「明确上报 0 缓存读量」与「未上报缓存详情」。
- 续轮配对统一基于采用执行的创建时间轴批量回溯跨窗口前驱与三态上游身份，在完整同模型跨渠道会话序列上划分互斥五桶，并在有效样本达到门槛后计算夹紧在 `[300s, maxGapSeconds]` 的参考推测时长。

## Responses WebSocket 大历史续聊、连接复用与传输观测

- 引入 Responses HTTP 转 WS 超过 16 MiB 大历史混合前缀证据（支持 `off`/`shadow`/`trial` 灰度与单连接模式锁定），默认关闭；延后 `enforce` 路径的 PNG 压缩至写帧与 HTTP 回退阶段，避免压缩前后与前缀匹配冲突。
- 过滤反代源端口头（`X-Real-Port`、`X-Remote-Port`、`X-Client-Port`）避免无谓打散 WS 连接池，新增 21 MiB 请求体零拷贝协议适配、分段传输耗时、脱敏连接池未命中归因、工具调用首字计时及不可恢复拒收关联日志。

## 宿主机容量治理与依赖整理

- 新增 `scripts/maintenance/compose_disk.py` 及配套单测、systemd 与 logrotate 模板，支持在部署验收后按目录锁和升级收据安全清理旧镜像并定期记录磁盘与数据库容量。
- 同步 `go.mod` 直接依赖声明并清理 `go.sum` 过期散列。

## 升级与回退

本版为精简正式版，提供 Linux amd64 和 arm64 镜像，固定摘要见 `release.json`。从 fork.66 升级时由 Ent 自动新增 `usage_logs.prompt_cached_tokens_reported` 与 `budget_charges.usage_cached_tokens_reported` 两列可空布尔列，无新增 data migration 或必填配置，升级无需创建数据库备份。

单实例重建会断开现有 WebSocket 并清空进程内历史，升级前请先核对在途请求。如需回退，可切回 fork.66 的固定镜像摘要；回退仅切回应用进程，不会撤销新增可空列及已写入的业务数据，且将失去本版的缓存命中率只读查询与 Responses WS 大历史优化。切换镜像不会撤销已发往上游的请求。
